package providerhost_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// The test binary doubles as a provider plugin: started with this
// variable set, it serves testProvider instead of running tests.
const asProvider = "FLEETRD_TEST_AS_PROVIDER"

func TestMain(m *testing.M) {
	switch os.Getenv(asProvider) {
	case "serve":
		providersdk.Serve(testProvider())
	case "fail":
		fmt.Fprintln(os.Stderr, "failing on purpose")
		os.Exit(3)
	}
	os.Exit(m.Run())
}

var boxSchema = &schema.Schema{
	Version: 1,
	Attributes: map[string]*schema.Attribute{
		"id":     {Type: value.String, Computed: true},
		"name":   {Type: value.String, Required: true, CreateOnly: true},
		"size":   {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
		"secret": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
	},
}

// box is a minimal resource kept in memory.
type box struct {
	mu   sync.Mutex
	n    int
	objs map[string]value.Value
}

func (b *box) Schema() *schema.Schema { return boxSchema }

func (b *box) Read(_ context.Context, _ struct{}, req providersdk.ReadRequest) (providersdk.ReadResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.objs[req.State.Attr("id").AsString()]
	if !ok {
		return providersdk.ReadResponse{State: value.NullVal(boxSchema.Type())}, nil
	}
	return providersdk.ReadResponse{State: v}, nil
}

func (b *box) Create(_ context.Context, _ struct{}, req providersdk.CreateRequest) (providersdk.CreateResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
	attrs := req.Config.AttrsMap()
	attrs["id"] = value.StringVal(fmt.Sprintf("box-%d", b.n))
	v := value.ObjectVal(attrs)
	b.objs[attrs["id"].AsString()] = v
	return providersdk.CreateResponse{State: v}, nil
}

func (b *box) Update(_ context.Context, _ struct{}, req providersdk.UpdateRequest) (providersdk.UpdateResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	attrs := req.Config.AttrsMap()
	attrs["id"] = req.Prior.Attr("id")
	v := value.ObjectVal(attrs)
	b.objs[attrs["id"].AsString()] = v
	return providersdk.UpdateResponse{State: v}, nil
}

func (b *box) Delete(_ context.Context, _ struct{}, req providersdk.DeleteRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objs, req.State.Attr("id").AsString())
	return nil
}

func testProvider() *providersdk.Provider[struct{}] {
	return &providersdk.Provider[struct{}]{
		Resources: map[string]providersdk.Resource[struct{}]{
			"Box.test": &box{objs: map[string]value.Value{}},
		},
	}
}

func start(t *testing.T) *providerhost.Client {
	t.Helper()
	c, err := providerhost.Start(context.Background(), os.Args[0], providerhost.StartOptions{
		Env:    []string{asProvider + "=serve"},
		Stderr: os.Stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return c
}

func cfg(name string, size int64, secret string) value.Value {
	s := value.NullVal(value.String)
	if secret != "" {
		s = value.StringVal(secret)
	}
	return value.ObjectVal(map[string]value.Value{
		"id":     value.NullVal(value.String),
		"name":   value.StringVal(name),
		"size":   value.NumberIntVal(size),
		"secret": s,
	})
}

// TestLifecycle drives one resource through create, read, no-op, update,
// replace and delete, over a real subprocess and socket.
func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	c := start(t)
	const conf = "default"
	const typ = "Box.test"

	sp, err := c.Schemas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := sp.Resources[typ]; got == nil || !got.Attributes["secret"].WriteOnly {
		t.Fatalf("schema = %+v", got)
	}
	if _, err := c.Configure(ctx, conf, value.NullVal(value.Object(nil))); err != nil {
		t.Fatal(err)
	}
	null := value.NullVal(boxSchema.Type())
	desired := cfg("alpha", 2, "s3cret")

	// Create.
	p, err := c.Plan(ctx, providerhost.PlanRequest{ConfigID: conf, TypeName: typ, Prior: null, Observed: null, Desired: desired})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != plan.ActionCreate || p.Planned.Attr("id").IsKnown() || len(p.WriteOnlyChanged) != 1 {
		t.Fatalf("create plan = %s %v %v", p.Action, p.Planned, p.WriteOnlyChanged)
	}
	applied, err := c.Apply(ctx, providerhost.ApplyRequest{
		ConfigID: conf, TypeName: typ, Action: plan.ActionCreate,
		Prior: null, Planned: p.Planned, Config: desired, PlannedPrivate: p.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	state := applied.State
	if state.Attr("id").AsString() != "box-1" || !state.Attr("secret").IsNull() {
		t.Fatalf("state after create = %v", state)
	}
	if len(applied.Private) == 0 {
		t.Fatal("no private data recorded for the write-only attribute")
	}

	// Read sees the same state.
	read, err := c.Read(ctx, conf, typ, state, applied.Private)
	if err != nil {
		t.Fatal(err)
	}
	if !read.State.Equal(state) {
		t.Errorf("read %v, want %v", read.State, state)
	}

	planFor := func(d value.Value) *providerhost.PlanResult {
		t.Helper()
		p, err := c.Plan(ctx, providerhost.PlanRequest{
			ConfigID: conf, TypeName: typ, Prior: state, Observed: read.State, Desired: d, PriorPrivate: read.Private,
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := planFor(desired); p.Action != plan.ActionNoop {
		t.Errorf("same config planned %s", p.Action)
	}
	if p := planFor(cfg("alpha", 2, "n3w")); p.Action != plan.ActionUpdate || len(p.WriteOnlyChanged) != 1 {
		t.Errorf("new secret planned %s %v", p.Action, p.WriteOnlyChanged)
	}
	if p := planFor(cfg("beta", 2, "s3cret")); p.Action != plan.ActionReplace || p.RequiresReplace[0].String() != "name" {
		t.Errorf("rename planned %s %v", p.Action, p.RequiresReplace)
	}

	// Update in place.
	up := planFor(cfg("alpha", 3, "s3cret"))
	if up.Action != plan.ActionUpdate {
		t.Fatalf("resize planned %s", up.Action)
	}
	applied, err = c.Apply(ctx, providerhost.ApplyRequest{
		ConfigID: conf, TypeName: typ, Action: plan.ActionUpdate,
		Prior: state, Planned: up.Planned, Config: cfg("alpha", 3, "s3cret"), PlannedPrivate: up.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := applied.State.Attr("size").AsInt64(); n != 3 {
		t.Errorf("size after update = %v", applied.State.Attr("size"))
	}

	// Delete, after which Read reports the resource gone.
	del := planFor(null)
	if del.Action != plan.ActionDelete {
		t.Fatalf("removal planned %s", del.Action)
	}
	if _, err := c.Apply(ctx, providerhost.ApplyRequest{
		ConfigID: conf, TypeName: typ, Action: plan.ActionDelete, Prior: applied.State, Planned: null, Config: null,
	}); err != nil {
		t.Fatal(err)
	}
	gone, err := c.Read(ctx, conf, typ, applied.State, applied.Private)
	if err != nil {
		t.Fatal(err)
	}
	if !gone.State.IsNull() {
		t.Errorf("read after delete = %v", gone.State)
	}
}

func TestErrors(t *testing.T) {
	ctx := context.Background()
	c := start(t)
	null := value.NullVal(boxSchema.Type())

	_, err := c.Plan(ctx, providerhost.PlanRequest{ConfigID: "never-configured", TypeName: "Box.test", Prior: null, Observed: null, Desired: cfg("a", 1, "")})
	if status.Code(errors.Unwrap(err)) != codes.FailedPrecondition {
		t.Errorf("unconfigured config ID: %v", err)
	}
	if _, err := c.Configure(ctx, "default", value.NullVal(value.Object(nil))); err != nil {
		t.Fatal(err)
	}
	_, err = c.Plan(ctx, providerhost.PlanRequest{ConfigID: "default", TypeName: "Nope.test", Prior: null, Observed: null, Desired: null})
	if err == nil || !strings.Contains(err.Error(), "doesn't serve Nope.test") {
		t.Errorf("unknown type: %v", err)
	}
	noName := value.ObjectVal(map[string]value.Value{
		"id": value.NullVal(value.String), "name": value.NullVal(value.String),
		"size": value.NullVal(value.Number), "secret": value.NullVal(value.String),
	})
	_, err = c.Plan(ctx, providerhost.PlanRequest{ConfigID: "default", TypeName: "Box.test", Prior: null, Observed: null, Desired: noName})
	if err == nil || !strings.Contains(err.Error(), "name: is required") {
		t.Errorf("missing required attribute: %v", err)
	}
}

func TestStartFailures(t *testing.T) {
	ctx := context.Background()
	_, err := providerhost.Start(ctx, os.Args[0], providerhost.StartOptions{Env: []string{asProvider + "=fail"}})
	if err == nil || !strings.Contains(err.Error(), "exited before it was ready") {
		t.Errorf("crashing provider: %v", err)
	}
	_, err = providerhost.Start(ctx, "/nonexistent/fleetrd-provider", providerhost.StartOptions{})
	if err == nil {
		t.Error("missing binary started")
	}
	// The test binary run without the provider variable runs tests rather
	// than listening, so it never becomes ready.
	_, err = providerhost.Start(ctx, os.Args[0], providerhost.StartOptions{
		Args: []string{"-test.run=^$"}, StartTimeout: 300 * time.Millisecond,
	})
	if err == nil {
		t.Error("provider that never listens started")
	}
}
