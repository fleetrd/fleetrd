package providerhost

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/internal/wire"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// Diagnostic is a warning or error a provider reported.
type Diagnostic = wire.Diagnostic

// Client calls one provider. Values going in and out are checked against
// the provider's schemas, so callers can trust what comes back.
type Client struct {
	rpc  pb.ProviderServiceClient
	conn *grpc.ClientConn
	proc *process

	schemaOnce sync.Once
	schemas    *schema.Provider
	schemaErr  error

	configMu sync.Mutex
	configs  map[string]*configEntry // by configuration ID
}

// configEntry is what the client remembers of one provider configuration,
// so it can send it again if the provider restarts and forgets it.
type configEntry struct {
	mu     sync.Mutex   // held while the configuration is being sent
	config value.Value  // the last configuration the provider accepted
	sent   atomic.Int64 // how many times the provider has accepted it
}

func (c *Client) configEntry(id string, create bool) *configEntry {
	c.configMu.Lock()
	defer c.configMu.Unlock()
	e := c.configs[id]
	if e == nil && create {
		if c.configs == nil {
			c.configs = map[string]*configEntry{}
		}
		e = &configEntry{}
		c.configs[id] = e
	}
	return e
}

// Schemas returns the provider's schemas, fetching them on first use.
func (c *Client) Schemas(ctx context.Context) (*schema.Provider, error) {
	c.schemaOnce.Do(func() {
		c.schemas, c.schemaErr = c.fetchSchemas(ctx)
	})
	return c.schemas, c.schemaErr
}

func (c *Client) fetchSchemas(ctx context.Context) (*schema.Provider, error) {
	resp, err := c.rpc.GetSchema(ctx, &pb.GetSchemaRequest{})
	if err != nil {
		return nil, fmt.Errorf("providerhost: GetSchema: %w", err)
	}
	if _, err := wire.DecodeDiagnostics(resp.GetDiagnostics()); err != nil {
		return nil, err
	}
	sp := &schema.Provider{Resources: map[string]*schema.Schema{}}
	if sp.Config, err = wire.DecodeSchema(resp.GetProviderConfig()); err != nil {
		return nil, fmt.Errorf("providerhost: provider config schema: %w", err)
	}
	for name, ps := range resp.GetResourceTypes() {
		s, err := wire.DecodeSchema(ps)
		if err != nil {
			return nil, fmt.Errorf("providerhost: schema of %s: %w", name, err)
		}
		sp.Resources[name] = s
	}
	if err := sp.Validate(); err != nil {
		return nil, fmt.Errorf("providerhost: %w", err)
	}
	return sp, nil
}

func (c *Client) resourceSchema(ctx context.Context, typeName string) (*schema.Schema, error) {
	sp, err := c.Schemas(ctx)
	if err != nil {
		return nil, err
	}
	s, ok := sp.Resources[typeName]
	if !ok {
		return nil, fmt.Errorf("providerhost: provider doesn't serve %s", typeName)
	}
	return s, nil
}

// Configure prepares the provider configuration configID. A null config
// means every setting is left unset.
//
// The client remembers the last configuration the provider accepted for
// each ID. If the provider restarts and forgets it, the next call that
// names the ID sends it again, then retries.
func (c *Client) Configure(ctx context.Context, configID string, config value.Value) ([]Diagnostic, error) {
	e := c.configEntry(configID, true)
	e.mu.Lock()
	defer e.mu.Unlock()
	diags, err := c.configure(ctx, configID, config)
	if err == nil {
		e.config = config
		e.sent.Add(1)
	}
	return diags, err
}

func (c *Client) configure(ctx context.Context, configID string, config value.Value) ([]Diagnostic, error) {
	sp, err := c.Schemas(ctx)
	if err != nil {
		return nil, err
	}
	cs := sp.Config
	if cs == nil {
		cs = &schema.Schema{}
	}
	dv, err := wire.EncodeValue(config, cs.Type())
	if err != nil {
		return nil, fmt.Errorf("providerhost: provider config: %w", err)
	}
	resp, err := c.rpc.Configure(ctx, &pb.ConfigureRequest{ConfigId: configID, Config: dv})
	if err != nil {
		return nil, fmt.Errorf("providerhost: Configure: %w", err)
	}
	return wire.DecodeDiagnostics(resp.GetDiagnostics())
}

// call makes one call that names the provider configuration configID. A
// provider that has restarted since the configuration was sent no longer
// knows it, and refuses the call with FAILED_PRECONDITION before doing
// anything. call then sends the configuration again and retries once,
// which is safe even for Apply.
func call[Req, Resp any](ctx context.Context, c *Client, configID string, rpc func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) (Resp, error) {
	e := c.configEntry(configID, false)
	var sent int64
	if e != nil {
		sent = e.sent.Load()
	}
	resp, err := rpc(ctx, req)
	if sent == 0 || status.Code(err) != codes.FailedPrecondition {
		// Success, another error, or a configuration that was never
		// prepared and so can't be sent again.
		return resp, err
	}
	if err := c.reconfigure(ctx, e, configID, sent); err != nil {
		var zero Resp
		return zero, fmt.Errorf("provider configuration %q was lost, probably because the provider restarted, and configuring it again failed: %w", configID, err)
	}
	return rpc(ctx, req)
}

// reconfigure sends a configuration again, unless another call already
// did since sent was read: calls that fail together after a restart send
// it once.
func (c *Client) reconfigure(ctx context.Context, e *configEntry, configID string, sent int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sent.Load() != sent {
		return nil
	}
	if _, err := c.configure(ctx, configID, e.config); err != nil {
		return err
	}
	e.sent.Add(1)
	return nil
}

// ValidateConfig asks the provider to check a resource's configuration.
func (c *Client) ValidateConfig(ctx context.Context, typeName string, config value.Value) ([]Diagnostic, error) {
	s, err := c.resourceSchema(ctx, typeName)
	if err != nil {
		return nil, err
	}
	dv, err := wire.EncodeValue(config, s.Type())
	if err != nil {
		return nil, err
	}
	resp, err := c.rpc.ValidateConfig(ctx, &pb.ValidateConfigRequest{TypeName: typeName, Config: dv})
	if err != nil {
		return nil, fmt.Errorf("providerhost: ValidateConfig: %w", err)
	}
	return wire.DecodeDiagnostics(resp.GetDiagnostics())
}

// ReadResult is a resource's live state.
type ReadResult struct {
	State    value.Value // null if the resource no longer exists
	Private  []byte
	Warnings []Diagnostic
}

// Read refreshes one resource.
func (c *Client) Read(ctx context.Context, configID, typeName string, state value.Value, private []byte) (*ReadResult, error) {
	s, err := c.resourceSchema(ctx, typeName)
	if err != nil {
		return nil, err
	}
	dv, err := wire.EncodeValue(state, s.Type())
	if err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, configID, c.rpc.Read, &pb.ReadRequest{ConfigId: configID, TypeName: typeName, State: dv, PrivateData: private})
	if err != nil {
		return nil, fmt.Errorf("providerhost: Read: %w", err)
	}
	warnings, err := wire.DecodeDiagnostics(resp.GetDiagnostics())
	if err != nil {
		return nil, err
	}
	live, err := decodeState(resp.GetState(), s, "Read")
	if err != nil {
		return nil, err
	}
	return &ReadResult{State: live, Private: resp.GetPrivateData(), Warnings: warnings}, nil
}

// PlanRequest is the input to Plan.
type PlanRequest struct {
	ConfigID     string
	TypeName     string
	Prior        value.Value // last recorded state, or null
	Observed     value.Value // live state from Read, or null
	Desired      value.Value // configuration, or null to delete
	PriorPrivate []byte
}

// PlanResult is a provider's plan for one resource.
type PlanResult struct {
	plan.ResourcePlan
	PlannedPrivate []byte
	Warnings       []Diagnostic
}

// Plan asks the provider what applying a configuration would do.
func (c *Client) Plan(ctx context.Context, req PlanRequest) (*PlanResult, error) {
	s, err := c.resourceSchema(ctx, req.TypeName)
	if err != nil {
		return nil, err
	}
	ty := s.Type()
	preq := &pb.PlanRequest{ConfigId: req.ConfigID, TypeName: req.TypeName, PriorPrivateData: req.PriorPrivate}
	for _, f := range []struct {
		v    value.Value
		dst  **pb.DynamicValue
		name string
	}{
		{req.Prior, &preq.PriorState, "prior state"},
		{req.Observed, &preq.ObservedState, "observed state"},
		{req.Desired, &preq.DesiredConfig, "desired config"},
	} {
		if *f.dst, err = wire.EncodeValue(f.v, ty); err != nil {
			return nil, fmt.Errorf("providerhost: %s: %w", f.name, err)
		}
	}
	resp, err := call(ctx, c, req.ConfigID, c.rpc.Plan, preq)
	if err != nil {
		return nil, fmt.Errorf("providerhost: Plan: %w", err)
	}
	warnings, err := wire.DecodeDiagnostics(resp.GetDiagnostics())
	if err != nil {
		return nil, err
	}
	out := &PlanResult{PlannedPrivate: resp.GetPlannedPrivateData(), Warnings: warnings}
	if out.Action, err = wire.DecodeAction(resp.GetAction()); err != nil {
		return nil, fmt.Errorf("providerhost: Plan: %w", err)
	}
	if out.Planned, err = wire.DecodeValue(resp.GetPlannedState(), ty); err != nil {
		return nil, fmt.Errorf("providerhost: Plan: planned state: %w", err)
	}
	for _, pp := range resp.GetRequiresReplace() {
		p, err := wire.DecodePath(pp)
		if err != nil {
			return nil, fmt.Errorf("providerhost: Plan: %w", err)
		}
		out.RequiresReplace = append(out.RequiresReplace, p)
	}
	out.WriteOnlyChanged = resp.GetWriteOnlyChanged()
	if err := checkPlan(s, req, &out.ResourcePlan); err != nil {
		return nil, fmt.Errorf("providerhost: Plan returned an inconsistent plan for %s: %w", req.TypeName, err)
	}
	return out, nil
}

// checkPlan rejects plans that contradict their inputs. The engine trusts
// the provider to plan, but not to plan nonsense.
func checkPlan(s *schema.Schema, req PlanRequest, p *plan.ResourcePlan) error {
	switch p.Action {
	case plan.ActionCreate:
		if !req.Observed.IsNull() {
			return fmt.Errorf("create of a resource that exists")
		}
	case plan.ActionUpdate, plan.ActionReplace, plan.ActionDelete:
		if req.Observed.IsNull() {
			return fmt.Errorf("%s of a resource that doesn't exist", p.Action)
		}
	}
	if (p.Action == plan.ActionDelete) != (p.Planned.IsNull() && !req.Observed.IsNull()) {
		return fmt.Errorf("%s with planned state %v", p.Action, p.Planned)
	}
	if p.Action == plan.ActionReplace && len(p.RequiresReplace) == 0 {
		return fmt.Errorf("replace without a reason")
	}
	for _, name := range p.WriteOnlyChanged {
		if a, ok := s.Attributes[name]; !ok || !a.WriteOnly {
			return fmt.Errorf("%q is not a write-only attribute", name)
		}
	}
	return nil
}

// ApplyRequest is the input to Apply.
type ApplyRequest struct {
	ConfigID       string
	TypeName       string
	Action         plan.Action // create, update or delete
	Prior          value.Value
	Planned        value.Value
	Config         value.Value
	PlannedPrivate []byte
}

// ApplyResult is a resource's state after Apply.
type ApplyResult struct {
	State    value.Value
	Private  []byte
	Warnings []Diagnostic
}

// Apply makes one planned change. If the provider reports an error but
// also the state it left the resource in, Apply returns both.
func (c *Client) Apply(ctx context.Context, req ApplyRequest) (*ApplyResult, error) {
	s, err := c.resourceSchema(ctx, req.TypeName)
	if err != nil {
		return nil, err
	}
	ty := s.Type()
	areq := &pb.ApplyRequest{
		ConfigId: req.ConfigID, TypeName: req.TypeName,
		Action: wire.EncodeAction(req.Action), PlannedPrivateData: req.PlannedPrivate,
	}
	for _, f := range []struct {
		v   value.Value
		dst **pb.DynamicValue
	}{{req.Prior, &areq.PriorState}, {req.Planned, &areq.PlannedState}, {req.Config, &areq.Config}} {
		if *f.dst, err = wire.EncodeValue(f.v, ty); err != nil {
			return nil, fmt.Errorf("providerhost: Apply: %w", err)
		}
	}
	resp, err := call(ctx, c, req.ConfigID, c.rpc.Apply, areq)
	if err != nil {
		return nil, fmt.Errorf("providerhost: Apply: %w", err)
	}
	warnings, applyErr := wire.DecodeDiagnostics(resp.GetDiagnostics())
	if resp.GetNewState() == nil {
		if applyErr == nil {
			applyErr = fmt.Errorf("providerhost: Apply returned no state")
		}
		return nil, applyErr
	}
	state, err := decodeState(resp.GetNewState(), s, "Apply")
	if err != nil {
		return nil, err
	}
	return &ApplyResult{State: state, Private: resp.GetPrivateData(), Warnings: warnings}, applyErr
}

// ImportResult is the state of an object the provider adopted.
type ImportResult struct {
	State    value.Value
	Private  []byte
	Warnings []Diagnostic
}

// Import adopts an existing object by its provider-specific ID.
func (c *Client) Import(ctx context.Context, configID, typeName, id string) (*ImportResult, error) {
	s, err := c.resourceSchema(ctx, typeName)
	if err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, configID, c.rpc.Import, &pb.ImportRequest{ConfigId: configID, TypeName: typeName, Id: id})
	if err != nil {
		return nil, fmt.Errorf("providerhost: Import: %w", err)
	}
	warnings, err := wire.DecodeDiagnostics(resp.GetDiagnostics())
	if err != nil {
		return nil, err
	}
	state, err := decodeState(resp.GetState(), s, "Import")
	if err != nil {
		return nil, err
	}
	if state.IsNull() {
		return nil, fmt.Errorf("providerhost: Import of %s %q returned no state", typeName, id)
	}
	return &ImportResult{State: state, Private: resp.GetPrivateData(), Warnings: warnings}, nil
}

// UpgradeStateResult is a stored state converted to the current schema.
type UpgradeStateResult struct {
	State    value.Value
	Warnings []Diagnostic
}

// UpgradeState converts a state stored under schema version version, and
// encoded against that version's type, to the provider's current schema.
func (c *Client) UpgradeState(ctx context.Context, typeName string, version int64, raw []byte) (*UpgradeStateResult, error) {
	s, err := c.resourceSchema(ctx, typeName)
	if err != nil {
		return nil, err
	}
	resp, err := c.rpc.UpgradeState(ctx, &pb.UpgradeStateRequest{TypeName: typeName, Version: version, RawState: raw})
	if err != nil {
		return nil, fmt.Errorf("providerhost: UpgradeState: %w", err)
	}
	warnings, err := wire.DecodeDiagnostics(resp.GetDiagnostics())
	if err != nil {
		return nil, err
	}
	state, err := decodeState(resp.GetUpgradedState(), s, "UpgradeState")
	if err != nil {
		return nil, err
	}
	return &UpgradeStateResult{State: state, Warnings: warnings}, nil
}

func decodeState(dv *pb.DynamicValue, s *schema.Schema, op string) (value.Value, error) {
	v, err := wire.DecodeValue(dv, s.Type())
	if err != nil {
		return value.Value{}, fmt.Errorf("providerhost: %s: %w", op, err)
	}
	if !v.IsNull() && !v.IsWhollyKnown() {
		return value.Value{}, fmt.Errorf("providerhost: %s returned state with unknown values", op)
	}
	return v, nil
}
