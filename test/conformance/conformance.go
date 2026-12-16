// Package conformance checks that a provider follows the rules of the
// provider protocol. Every provider runs it in its tests against real
// resources: the mock provider against its in-memory cloud, a cloud
// provider against a sandbox account.
//
// A provider's test describes each resource type with configurations to
// create, update and replace it, then calls Run:
//
//	func TestConformance(t *testing.T) {
//		conformance.Run(t, conformance.Provider{
//			Client: conformance.ServeInProcess(t, server),
//			Resources: []conformance.Resource{{
//				Type:    "Thing.mock",
//				Create:  map[string]any{"name": "a", "size": 2},
//				Update:  map[string]any{"name": "a", "size": 3},
//				Replace: map[string]any{"name": "b", "size": 3},
//			}},
//		})
//	}
//
// For each type, Run creates a resource, then updates, replaces, imports
// and deletes it, checking at every step that:
//
//   - planning succeeds with read-only credentials and changes nothing;
//   - Apply returns state that matches the plan, with every unknown value
//     now known;
//   - planning again right after an apply shows no changes;
//   - import followed by a plan shows no changes, apart from write-only
//     values, which can't be read back;
//   - a change to a create-only attribute plans as a replacement;
//   - calls naming a provider configuration the provider doesn't know are
//     refused with FAILED_PRECONDITION before anything happens, so the
//     engine can configure a restarted provider again and retry;
//   - configuration values that aren't known yet plan as unknown;
//   - write-only values are never stored, and sensitive values come back
//     marked;
//   - deleting removes the resource, deleting it again succeeds, and
//     importing it fails.
//
// Run deletes what it created when it finishes, including after a failure.
package conformance

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Provider describes the provider under test.
type Provider struct {
	// Client talks to the provider, for example one from
	// providerhost.Start or ServeInProcess.
	Client *providerhost.Client

	// Config is the provider configuration resources are managed with, as
	// it would be decoded from YAML. Nil leaves every setting unset.
	Config map[string]any

	// ReadOnlyConfig, if set, is a provider configuration whose credentials
	// can only read. The suite refreshes, plans and imports with it, which
	// shows that planning works without write access and changes nothing.
	ReadOnlyConfig map[string]any

	// Resources are the resource types to check.
	Resources []Resource
}

// Resource describes how to exercise one resource type. Configurations are
// given as they would be decoded from YAML.
type Resource struct {
	// Type is the type name, such as Bucket.s3.aws.
	Type string

	// Create configures a new resource. Set write-only attributes here, so
	// the suite can check they're never stored.
	Create map[string]any

	// Update, if set, changes Create in place. It must leave every
	// create-only attribute as Create has it.
	Update map[string]any

	// Replace, if set, changes at least one create-only attribute of
	// Update, or of Create when Update isn't set.
	Replace map[string]any

	// ImportID, if set, returns the ID Import adopts a resource by, given
	// its state.
	ImportID func(state value.Value) string
}

// The provider configurations the suite sets up, and one it never does.
const (
	configID   = "conformance"
	readOnlyID = "conformance-read-only"
	unknownID  = "conformance-unknown"
)

// Run checks every resource type in p, each in its own subtest.
func Run(t *testing.T, p Provider) {
	t.Helper()
	if p.Client == nil {
		t.Fatal("conformance: Provider.Client is nil")
	}
	if len(p.Resources) == 0 {
		t.Fatal("conformance: no resource types to check")
	}
	sp, err := p.Client.Schemas(t.Context())
	if err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	configure(t, p.Client, sp.Config, configID, p.Config)
	if p.ReadOnlyConfig != nil {
		configure(t, p.Client, sp.Config, readOnlyID, p.ReadOnlyConfig)
	}
	for _, r := range p.Resources {
		t.Run(r.Type, func(t *testing.T) {
			s := sp.Resources[r.Type]
			if s == nil {
				t.Fatalf("the provider doesn't serve %s", r.Type)
			}
			k := &checker{c: p.Client, s: s, r: r, readOnly: p.ReadOnlyConfig != nil, state: value.NullVal(s.Type())}
			k.run(t)
		})
	}
}

func configure(t *testing.T, c *providerhost.Client, cs *schema.Schema, id string, data map[string]any) {
	t.Helper()
	if cs == nil {
		cs = &schema.Schema{}
	}
	cfg := value.NullVal(cs.Type())
	if data != nil {
		var err error
		if cfg, err = cs.DecodeConfig(data); err != nil {
			t.Fatalf("provider configuration %q: %v", id, err)
		}
	}
	if _, err := c.Configure(t.Context(), id, cfg); err != nil {
		t.Fatalf("Configure %q: %v", id, err)
	}
}

// checker walks one resource through its life. Steps run in order and
// share the resource the earlier steps left behind.
type checker struct {
	c        *providerhost.Client
	s        *schema.Schema
	r        Resource
	readOnly bool

	create, update, replace value.Value // decoded configurations

	cfg   value.Value // the configuration last applied
	state value.Value // the resource's current state, null if none exists
	priv  []byte
}

func (k *checker) run(t *testing.T) {
	t.Cleanup(func() { k.cleanup(t) })
	steps := []struct {
		name string
		f    func(*testing.T)
		skip string // why the step doesn't apply
		// blocking steps leave the resource in the state later steps
		// expect, so a failure ends the run.
		blocking bool
	}{
		{"configurations are valid", k.validate, "", true},
		{"unknown values plan as unknown", k.unknowns, "", false},
		{"create", k.createStep, "", true},
		{"plan after create shows no changes", k.noop, "", true},
		{"unknown configurations are refused", k.unknownConfig, "", false},
		{"a refused delete deletes nothing", k.refusedDelete, "", true},
		{"planning changes nothing", k.planningChangesNothing, "", false},
		{"update", k.updateStep, skipIf(k.r.Update == nil, "no Update configuration"), true},
		{"replace", k.replaceStep, skipIf(k.r.Replace == nil, "no Replace configuration"), true},
		{"import", k.importStep, skipIf(k.r.ImportID == nil, "no ImportID"), false},
		{"upgrade state", k.upgradeStep, "", false},
		{"delete", k.deleteStep, "", true},
	}
	for _, st := range steps {
		ok := t.Run(st.name, func(t *testing.T) {
			if st.skip != "" {
				t.Skip(st.skip)
			}
			st.f(t)
		})
		if !ok && st.blocking {
			t.Logf("stopping: later steps depend on %q", st.name)
			return
		}
	}
}

func skipIf(cond bool, why string) string {
	if cond {
		return why
	}
	return ""
}

func (k *checker) null() value.Value { return value.NullVal(k.s.Type()) }

// validate decodes the configurations and checks they describe the changes
// their names promise.
func (k *checker) validate(t *testing.T) {
	if k.r.Create == nil {
		t.Fatal("Resource.Create is required")
	}
	for _, c := range []struct {
		name string
		data map[string]any
		dst  *value.Value
	}{{"Create", k.r.Create, &k.create}, {"Update", k.r.Update, &k.update}, {"Replace", k.r.Replace, &k.replace}} {
		if c.data == nil {
			continue
		}
		v, err := k.s.DecodeConfig(c.data)
		if err != nil {
			t.Fatalf("%s doesn't fit the schema: %v", c.name, err)
		}
		if _, err := k.c.ValidateConfig(t.Context(), k.r.Type, v); err != nil {
			t.Fatalf("ValidateConfig rejected %s: %v", c.name, err)
		}
		*c.dst = v
	}
	if k.update.IsValid() {
		if changed := k.changed(k.create, k.update, isCreateOnly); len(changed) > 0 {
			t.Fatalf("Update changes create-only attributes %v; changes that replace the resource belong in Replace", changed)
		}
	}
	if k.replace.IsValid() {
		before := k.create
		if k.update.IsValid() {
			before = k.update
		}
		if len(k.changed(before, k.replace, isCreateOnly)) == 0 {
			t.Fatal("Replace changes no create-only attribute, so it can't cause a replacement")
		}
	}
}

// unknowns plans a resource whose configured values all come from
// resources that don't exist yet.
func (k *checker) unknowns(t *testing.T) {
	attrs := k.create.AttrsMap()
	var names []string
	for _, name := range k.s.AttributeNames() {
		if !attrs[name].IsNull() {
			attrs[name] = value.UnknownVal(k.s.Attributes[name].Type)
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		t.Skip("Create sets no attributes")
	}
	cfg := value.ObjectVal(attrs)
	if _, err := k.c.ValidateConfig(t.Context(), k.r.Type, cfg); err != nil {
		t.Fatalf("ValidateConfig rejected unknown values: %v", err)
	}
	for _, id := range k.configIDs() {
		p := k.plan(t, id, k.null(), k.null(), cfg, nil)
		if p.Action != plan.ActionCreate {
			t.Errorf("%s: planned %s, want create", credentials(id), p.Action)
		}
		for _, name := range names {
			if !k.s.Attributes[name].WriteOnly && p.Planned.Attr(name).IsWhollyKnown() {
				t.Errorf("%s: %s is unknown in the configuration but planned as %v", credentials(id), name, p.Planned.Attr(name))
			}
		}
	}
}

func (k *checker) createStep(t *testing.T) {
	p := k.plan(t, configID, k.null(), k.null(), k.create, nil)
	if p.Action != plan.ActionCreate {
		t.Fatalf("planned %s, want create", p.Action)
	}
	k.checkPlanFollowsConfig(t, p.Planned, k.create)
	if want := k.changed(k.null(), k.create, isWriteOnly); !sameNames(p.WriteOnlyChanged, want) {
		t.Errorf("plan lists write-only changes %v, want %v", p.WriteOnlyChanged, want)
	}
	if k.readOnly {
		rp := k.plan(t, readOnlyID, k.null(), k.null(), k.create, nil)
		if rp.Action != p.Action || !same(rp.Planned, p.Planned) {
			t.Errorf("read-only credentials planned %s %v; full credentials planned %s %v", rp.Action, rp.Planned, p.Action, p.Planned)
		}
	}
	res := k.apply(t, plan.ActionCreate, k.null(), p, k.create)
	k.checkApplied(t, p.Planned, res, k.create)
}

func (k *checker) noop(t *testing.T) { k.planAgain(t) }

// planAgain refreshes the resource and plans its last applied
// configuration, which must show no changes.
func (k *checker) planAgain(t *testing.T) {
	t.Helper()
	for _, id := range k.configIDs() {
		live := k.read(t, id)
		p := k.plan(t, id, k.state, live.State, k.cfg, live.Private)
		if p.Action != plan.ActionNoop {
			t.Errorf("%s: planning again planned %s, want no changes: %s", credentials(id), p.Action, k.diff(live.State, p.Planned))
		} else if !same(p.Planned, live.State) {
			t.Errorf("%s: a plan with no changes has a planned state that differs from the live one: %s", credentials(id), k.diff(live.State, p.Planned))
		}
		if id == configID {
			k.state, k.priv = live.State, live.Private
		}
	}
}

// unknownConfig makes calls that name a provider configuration the
// provider was never given.
func (k *checker) unknownConfig(t *testing.T) {
	ctx := t.Context()
	_, err := k.c.Read(ctx, unknownID, k.r.Type, k.state, k.priv)
	refused(t, "Read", err)
	_, err = k.c.Plan(ctx, providerhost.PlanRequest{
		ConfigID: unknownID, TypeName: k.r.Type, Prior: k.state, Observed: k.state, Desired: k.null(), PriorPrivate: k.priv,
	})
	refused(t, "Plan", err)
	if k.r.ImportID != nil {
		_, err = k.c.Import(ctx, unknownID, k.r.Type, k.r.ImportID(k.state))
		refused(t, "Import", err)
	}
}

// refusedDelete deletes the resource under a provider configuration the
// provider was never given. The engine retries such a call once it has
// configured the provider, so it must not have done anything.
func (k *checker) refusedDelete(t *testing.T) {
	del := k.deleteRequest(k.state, k.priv)
	del.ConfigID = unknownID
	_, err := k.c.Apply(t.Context(), del)
	refused(t, "Apply", err)
	live, err := k.c.Read(t.Context(), configID, k.r.Type, k.state, k.priv)
	switch {
	case err != nil:
		t.Fatalf("Read after the refused delete: %v", err)
	case live.State.IsNull():
		t.Fatal("a delete refused for an unknown configuration deleted the resource")
	}
}

func refused(t *testing.T, call string, err error) {
	t.Helper()
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("%s under a configuration the provider doesn't know returned %v; want a FAILED_PRECONDITION error", call, err)
	}
}

// planningChangesNothing plans every change the configurations allow, then
// checks the resource is as it was.
func (k *checker) planningChangesNothing(t *testing.T) {
	id := configID
	if k.readOnly {
		id = readOnlyID
	}
	before := k.read(t, configID).State
	for _, desired := range []value.Value{k.null(), k.update, k.replace} {
		if !desired.IsValid() {
			continue
		}
		live := k.read(t, id)
		k.plan(t, id, k.state, live.State, desired, live.Private)
	}
	if after := k.read(t, configID).State; !same(after, before) {
		t.Errorf("planning changed the resource: %s", k.diff(before, after))
	}
}

func (k *checker) updateStep(t *testing.T) {
	live := k.read(t, configID)
	p := k.plan(t, configID, k.state, live.State, k.update, live.Private)
	if p.Action != plan.ActionUpdate {
		t.Fatalf("planned %s, want update: %s", p.Action, k.diff(live.State, p.Planned))
	}
	if want := k.changed(k.cfg, k.update, isWriteOnly); !sameNames(p.WriteOnlyChanged, want) {
		t.Errorf("plan lists write-only changes %v, want %v", p.WriteOnlyChanged, want)
	}
	res := k.apply(t, plan.ActionUpdate, live.State, p, k.update)
	k.checkApplied(t, p.Planned, res, k.update)
	k.planAgain(t)
}

func (k *checker) replaceStep(t *testing.T) {
	live := k.read(t, configID)
	p := k.plan(t, configID, k.state, live.State, k.replace, live.Private)
	if p.Action != plan.ActionReplace {
		t.Fatalf("planned %s, want replace: %s", p.Action, k.diff(live.State, p.Planned))
	}
	var reasons []string
	for _, path := range p.RequiresReplace {
		if name, ok := path[0].AttrName(); ok && !slices.Contains(reasons, name) {
			reasons = append(reasons, name)
		}
	}
	for _, name := range k.changed(k.cfg, k.replace, isCreateOnly) {
		if !slices.Contains(reasons, name) {
			t.Errorf("create-only attribute %s changed, but the plan doesn't list it as a reason to replace", name)
		}
	}
	for _, name := range reasons {
		if a := k.s.Attributes[name]; a == nil || !a.CreateOnly {
			t.Errorf("the plan lists %s as a reason to replace, but it isn't a create-only attribute", name)
		}
	}
	// The engine runs a replacement as a delete, then a create.
	k.deleteCurrent(t, live.State, live.Private)
	res := k.apply(t, plan.ActionCreate, k.null(), p, k.replace)
	k.checkApplied(t, p.Planned, res, k.replace)
	k.planAgain(t)
}

func (k *checker) importStep(t *testing.T) {
	ctx := t.Context()
	id := configID
	if k.readOnly {
		id = readOnlyID
	}
	importID := k.r.ImportID(k.state)
	imp, err := k.c.Import(ctx, id, k.r.Type, importID)
	if err != nil {
		t.Fatalf("Import %q (%s): %v", importID, credentials(id), err)
	}
	if !same(imp.State, k.state) {
		t.Errorf("Import returned a different state than Read: %s", k.diff(k.state, imp.State))
	}
	// Adopt the imported resource as the engine would: refresh it, then
	// plan the configuration it was created with.
	live, err := k.c.Read(ctx, configID, k.r.Type, imp.State, imp.Private)
	if err != nil {
		t.Fatalf("Read after import: %v", err)
	}
	p := k.plan(t, configID, imp.State, live.State, k.cfg, live.Private)
	switch {
	case p.Action == plan.ActionNoop:
	case p.Action == plan.ActionUpdate && len(p.WriteOnlyChanged) > 0 && k.sameExceptWriteOnly(p.Planned, live.State):
		// Write-only values can't be read back, so an imported resource
		// plans to set them again.
	default:
		t.Errorf("after import, planned %s, want no changes apart from write-only attributes: %s", p.Action, k.diff(live.State, p.Planned))
	}
}

func (k *checker) upgradeStep(t *testing.T) {
	ctx := t.Context()
	raw, err := value.Marshal(k.state, k.s.Type())
	if err != nil {
		t.Fatal(err)
	}
	res, err := k.c.UpgradeState(ctx, k.r.Type, k.s.Version, raw)
	if err != nil {
		t.Fatalf("UpgradeState at the current schema version %d: %v", k.s.Version, err)
	}
	if !same(res.State, k.state) {
		t.Errorf("UpgradeState at the current schema version changed the state: %s", k.diff(k.state, res.State))
	}
	if _, err := k.c.UpgradeState(ctx, k.r.Type, k.s.Version+1, raw); err == nil {
		t.Errorf("UpgradeState accepted state from a newer schema version, %d", k.s.Version+1)
	}
}

func (k *checker) deleteStep(t *testing.T) {
	ctx := t.Context()
	live := k.read(t, configID)
	for _, id := range k.configIDs() {
		if p := k.plan(t, id, k.state, live.State, k.null(), live.Private); p.Action != plan.ActionDelete {
			t.Fatalf("%s: planned %s, want delete", credentials(id), p.Action)
		}
	}
	gone, gonePriv := live.State, live.Private
	k.deleteCurrent(t, live.State, live.Private)

	after, err := k.c.Read(ctx, configID, k.r.Type, gone, gonePriv)
	switch {
	case err != nil:
		t.Errorf("Read after delete: %v", err)
	case !after.State.IsNull():
		t.Errorf("the resource still exists after delete: %v", after.State)
	}
	if p := k.plan(t, configID, gone, k.null(), k.null(), nil); p.Action != plan.ActionNoop {
		t.Errorf("planning a deleted resource with no configuration planned %s, want no changes", p.Action)
	}
	if _, err := k.c.Apply(ctx, k.deleteRequest(gone, gonePriv)); err != nil {
		t.Errorf("deleting a resource that's already gone must succeed: %v", err)
	}
	if k.r.ImportID != nil {
		if _, err := k.c.Import(ctx, configID, k.r.Type, k.r.ImportID(gone)); err == nil {
			t.Error("importing a deleted resource succeeded, want an error")
		}
	}
}

func (k *checker) cleanup(t *testing.T) {
	if !k.state.IsValid() || k.state.IsNull() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := k.c.Apply(ctx, k.deleteRequest(k.state, k.priv)); err != nil {
		t.Errorf("couldn't delete the %s the suite created, %v: %v", k.r.Type, k.state, err)
	}
}

// The provider calls, failing the test on errors.

func (k *checker) configIDs() []string {
	if k.readOnly {
		return []string{configID, readOnlyID}
	}
	return []string{configID}
}

func credentials(id string) string {
	if id == readOnlyID {
		return "with read-only credentials"
	}
	return "with full credentials"
}

func (k *checker) read(t *testing.T, id string) *providerhost.ReadResult {
	t.Helper()
	res, err := k.c.Read(t.Context(), id, k.r.Type, k.state, k.priv)
	if err != nil {
		t.Fatalf("Read %s: %v", credentials(id), err)
	}
	if res.State.IsNull() {
		t.Fatalf("Read %s says the resource doesn't exist", credentials(id))
	}
	return res
}

func (k *checker) plan(t *testing.T, id string, prior, observed, desired value.Value, priv []byte) *providerhost.PlanResult {
	t.Helper()
	p, err := k.c.Plan(t.Context(), providerhost.PlanRequest{
		ConfigID: id, TypeName: k.r.Type, Prior: prior, Observed: observed, Desired: desired, PriorPrivate: priv,
	})
	if err != nil {
		t.Fatalf("Plan %s: %v", credentials(id), err)
	}
	return p
}

// apply runs a create or update and records the resource it leaves.
func (k *checker) apply(t *testing.T, action plan.Action, prior value.Value, p *providerhost.PlanResult, cfg value.Value) *providerhost.ApplyResult {
	t.Helper()
	res, err := k.c.Apply(t.Context(), providerhost.ApplyRequest{
		ConfigID: configID, TypeName: k.r.Type, Action: action,
		Prior: prior, Planned: p.Planned, Config: cfg, PlannedPrivate: p.PlannedPrivate,
	})
	if res != nil && !res.State.IsNull() {
		k.state, k.priv = res.State, res.Private
	}
	if err != nil {
		t.Fatalf("Apply %s: %v", action, err)
	}
	if res.State.IsNull() {
		t.Fatalf("Apply %s returned no state", action)
	}
	k.cfg = cfg
	return res
}

func (k *checker) deleteRequest(state value.Value, priv []byte) providerhost.ApplyRequest {
	return providerhost.ApplyRequest{
		ConfigID: configID, TypeName: k.r.Type, Action: plan.ActionDelete,
		Prior: state, Planned: k.null(), Config: k.null(), PlannedPrivate: priv,
	}
}

func (k *checker) deleteCurrent(t *testing.T, state value.Value, priv []byte) {
	t.Helper()
	res, err := k.c.Apply(t.Context(), k.deleteRequest(state, priv))
	if err != nil {
		t.Fatalf("Apply delete: %v", err)
	}
	if !res.State.IsNull() {
		t.Fatalf("Apply delete returned state %v, want none", res.State)
	}
	k.state, k.priv = k.null(), nil
}

// The rules a plan and an applied state must follow.

// checkPlanFollowsConfig checks a create plan against its configuration.
func (k *checker) checkPlanFollowsConfig(t *testing.T, planned, cfg value.Value) {
	t.Helper()
	for _, name := range k.s.AttributeNames() {
		a := k.s.Attributes[name]
		c, p := cfg.Attr(name), planned.Attr(name)
		switch {
		case a.WriteOnly:
			if !p.IsNull() {
				t.Errorf("write-only attribute %s is in the plan", name)
			}
		case !c.IsNull() && c.IsWhollyKnown():
			if !equivalent(a, p, c) {
				t.Errorf("%s: configured %s, planned %s", name, show(a, c), show(a, p))
			}
		case a.Default.IsValid():
			if !same(p, a.Default) {
				t.Errorf("%s: default %s, planned %s", name, show(a, a.Default), show(a, p))
			}
		case !a.Computed && !p.IsNull():
			t.Errorf("%s isn't configured and isn't computed, but is planned as %s", name, show(a, p))
		}
	}
}

// checkApplied checks the state Apply returned against the plan.
func (k *checker) checkApplied(t *testing.T, planned value.Value, res *providerhost.ApplyResult, cfg value.Value) {
	t.Helper()
	for _, name := range k.s.AttributeNames() {
		a := k.s.Attributes[name]
		got, want := res.State.Attr(name), planned.Attr(name)
		switch {
		case a.WriteOnly:
			if !got.IsNull() {
				t.Errorf("write-only attribute %s was stored in state", name)
			}
			if v := cfg.Attr(name).UnmarkDeep(); !v.IsNull() && v.Type().Equal(value.String) && len(v.AsString()) >= 4 &&
				bytes.Contains(res.Private, []byte(v.AsString())) {
				t.Errorf("private data holds the write-only value of %s", name)
			}
		case want.IsWhollyKnown() && !equivalent(a, got, want):
			t.Errorf("%s: planned %s, applied %s", name, show(a, want), show(a, got))
		}
		if a.Sensitive && !got.IsNull() && !got.IsSensitive() {
			t.Errorf("sensitive attribute %s came back without a sensitive mark", name)
		}
	}
}

func (k *checker) sameExceptWriteOnly(a, b value.Value) bool {
	for _, name := range k.s.AttributeNames() {
		if !k.s.Attributes[name].WriteOnly && !same(a.Attr(name), b.Attr(name)) {
			return false
		}
	}
	return true
}

func isCreateOnly(a *schema.Attribute) bool { return a.CreateOnly }
func isWriteOnly(a *schema.Attribute) bool  { return a.WriteOnly }

// changed lists the attributes matching keep whose values differ between
// two configurations. A null configuration has every attribute unset.
func (k *checker) changed(from, to value.Value, keep func(*schema.Attribute) bool) []string {
	var names []string
	for _, name := range k.s.AttributeNames() {
		a := k.s.Attributes[name]
		if !keep(a) {
			continue
		}
		f, g := value.NullVal(a.Type), value.NullVal(a.Type)
		if !from.IsNull() {
			f = from.Attr(name)
		}
		if !to.IsNull() {
			g = to.Attr(name)
		}
		if !same(f, g) {
			names = append(names, name)
		}
	}
	return names
}

// diff describes how two states differ, attribute by attribute, without
// showing sensitive values.
func (k *checker) diff(from, to value.Value) string {
	if from.IsNull() || to.IsNull() {
		return fmt.Sprintf("%v → %v", from, to)
	}
	var parts []string
	for _, name := range k.s.AttributeNames() {
		a := k.s.Attributes[name]
		if f, g := from.Attr(name), to.Attr(name); !same(f, g) {
			parts = append(parts, fmt.Sprintf("%s: %s → %s", name, show(a, f), show(a, g)))
		}
	}
	if len(parts) == 0 {
		return "no attribute differs"
	}
	return strings.Join(parts, "; ")
}

func show(a *schema.Attribute, v value.Value) string {
	switch {
	case !a.Sensitive && !a.WriteOnly, v.IsNull():
		return v.String()
	case !v.IsKnown():
		return "(unknown)"
	}
	return "(sensitive value)"
}

func same(a, b value.Value) bool { return a.UnmarkDeep().Equal(b.UnmarkDeep()) }

// equivalent reports whether two values of an attribute are the same, once
// normalized.
func equivalent(a *schema.Attribute, x, y value.Value) bool { return a.Normalizer.Equivalent(x, y) }

func sameNames(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
