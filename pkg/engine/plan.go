package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Provider is a provider the engine calls, and the provider configuration
// its resources use.
type Provider struct {
	// Name identifies the provider. Calls are limited per name.
	Name     string
	Client   *providerhost.Client
	ConfigID string
}

// Options configures planning and applying.
type Options struct {
	// Provider returns the provider that serves a resource type.
	Provider func(typeName string) (*Provider, error)

	// Parallelism is the most calls in flight to any one provider. Less
	// than 1 means DefaultParallelism.
	Parallelism int
}

// DefaultParallelism is the most calls in flight to one provider when
// Options doesn't say.
const DefaultParallelism = 10

// Plan is what applying a revision would change.
type Plan struct {
	// Changes has an entry for every resource in the revision or in the
	// recorded state, sorted by address.
	Changes []*Change

	rev *Revision
}

// Change returns the change planned for the resource at addr, or nil.
func (p *Plan) Change(addr string) *Change {
	i, ok := slices.BinarySearchFunc(p.Changes, addr, func(c *Change, a string) int { return cmp.Compare(c.Address, a) })
	if !ok {
		return nil
	}
	return p.Changes[i]
}

// Change is the plan for one resource.
type Change struct {
	Address string
	Type    string

	// Action is what the provider will do: create, update, replace or
	// delete, or noop when nothing changes.
	Action plan.Action

	// Forget means the resource leaves fleetrd's records without a
	// provider call. Its manifest was removed and either its deletion
	// policy is Retain, or it was already deleted outside fleetrd.
	Forget bool

	Prior    value.Value // as recorded, or null for a new resource
	Observed value.Value // as read just now, or null if it doesn't exist
	Planned  value.Value // what the provider expects after applying

	// Drift reports that the live resource no longer matches the record:
	// it was changed or deleted outside fleetrd. DriftFields names the
	// attributes that changed; none means the resource was deleted.
	Drift       bool
	DriftFields []string

	RequiresReplace  []value.Path
	WriteOnlyChanged []string

	// CreateBeforeDelete means a replacement creates the new object before
	// it deletes the old one, as the resource's replacement policy says.
	CreateBeforeDelete bool

	// PriorPrivate is the provider's private data as of the refresh, and
	// PlannedPrivate what it planned with.
	PriorPrivate   []byte
	PlannedPrivate []byte

	// DependsOn lists the resources this one takes values from, sorted:
	// through bindings, or as recorded for a resource being removed.
	DependsOn []string

	Warnings []providerhost.Diagnostic

	schema *schema.Schema
	record *ResourceState // as recorded, or nil for a new resource
	config value.Value    // the configuration planned with, bindings resolved
}

// Plan works out what applying the revision would change, given the
// recorded state of the Stack's resources, which may be nil for a new
// Stack.
//
// It refreshes every recorded resource in parallel, then plans the
// revision's resources in dependency order. Each binding takes its value
// from the planned state of the resource it names, so it is unknown when
// that value will be known only after apply. Recorded resources missing
// from the revision plan as deletes, unless they are retained or already
// gone, in which case they are forgotten.
//
// If any resource can't be planned, Plan returns an error that lists
// every failure, and no plan.
func (rev *Revision) Plan(ctx context.Context, prior *State, opts Options) (*Plan, error) {
	if prior == nil {
		prior = &State{}
	}
	pl := &planner{
		rev: rev, prior: prior, opts: opts,
		limit:   newLimiter(opts.Parallelism),
		changes: map[string]*Change{},
		errs:    map[string]error{},
	}
	pl.refresh(ctx)

	outcomes, err := rev.Graph.Walk(ctx, graph.WalkOptions{Parallelism: rev.Graph.Len()}, pl.planResource)
	if err != nil {
		return nil, err
	}
	pl.planRemoved(ctx)

	var errs []error
	for _, addr := range slices.Sorted(maps.Keys(outcomes)) {
		if err := outcomes[addr]; err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", rev.Resources[addr].Source, addr, err))
		}
	}
	for _, addr := range slices.Sorted(maps.Keys(pl.errs)) {
		if _, inRevision := rev.Resources[addr]; !inRevision {
			errs = append(errs, fmt.Errorf("%s (removed from the revision): %w", addr, pl.errs[addr]))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	out := &Plan{rev: rev}
	for _, addr := range slices.Sorted(maps.Keys(pl.changes)) {
		out.Changes = append(out.Changes, pl.changes[addr])
	}
	if _, _, err := out.steps(); err != nil {
		return nil, err
	}
	return out, nil
}

type planner struct {
	rev   *Revision
	prior *State
	opts  Options

	limit   *limiter
	mu      sync.Mutex
	changes map[string]*Change // by address
	errs    map[string]error   // refresh and removal failures, by address
}

// limiter limits the calls in flight to each provider.
type limiter struct {
	n    int
	mu   sync.Mutex
	sems map[string]chan struct{} // by provider name
}

func newLimiter(n int) *limiter {
	if n < 1 {
		n = DefaultParallelism
	}
	return &limiter{n: n, sems: map[string]chan struct{}{}}
}

// call runs f once the provider has room for another call.
func (l *limiter) call(ctx context.Context, p *Provider, f func() error) error {
	l.mu.Lock()
	sem, ok := l.sems[p.Name]
	if !ok {
		sem = make(chan struct{}, l.n)
		l.sems[p.Name] = sem
	}
	l.mu.Unlock()
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-sem }()
	return f()
}

// provider returns the provider that serves typeName, and the type's
// schema as the provider has it now.
func (o Options) provider(ctx context.Context, typeName string) (*Provider, *schema.Schema, error) {
	if o.Provider == nil {
		return nil, nil, errors.New("engine: Options.Provider is nil")
	}
	p, err := o.Provider(typeName)
	if err != nil {
		return nil, nil, err
	}
	sp, err := p.Client.Schemas(ctx)
	if err != nil {
		return nil, nil, err
	}
	s, ok := sp.Resources[typeName]
	if !ok {
		return nil, nil, fmt.Errorf("provider %s no longer serves %s", p.Name, typeName)
	}
	return p, s, nil
}

// refresh reads every recorded resource, in parallel. Results go to
// pl.changes as changes with only their prior and observed states filled
// in; failures go to pl.errs.
func (pl *planner) refresh(ctx context.Context) {
	var wg sync.WaitGroup
	for addr, rs := range pl.prior.Resources {
		wg.Go(func() {
			c, err := pl.refreshOne(ctx, addr, rs)
			pl.mu.Lock()
			defer pl.mu.Unlock()
			if err != nil {
				pl.errs[addr] = err
				return
			}
			pl.changes[addr] = c
		})
	}
	wg.Wait()
}

func (pl *planner) refreshOne(ctx context.Context, addr string, rs *ResourceState) (*Change, error) {
	p, s, err := pl.opts.provider(ctx, rs.Type)
	if err != nil {
		return nil, err
	}
	var c *Change
	err = pl.limit.call(ctx, p, func() error {
		priorState, err := rs.decode(ctx, p, s)
		if err != nil {
			return err
		}
		live, err := p.Client.Read(ctx, p.ConfigID, rs.Type, priorState, rs.Private)
		if err != nil {
			return fmt.Errorf("refreshing: %w", err)
		}
		drift := driftFields(s, priorState, live.State)
		c = &Change{
			Address:      addr,
			Type:         rs.Type,
			Prior:        priorState,
			Observed:     live.State,
			PriorPrivate: live.Private,
			Drift:        live.State.IsNull() || len(drift) > 0,
			DriftFields:  drift,
			Warnings:     live.Warnings,
			schema:       s,
			record:       rs.clone(),
		}
		return nil
	})
	return c, err
}

// planResource plans one resource of the revision. The graph walk calls it
// once every resource it takes values from has been planned.
func (pl *planner) planResource(ctx context.Context, addr string) error {
	r := pl.rev.Resources[addr]
	pl.mu.Lock()
	c, recorded := pl.changes[addr]
	refreshErr := pl.errs[addr]
	pl.mu.Unlock()
	if refreshErr != nil {
		return refreshErr
	}
	if !recorded {
		null := value.NullVal(r.Schema.Type())
		c = &Change{Address: addr, Type: r.Type, Prior: null, Observed: null, schema: r.Schema}
	}
	c.DependsOn = pl.rev.Graph.DependsOn(addr)

	desired, err := r.resolve(func(addr string) value.Value {
		pl.mu.Lock()
		defer pl.mu.Unlock()
		return pl.changes[addr].Planned
	})
	if err != nil {
		return err
	}
	c.config = desired
	p, _, err := pl.opts.provider(ctx, r.Type)
	if err != nil {
		return err
	}
	return pl.limit.call(ctx, p, func() error {
		warnings, err := p.Client.ValidateConfig(ctx, r.Type, desired)
		if err != nil {
			return err
		}
		c.Warnings = append(c.Warnings, warnings...)
		rp, err := p.Client.Plan(ctx, providerhost.PlanRequest{
			ConfigID: p.ConfigID, TypeName: r.Type,
			Prior: c.Prior, Observed: c.Observed, Desired: desired, PriorPrivate: c.PriorPrivate,
		})
		if err != nil {
			return err
		}
		c.CreateBeforeDelete = r.CreateBeforeDelete && rp.Action == plan.ActionReplace
		pl.fill(c, rp)
		return nil
	})
}

// resolve returns r's configuration with each binding's value taken from
// the state of the resource it names, which stateOf returns: planned when
// planning, applied when applying.
func (r *Resource) resolve(stateOf func(addr string) value.Value) (value.Value, error) {
	cfg := r.Config
	for _, b := range r.Bindings {
		v, err := b.FromField.Get(stateOf(b.From))
		if err == nil {
			cfg, err = b.Field.Set(cfg, v)
		}
		if err != nil {
			return value.Value{}, fmt.Errorf("binding %s: %w", b, err)
		}
	}
	return cfg, nil
}

func (pl *planner) fill(c *Change, rp *providerhost.PlanResult) {
	c.Action = rp.Action
	c.Planned = rp.Planned
	c.RequiresReplace = rp.RequiresReplace
	c.WriteOnlyChanged = rp.WriteOnlyChanged
	c.PlannedPrivate = rp.PlannedPrivate
	c.Warnings = append(c.Warnings, rp.Warnings...)
	pl.mu.Lock()
	pl.changes[c.Address] = c
	pl.mu.Unlock()
}

// planRemoved plans the recorded resources the revision no longer has.
func (pl *planner) planRemoved(ctx context.Context) {
	var wg sync.WaitGroup
	for addr, rs := range pl.prior.Resources {
		if _, ok := pl.rev.Resources[addr]; ok {
			continue
		}
		pl.mu.Lock()
		c := pl.changes[addr]
		pl.mu.Unlock()
		if c == nil {
			continue // the refresh failed
		}
		c.DependsOn = rs.DependsOn
		c.Planned = value.NullVal(c.Prior.Type())
		if rs.Retain || c.Observed.IsNull() {
			c.Action, c.Forget = plan.ActionNoop, true
			continue
		}
		wg.Go(func() {
			err := pl.planDelete(ctx, c)
			if err != nil {
				pl.mu.Lock()
				pl.errs[addr] = err
				delete(pl.changes, addr)
				pl.mu.Unlock()
			}
		})
	}
	wg.Wait()
}

func (pl *planner) planDelete(ctx context.Context, c *Change) error {
	p, s, err := pl.opts.provider(ctx, c.Type)
	if err != nil {
		return err
	}
	return pl.limit.call(ctx, p, func() error {
		rp, err := p.Client.Plan(ctx, providerhost.PlanRequest{
			ConfigID: p.ConfigID, TypeName: c.Type,
			Prior: c.Prior, Observed: c.Observed, Desired: value.NullVal(s.Type()), PriorPrivate: c.PriorPrivate,
		})
		if err != nil {
			return err
		}
		if rp.Action != plan.ActionDelete {
			return fmt.Errorf("planning its removal, the provider planned %s, not delete", rp.Action)
		}
		pl.fill(c, rp)
		return nil
	})
}

// driftFields names the attributes whose live values differ from the
// record, by the schema's rules: write-only values are never read back,
// and normalized attributes compare by meaning.
func driftFields(s *schema.Schema, prior, observed value.Value) []string {
	if observed.IsNull() {
		return nil
	}
	var out []string
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		if !a.WriteOnly && !a.Normalizer.Equivalent(prior.Attr(name), observed.Attr(name)) {
			out = append(out, name)
		}
	}
	return out
}
