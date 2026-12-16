package providerhost

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/grpc"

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
func (c *Client) Configure(ctx context.Context, configID string, config value.Value) ([]Diagnostic, error) {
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
	resp, err := c.rpc.Read(ctx, &pb.ReadRequest{ConfigId: configID, TypeName: typeName, State: dv, PrivateData: private})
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
	resp, err := c.rpc.Plan(ctx, preq)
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
	resp, err := c.rpc.Apply(ctx, areq)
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
	resp, err := c.rpc.Import(ctx, &pb.ImportRequest{ConfigId: configID, TypeName: typeName, Id: id})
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
