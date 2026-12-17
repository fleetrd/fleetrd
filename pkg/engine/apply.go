package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Result is what Apply did about one change of a plan.
type Result struct {
	Address string

	// Action is what was carried out: the planned action, or noop for an
	// update that, planned again with every value known, changed
	// nothing. When Err is set, it may be partly done.
	Action plan.Action
	Forget bool

	Warnings []providerhost.Diagnostic

	// Err is why the change failed, or a *graph.SkippedError if it wasn't
	// tried because a change it waits for failed.
	Err error
}

// Apply carries out the plan, and records each change in store as soon as
// it is made.
//
// First it checks that nothing changed since the plan was made: store must
// hold the records the plan was made from, and every object the plan
// touches must read as it did. If anything changed, Apply changes nothing
// and returns an error; plan again.
//
// Then it makes the changes in dependency order: a resource is created or
// updated after the resources it takes values from, and an object is
// deleted after the objects that took values from it. A replacement
// deletes the old object before creating the new one, unless its
// replacement policy says to create first. A resource whose configuration
// takes values that weren't known when planning, because they come from
// resources created in the same run, is planned again once they are known,
// and that plan must agree with the one being applied. Each result must
// match the plan: planned values unchanged, and every unknown value now
// known. A change that fails, or returns a result that doesn't match,
// stops everything that waits for it, while independent changes carry on.
//
// Apply returns a result for every change of the plan, sorted by address,
// and an error that lists every failure.
func (p *Plan) Apply(ctx context.Context, store Store, opts Options) ([]*Result, error) {
	if p.rev == nil {
		return nil, errors.New("engine: Apply needs a plan made by Revision.Plan")
	}
	steps, g, err := p.steps()
	if err != nil {
		return nil, err
	}
	x := &executor{
		p: p, store: store, opts: opts,
		limit:   newLimiter(opts.Parallelism),
		applied: map[string]value.Value{},
		results: map[string]*Result{},
	}
	for _, c := range p.Changes {
		x.results[c.Address] = &Result{Address: c.Address, Action: c.Action, Forget: c.Forget}
	}
	if err := x.preflight(ctx); err != nil {
		return nil, err
	}

	outcomes, err := g.Walk(ctx, graph.WalkOptions{Parallelism: g.Len()}, func(ctx context.Context, name string) error {
		st := steps[name]
		switch st.kind {
		case stepForget:
			return recordError(store.Record(ctx, map[string]*ResourceState{st.c.Address: nil}))
		case stepDelete:
			return x.delete(ctx, st.c)
		default:
			return x.put(ctx, st.c)
		}
	})
	if err != nil {
		return nil, err
	}

	var errs []error
	for _, name := range slices.Sorted(maps.Keys(outcomes)) {
		err := outcomes[name]
		if err == nil {
			continue
		}
		c := steps[name].c
		r := x.results[c.Address]
		r.Err = errors.Join(r.Err, err)
		errs = append(errs, fmt.Errorf("%s: %w", x.where(name, c), err))
	}
	out := make([]*Result, 0, len(p.Changes))
	for _, c := range p.Changes {
		out = append(out, x.results[c.Address])
	}
	return out, errors.Join(errs...)
}

// where describes the step name, of change c, for an error message.
func (x *executor) where(name string, c *Change) string {
	if r, ok := x.p.rev.Resources[c.Address]; ok {
		if strings.HasSuffix(name, oldObject) {
			return fmt.Sprintf("%s: %s: deleting the old object", r.Source, c.Address)
		}
		return fmt.Sprintf("%s: %s", r.Source, c.Address)
	}
	if strings.HasSuffix(c.Address, DeposedSuffix) {
		return fmt.Sprintf("%s (the old object of an earlier replacement)", strings.TrimSuffix(c.Address, DeposedSuffix))
	}
	return fmt.Sprintf("%s (removed from the revision)", c.Address)
}

type executor struct {
	p     *Plan
	store Store
	opts  Options
	limit *limiter

	mu      sync.Mutex
	applied map[string]value.Value // each revision resource's state once its step is done
	results map[string]*Result     // by address
}

func (x *executor) warn(addr string, w []providerhost.Diagnostic) {
	x.mu.Lock()
	defer x.mu.Unlock()
	r := x.results[addr]
	r.Warnings = append(r.Warnings, w...)
}

// preflight checks that the records and the objects the plan was made from
// haven't changed since.
func (x *executor) preflight(ctx context.Context) error {
	st, err := x.store.Load(ctx)
	if err != nil {
		return fmt.Errorf("loading the recorded state: %w", err)
	}
	var stale []string
	for _, c := range x.p.Changes {
		if !c.record.equal(st.Resources[c.Address]) {
			stale = append(stale, c.Address)
		}
	}
	for addr := range st.Resources {
		if x.p.Change(addr) == nil {
			stale = append(stale, addr)
		}
	}
	if len(stale) > 0 {
		slices.Sort(stale)
		return fmt.Errorf("the recorded state of %s changed after the plan was made, so the plan is out of date; plan again", strings.Join(stale, ", "))
	}

	var (
		mu   sync.Mutex
		errs = map[string]error{}
		wg   sync.WaitGroup
	)
	for _, c := range x.p.Changes {
		if c.record == nil || (c.Forget && !c.Observed.IsNull()) {
			continue // new, or retained and left alone
		}
		wg.Go(func() {
			if err := x.reread(ctx, c); err != nil {
				mu.Lock()
				errs[c.Address] = err
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(errs) == 0 {
		return nil
	}
	var out []error
	for _, addr := range slices.Sorted(maps.Keys(errs)) {
		out = append(out, fmt.Errorf("%s: %w", addr, errs[addr]))
	}
	return fmt.Errorf("objects changed after the plan was made, so the plan is out of date; plan again:\n%w", errors.Join(out...))
}

// reread reads c's object again, and reports how it differs from what the
// plan was made from.
func (x *executor) reread(ctx context.Context, c *Change) error {
	p, s, err := x.opts.provider(ctx, c.Type)
	if err != nil {
		return err
	}
	return x.limit.call(ctx, p, func() error {
		live, err := p.Client.Read(ctx, p.ConfigID, c.Type, c.Prior, c.record.Private)
		if err != nil {
			return fmt.Errorf("reading: %w", err)
		}
		switch was, now := c.Observed, live.State; {
		case !was.IsNull() && now.IsNull():
			return errors.New("deleted")
		case was.IsNull() && !now.IsNull():
			return errors.New("exists again, after it was found deleted")
		case !was.IsNull():
			if changed := driftFields(s, was, now); len(changed) > 0 {
				return fmt.Errorf("changed: %s", strings.Join(changed, ", "))
			}
		}
		return nil
	})
}

// newRecord records state, as a provider returned it for c's resource.
func newRecord(c *Change, s *schema.Schema, state value.Value, private []byte, dependsOn []string, retain bool) (*ResourceState, error) {
	rs, err := NewResourceState(c.Type, s, state, private, dependsOn)
	if err != nil {
		return nil, err
	}
	rs.Retain = retain
	return rs, nil
}

// delete deletes the object of a resource removed from the revision, or
// the old object of a replacement.
func (x *executor) delete(ctx context.Context, c *Change) error {
	p, s, err := x.opts.provider(ctx, c.Type)
	if err != nil {
		return err
	}
	at, private := c.Address, c.PlannedPrivate
	if c.Action == plan.ActionReplace {
		private = c.PriorPrivate
		if c.CreateBeforeDelete {
			at = c.Address + DeposedSuffix
		}
	}
	return x.limit.call(ctx, p, func() error {
		null := value.NullVal(s.Type())
		res, err := p.Client.Apply(ctx, providerhost.ApplyRequest{
			ConfigID: p.ConfigID, TypeName: c.Type, Action: plan.ActionDelete,
			Prior: c.Observed, Planned: null, Config: null, PlannedPrivate: private,
		})
		if res != nil {
			x.warn(c.Address, res.Warnings)
		}
		if res != nil && !res.State.IsNull() {
			// The object is still there, perhaps changed.
			if err == nil {
				err = errors.New("the provider's delete left the object in place")
			}
			rs, rerr := newRecord(c, s, res.State, res.Private, c.record.DependsOn, c.record.Retain && at == c.Address)
			if rerr == nil {
				rerr = x.store.Record(ctx, map[string]*ResourceState{at: rs})
			}
			return errors.Join(err, recordError(rerr))
		}
		if err != nil {
			return err
		}
		return recordError(x.store.Record(ctx, map[string]*ResourceState{at: nil}))
	})
}

func recordError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("recording the result: %w", err)
}

// put creates or updates a resource of the revision, or only records it
// when nothing changes.
func (x *executor) put(ctx context.Context, c *Change) error {
	r := x.p.rev.Resources[c.Address]
	if c.Action == plan.ActionNoop {
		return x.keep(ctx, c, r)
	}
	p, s, err := x.opts.provider(ctx, c.Type)
	if err != nil {
		return err
	}

	// A replacement creates a new object, from nothing.
	action, prior, priorObserved, priorPrivate := c.Action, c.Prior, c.Observed, c.PriorPrivate
	if action == plan.ActionReplace {
		null := value.NullVal(s.Type())
		action, prior, priorObserved, priorPrivate = plan.ActionCreate, null, null, nil
	}
	cfg, planned, plannedPrivate := c.config, c.Planned, c.PlannedPrivate

	return x.limit.call(ctx, p, func() error {
		if !cfg.IsWhollyKnown() {
			var err error
			cfg, err = r.resolve(func(addr string) value.Value {
				x.mu.Lock()
				defer x.mu.Unlock()
				return x.applied[addr]
			})
			if err != nil {
				return err
			}
			final, err := x.replan(ctx, p, s, c, providerhost.PlanRequest{
				ConfigID: p.ConfigID, TypeName: c.Type,
				Prior: prior, Observed: priorObserved, Desired: cfg, PriorPrivate: priorPrivate,
			})
			if err != nil {
				return err
			}
			if final.Action == plan.ActionNoop && action == plan.ActionUpdate {
				x.mu.Lock()
				x.results[c.Address].Action = plan.ActionNoop
				x.mu.Unlock()
				return x.keep(ctx, c, r)
			}
			if final.Action != action {
				return fmt.Errorf("planned again with every value known, the provider plans %s, not %s", final.Action, action)
			}
			planned, plannedPrivate = final.Planned, final.PlannedPrivate
		}

		res, err := p.Client.Apply(ctx, providerhost.ApplyRequest{
			ConfigID: p.ConfigID, TypeName: c.Type, Action: action,
			Prior: priorObserved, Planned: planned, Config: cfg, PlannedPrivate: plannedPrivate,
		})
		if res == nil || res.State.IsNull() {
			if err == nil {
				err = errors.New("the provider returned no state")
			}
			return err
		}
		x.warn(c.Address, res.Warnings)
		// Record what the provider left, even if it reports an error or a
		// result the plan didn't allow: the object exists.
		rs, rerr := newRecord(c, s, res.State, res.Private, c.DependsOn, r.Retain)
		if rerr == nil {
			records := map[string]*ResourceState{c.Address: rs}
			if c.Action == plan.ActionReplace && c.CreateBeforeDelete {
				old, oerr := newRecord(c, c.schema, c.Observed, c.PriorPrivate, c.record.DependsOn, false)
				if oerr != nil {
					return errors.Join(err, recordError(oerr))
				}
				records[c.Address+DeposedSuffix] = old
			}
			rerr = x.store.Record(ctx, records)
		}
		if rerr != nil {
			return errors.Join(err, recordError(rerr))
		}
		x.mu.Lock()
		x.applied[c.Address] = res.State
		x.mu.Unlock()
		if err != nil {
			return err
		}
		return checkResult(s, planned, res.State)
	})
}

// keep records a resource that needs no change: as it was read, with the
// dependencies and deletion policy of the revision.
func (x *executor) keep(ctx context.Context, c *Change, r *Resource) error {
	x.mu.Lock()
	x.applied[c.Address] = c.Observed
	x.mu.Unlock()
	rs, err := newRecord(c, c.schema, c.Observed, c.PriorPrivate, c.DependsOn, r.Retain)
	if err != nil {
		return recordError(err)
	}
	if rs.equal(c.record) {
		return nil
	}
	return recordError(x.store.Record(ctx, map[string]*ResourceState{c.Address: rs}))
}

// replan plans c again with the values that weren't known when it was
// planned, and checks that the new plan agrees with the one being applied.
func (x *executor) replan(ctx context.Context, p *Provider, s *schema.Schema, c *Change, req providerhost.PlanRequest) (*providerhost.PlanResult, error) {
	warnings, err := p.Client.ValidateConfig(ctx, c.Type, req.Desired)
	if err != nil {
		return nil, err
	}
	x.warn(c.Address, warnings)
	final, err := p.Client.Plan(ctx, req)
	if err != nil {
		return nil, err
	}
	x.warn(c.Address, final.Warnings)
	if final.Action == plan.ActionNoop {
		return final, nil
	}
	if diffs := disagreements(s, c.Planned, final.Planned); len(diffs) > 0 {
		return nil, fmt.Errorf("planned again with every value known, the provider's plan disagrees with the one being applied: %s", strings.Join(diffs, "; "))
	}
	return final, nil
}

// checkResult checks the state a provider returned against the plan: it
// must have every planned value, every value known, and no write-only
// values.
func checkResult(s *schema.Schema, planned, got value.Value) error {
	if !got.IsWhollyKnown() {
		return errors.New("the provider's result has unknown values")
	}
	diffs := disagreements(s, planned, got)
	for _, name := range s.AttributeNames() {
		if s.Attributes[name].WriteOnly && !got.Attr(name).IsNull() {
			diffs = append(diffs, fmt.Sprintf("%s is write-only, but the provider stored it", name))
		}
	}
	if len(diffs) > 0 {
		return fmt.Errorf("the provider's result doesn't match the plan: %s", strings.Join(diffs, "; "))
	}
	return nil
}

// disagreements describes each attribute of got that planned doesn't
// allow: one that differs where planned is known.
func disagreements(s *schema.Schema, planned, got value.Value) []string {
	var out []string
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		if a.WriteOnly {
			continue
		}
		want, have := planned.Attr(name), got.Attr(name)
		if want.IsWhollyKnown() && a.Normalizer.Equivalent(want, have) || !want.IsWhollyKnown() && conforms(want, have) {
			continue
		}
		if a.Sensitive {
			out = append(out, fmt.Sprintf("%s differs (sensitive)", name))
		} else {
			out = append(out, fmt.Sprintf("%s: planned %s, got %s", name, want, have))
		}
	}
	return out
}

// conforms reports whether got is a value planned allows: the same where
// planned is known, and anything where it is unknown.
func conforms(planned, got value.Value) bool {
	planned, got = planned.Unmark(), got.Unmark()
	switch {
	case !planned.IsKnown():
		return true
	case planned.IsWhollyKnown():
		return planned.UnmarkDeep().Equal(got.UnmarkDeep())
	case got.IsNull() || !got.IsKnown() || !planned.Type().Equal(got.Type()):
		return false
	}
	// planned is a collection or object with unknown values inside.
	switch planned.Type().Kind() {
	case value.KindList:
		pe, ge := planned.Elements(), got.Elements()
		if len(pe) != len(ge) {
			return false
		}
		for i := range pe {
			if !conforms(pe[i], ge[i]) {
				return false
			}
		}
		return true
	case value.KindMap:
		if !slices.Equal(planned.MapKeys(), got.MapKeys()) {
			return false
		}
		for _, k := range planned.MapKeys() {
			pv, _ := planned.MapIndex(k)
			gv, _ := got.MapIndex(k)
			if !conforms(pv, gv) {
				return false
			}
		}
		return true
	case value.KindObject:
		for _, name := range planned.Type().AttrNames() {
			if !conforms(planned.Attr(name), got.Attr(name)) {
				return false
			}
		}
		return true
	case value.KindSet:
		// Elements with unknown values can't be matched up, and may turn
		// out equal to others.
		return got.Len() <= planned.Len()
	}
	return false
}
