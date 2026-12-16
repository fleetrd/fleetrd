package providersdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/internal/wire"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// NewServer returns a gRPC implementation of the provider protocol for p,
// after validating its schemas. Serve uses it; tests can register it on a
// server of their own.
func NewServer[C any](p *Provider[C]) (pb.ProviderServiceServer, error) {
	sp := &schema.Provider{Config: p.ConfigSchema, Resources: map[string]*schema.Schema{}}
	for name, r := range p.Resources {
		sp.Resources[name] = r.Schema()
	}
	if err := sp.Validate(); err != nil {
		return nil, err
	}
	resp := &pb.GetSchemaResponse{ResourceTypes: map[string]*pb.Schema{}}
	var err error
	if resp.ProviderConfig, err = wire.EncodeSchema(p.ConfigSchema); err != nil {
		return nil, err
	}
	for name, s := range sp.Resources {
		if resp.ResourceTypes[name], err = wire.EncodeSchema(s); err != nil {
			return nil, err
		}
	}
	return &server[C]{p: p, schemas: sp, schemaResp: resp, clients: map[string]C{}}, nil
}

type server[C any] struct {
	pb.UnimplementedProviderServiceServer

	p          *Provider[C]
	schemas    *schema.Provider
	schemaResp *pb.GetSchemaResponse

	mu      sync.RWMutex
	clients map[string]C
}

func (s *server[C]) resource(typeName string) (Resource[C], *schema.Schema, error) {
	r, ok := s.p.Resources[typeName]
	if !ok {
		return nil, nil, status.Errorf(codes.InvalidArgument, "provider has no resource type %q; it serves %v",
			typeName, slices.Sorted(maps.Keys(s.p.Resources)))
	}
	return r, s.schemas.Resources[typeName], nil
}

func (s *server[C]) client(configID string) (C, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.clients[configID]
	if !ok {
		var zero C
		return zero, status.Errorf(codes.FailedPrecondition, "provider configuration %q is not configured", configID)
	}
	return c, nil
}

// decode reads a value sent by the engine. Bad encodings are the engine's
// bug, not the user's, so they fail the call rather than becoming
// diagnostics.
func decode(dv *pb.DynamicValue, ty value.Type, field string) (value.Value, error) {
	v, err := wire.DecodeValue(dv, ty)
	if err != nil {
		return value.Value{}, status.Errorf(codes.InvalidArgument, "%s: %v", field, err)
	}
	return v, nil
}

func encode(v value.Value, ty value.Type, field string) (*pb.DynamicValue, error) {
	dv, err := wire.EncodeValue(v, ty)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: %v", field, err)
	}
	return dv, nil
}

// checkState validates a state returned by resource code, and brings it
// into canonical form: write-only attributes null, sensitive ones marked.
func checkState(s *schema.Schema, v value.Value, op string) (value.Value, error) {
	switch {
	case !v.IsValid():
		return value.Value{}, fmt.Errorf("%s returned no state", op)
	case !s.Type().Accepts(v.Type()):
		return value.Value{}, fmt.Errorf("%s returned state of type %s, want %s", op, v.Type(), s.Type())
	case !v.IsNull() && !v.IsWhollyKnown():
		return value.Value{}, fmt.Errorf("%s returned state with unknown values", op)
	}
	return s.MarkSensitive(s.ClearWriteOnly(v)), nil
}

func (s *server[C]) GetSchema(context.Context, *pb.GetSchemaRequest) (*pb.GetSchemaResponse, error) {
	return s.schemaResp, nil
}

func (s *server[C]) ValidateConfig(ctx context.Context, req *pb.ValidateConfigRequest) (*pb.ValidateConfigResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	cfg, err := decode(req.GetConfig(), sch.Type(), "config")
	if err != nil {
		return nil, err
	}
	err = sch.ValidateConfig(cfg)
	if v, ok := r.(ConfigValidator); ok && err == nil {
		err = v.ValidateConfig(ctx, cfg)
	}
	return &pb.ValidateConfigResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
}

func (s *server[C]) Configure(ctx context.Context, req *pb.ConfigureRequest) (*pb.ConfigureResponse, error) {
	if req.GetConfigId() == "" {
		return nil, status.Error(codes.InvalidArgument, "config_id is required")
	}
	cs := s.p.ConfigSchema
	if cs == nil {
		cs = &schema.Schema{}
	}
	cfg, err := decode(req.GetConfig(), cs.Type(), "config")
	if err != nil {
		return nil, err
	}
	if cfg.IsNull() {
		// No configuration is the same as one with every attribute unset.
		attrs := map[string]value.Value{}
		for name, a := range cs.Attributes {
			attrs[name] = value.NullVal(a.Type)
		}
		cfg = value.ObjectVal(attrs)
	}
	if err := cs.ValidateConfig(cfg); err != nil {
		return &pb.ConfigureResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	cfg = cs.MarkSensitive(cs.ApplyDefaults(cfg))
	var client C
	if s.p.Configure != nil {
		if client, err = s.p.Configure(ctx, cfg); err != nil {
			return &pb.ConfigureResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
		}
	}
	s.mu.Lock()
	s.clients[req.GetConfigId()] = client
	s.mu.Unlock()
	return &pb.ConfigureResponse{}, nil
}

func (s *server[C]) Read(ctx context.Context, req *pb.ReadRequest) (*pb.ReadResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	client, err := s.client(req.GetConfigId())
	if err != nil {
		return nil, err
	}
	state, err := decode(req.GetState(), sch.Type(), "state")
	if err != nil {
		return nil, err
	}
	if state.IsNull() {
		return &pb.ReadResponse{State: req.GetState(), PrivateData: req.GetPrivateData()}, nil
	}
	env, err := openEnvelope(req.GetPrivateData())
	if err != nil {
		return &pb.ReadResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	resp, err := r.Read(ctx, client, ReadRequest{State: state, Private: env.Data})
	if err != nil {
		return &pb.ReadResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	live, err := checkState(sch, resp.State, "Read")
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if resp.Private != nil {
		env.Data = resp.Private
	}
	out := &pb.ReadResponse{}
	if out.State, err = encode(live, sch.Type(), "state"); err != nil {
		return nil, err
	}
	if out.PrivateData, err = env.seal(); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return out, nil
}

func (s *server[C]) Plan(ctx context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	client, err := s.client(req.GetConfigId())
	if err != nil {
		return nil, err
	}
	ty := sch.Type()
	prior, err := decode(req.GetPriorState(), ty, "prior_state")
	if err != nil {
		return nil, err
	}
	observed, err := decode(req.GetObservedState(), ty, "observed_state")
	if err != nil {
		return nil, err
	}
	desired, err := decode(req.GetDesiredConfig(), ty, "desired_config")
	if err != nil {
		return nil, err
	}
	env, err := openEnvelope(req.GetPriorPrivateData())
	if err != nil {
		return &pb.PlanResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	rp, err := plan.PlanResource(plan.ResourceInput{
		Schema:    sch,
		Observed:  sch.ClearWriteOnly(observed),
		Desired:   desired,
		WriteOnly: env.writeOnly(),
	})
	if err != nil {
		return &pb.PlanResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	if m, ok := r.(PlanModifier[C]); ok {
		mreq := ModifyPlanRequest{Prior: prior, Observed: observed, Desired: desired, Private: env.Data}
		if err := m.ModifyPlan(ctx, client, mreq, rp); err != nil {
			return &pb.PlanResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
		}
		if !rp.Planned.IsValid() || !ty.Accepts(rp.Planned.Type()) {
			return nil, status.Error(codes.Internal, "ModifyPlan left a planned state of the wrong type")
		}
	}
	out := &pb.PlanResponse{
		Action:             wire.EncodeAction(rp.Action),
		WriteOnlyChanged:   rp.WriteOnlyChanged,
		PlannedPrivateData: req.GetPriorPrivateData(),
	}
	if out.PlannedState, err = encode(rp.Planned, ty, "planned_state"); err != nil {
		return nil, err
	}
	for _, p := range rp.RequiresReplace {
		out.RequiresReplace = append(out.RequiresReplace, wire.EncodePath(p))
	}
	return out, nil
}

func (s *server[C]) Apply(ctx context.Context, req *pb.ApplyRequest) (*pb.ApplyResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	client, err := s.client(req.GetConfigId())
	if err != nil {
		return nil, err
	}
	ty := sch.Type()
	prior, err := decode(req.GetPriorState(), ty, "prior_state")
	if err != nil {
		return nil, err
	}
	planned, err := decode(req.GetPlannedState(), ty, "planned_state")
	if err != nil {
		return nil, err
	}
	cfg, err := decode(req.GetConfig(), ty, "config")
	if err != nil {
		return nil, err
	}
	env, err := openEnvelope(req.GetPlannedPrivateData())
	if err != nil {
		return &pb.ApplyResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}

	action, err := wire.DecodeAction(req.GetAction())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if action == plan.ActionDelete {
		if prior.IsNull() {
			return nil, status.Error(codes.InvalidArgument, "delete needs a prior_state")
		}
		if err := r.Delete(ctx, client, DeleteRequest{State: prior, Private: env.Data}); err != nil {
			return &pb.ApplyResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
		}
		dv, err := encode(value.NullVal(ty), ty, "new_state")
		return &pb.ApplyResponse{NewState: dv}, err
	}
	if cfg.IsNull() || !cfg.IsWhollyKnown() {
		return nil, status.Error(codes.InvalidArgument, "config must be wholly known for create and update")
	}
	// Resource code sees the configuration the plan was made from, which
	// has defaults filled in.
	cfg = sch.ApplyDefaults(cfg)

	var state value.Value
	var private []byte
	var applyErr error
	switch action {
	case plan.ActionCreate:
		env = envelope{}
		var resp CreateResponse
		resp, applyErr = r.Create(ctx, client, CreateRequest{Config: cfg, Planned: planned})
		state, private = resp.State, resp.Private
	case plan.ActionUpdate:
		if prior.IsNull() {
			return nil, status.Error(codes.InvalidArgument, "update needs a prior_state")
		}
		var changed []string
		for _, name := range sch.AttributeNames() {
			if sch.Attributes[name].WriteOnly && env.writeOnly().Changed(name, cfg.Attr(name)) {
				changed = append(changed, name)
			}
		}
		var resp UpdateResponse
		resp, applyErr = r.Update(ctx, client, UpdateRequest{
			Prior: prior, Config: cfg, Planned: planned, Private: env.Data, WriteOnlyChanged: changed,
		})
		state, private = resp.State, resp.Private
		if private == nil {
			private = env.Data
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "Apply can't %s; the engine runs a replacement as a delete and a create", action)
	}

	out := &pb.ApplyResponse{Diagnostics: wire.ErrorDiagnostics(applyErr)}
	if applyErr != nil && (!state.IsValid() || state.IsNull()) {
		// Nothing changed, or the resource code couldn't say what did.
		return out, nil
	}
	// On success, or on a partial failure that still reports the state the
	// resource was left in, return that state so the engine records it.
	live, err := checkState(sch, state, action.String())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if env, err = env.withSalt(); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if applyErr == nil {
		env.Digests = plan.RecordWriteOnly(sch, cfg, env.Salt).Digests
	}
	env.Data = private
	if out.NewState, err = encode(live, ty, "new_state"); err != nil {
		return nil, err
	}
	if out.PrivateData, err = env.seal(); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return out, nil
}

func (s *server[C]) Import(ctx context.Context, req *pb.ImportRequest) (*pb.ImportResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	client, err := s.client(req.GetConfigId())
	if err != nil {
		return nil, err
	}
	imp, ok := r.(Importer[C])
	if !ok {
		return &pb.ImportResponse{Diagnostics: wire.ErrorDiagnostics(fmt.Errorf("%s doesn't support import", req.GetTypeName()))}, nil
	}
	resp, err := imp.Import(ctx, client, req.GetId())
	if err != nil {
		return &pb.ImportResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	live, err := checkState(sch, resp.State, "Import")
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if live.IsNull() {
		return &pb.ImportResponse{Diagnostics: wire.ErrorDiagnostics(fmt.Errorf("no %s with ID %q", req.GetTypeName(), req.GetId()))}, nil
	}
	env, err := envelope{Data: resp.Private}.withSalt()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	out := &pb.ImportResponse{}
	if out.State, err = encode(live, sch.Type(), "state"); err != nil {
		return nil, err
	}
	if out.PrivateData, err = env.seal(); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return out, nil
}

func (s *server[C]) UpgradeState(ctx context.Context, req *pb.UpgradeStateRequest) (*pb.UpgradeStateResponse, error) {
	r, sch, err := s.resource(req.GetTypeName())
	if err != nil {
		return nil, err
	}
	var v value.Value
	switch {
	case req.GetVersion() == sch.Version:
		if v, err = value.Unmarshal(req.GetRawState(), sch.Type()); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "raw_state: %v", err)
		}
	case req.GetVersion() > sch.Version:
		err = fmt.Errorf("state was written by a newer provider (schema version %d; this provider has %d)", req.GetVersion(), sch.Version)
	default:
		up, ok := r.(StateUpgrader)
		if !ok {
			err = fmt.Errorf("%s can't upgrade state from schema version %d", req.GetTypeName(), req.GetVersion())
			break
		}
		v, err = up.UpgradeState(ctx, req.GetVersion(), req.GetRawState())
	}
	if err != nil {
		return &pb.UpgradeStateResponse{Diagnostics: wire.ErrorDiagnostics(err)}, nil
	}
	live, err := checkState(sch, v, "UpgradeState")
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	dv, err := encode(live, sch.Type(), "upgraded_state")
	return &pb.UpgradeStateResponse{UpgradedState: dv}, err
}

// errNotProvider is returned by Serve when the program wasn't started by
// fleetrd.
var errNotProvider = errors.New("this program is a fleetrd provider plugin: fleetrd starts it when needed")
