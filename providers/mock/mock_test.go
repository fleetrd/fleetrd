package mock_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
	"github.com/fleetrd/fleetrd/providers/mock"
)

// connect serves the mock in process and returns a host client for it.
func connect(t *testing.T, cloud *mock.Cloud) *providerhost.Client {
	t.Helper()
	p, err := mock.New(mock.Options{Cloud: cloud})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := providersdk.NewServer(p)
	if err != nil {
		t.Fatal(err)
	}
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	pb.RegisterProviderServiceServer(g, srv)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	conn, err := grpc.NewClient("passthrough:///mock",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	c := providerhost.NewClient(conn)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func configure(t *testing.T, c *providerhost.Client, id string, attrs map[string]value.Value) {
	t.Helper()
	full := map[string]value.Value{"latency": value.NullVal(value.String), "failOn": value.NullVal(value.Set(value.String)), "readOnly": value.NullVal(value.Bool)}
	for k, v := range attrs {
		full[k] = v
	}
	if _, err := c.Configure(context.Background(), id, value.ObjectVal(full)); err != nil {
		t.Fatal(err)
	}
}

func thing(name string, size int64, password string) value.Value {
	attrs := map[string]value.Value{}
	for n, a := range mock.ThingSchema().Attributes {
		attrs[n] = value.NullVal(a.Type)
	}
	attrs["name"] = value.StringVal(name)
	attrs["size"] = value.NumberIntVal(size)
	if password != "" {
		attrs["password"] = value.StringVal(password)
	}
	return value.ObjectVal(attrs)
}

func TestCreateDriftAndUpdate(t *testing.T) {
	ctx := context.Background()
	cloud := mock.NewCloud()
	c := connect(t, cloud)
	configure(t, c, "default", nil)
	null := value.NullVal(mock.ThingSchema().Type())
	desired := thing("alpha", 2, "hunter2")

	p, err := c.Plan(ctx, providerhost.PlanRequest{ConfigID: "default", TypeName: mock.ThingType, Prior: null, Observed: null, Desired: desired})
	if err != nil {
		t.Fatal(err)
	}
	created, err := c.Apply(ctx, providerhost.ApplyRequest{
		ConfigID: "default", TypeName: mock.ThingType, Action: plan.ActionCreate,
		Prior: null, Planned: p.Planned, Config: desired, PlannedPrivate: p.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := created.State.Attr("id").AsString()
	if id != "thing-1" || created.State.Attr("zone").AsString() != "zone-1" {
		t.Errorf("created %v", created.State)
	}
	stored, _ := cloud.Get(mock.ThingType, id)
	if stored.Attr("password").AsString() != "hunter2" {
		t.Error("the cloud didn't receive the write-only password")
	}
	if !created.State.Attr("password").IsNull() {
		t.Error("the write-only password leaked into state")
	}

	// Someone resizes the thing in the console: the next plan puts it back.
	attrs := stored.AttrsMap()
	attrs["size"] = value.NumberIntVal(9)
	cloud.Put(mock.ThingType, id, value.ObjectVal(attrs))
	live, err := c.Read(ctx, "default", mock.ThingType, created.State, created.Private)
	if err != nil {
		t.Fatal(err)
	}
	p, err = c.Plan(ctx, providerhost.PlanRequest{
		ConfigID: "default", TypeName: mock.ThingType, Prior: created.State, Observed: live.State, Desired: desired, PriorPrivate: live.Private,
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Action != plan.ActionUpdate || len(p.WriteOnlyChanged) != 0 {
		t.Fatalf("drift planned %s, write-only %v", p.Action, p.WriteOnlyChanged)
	}
	updated, err := c.Apply(ctx, providerhost.ApplyRequest{
		ConfigID: "default", TypeName: mock.ThingType, Action: plan.ActionUpdate,
		Prior: live.State, Planned: p.Planned, Config: desired, PlannedPrivate: p.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !updated.State.Equal(created.State) {
		t.Errorf("after correcting drift: %v, want %v", updated.State, created.State)
	}
	if s, _ := cloud.Get(mock.ThingType, id); s.Attr("password").AsString() != "hunter2" {
		t.Error("update without a password change lost the password")
	}
}

func TestInjectedFailuresAndLatency(t *testing.T) {
	ctx := context.Background()
	c := connect(t, mock.NewCloud())
	configure(t, c, "failing", map[string]value.Value{
		"failOn": value.SetVal(value.String, value.StringVal("plan:Thing.mock")),
	})
	configure(t, c, "slow", map[string]value.Value{"latency": value.StringVal("50ms")})
	null := value.NullVal(mock.ThingSchema().Type())
	req := providerhost.PlanRequest{TypeName: mock.ThingType, Prior: null, Observed: null, Desired: thing("a", 1, "")}

	req.ConfigID = "failing"
	if _, err := c.Plan(ctx, req); err == nil || !strings.Contains(err.Error(), "injected failure for plan") {
		t.Errorf("failOn: %v", err)
	}
	req.ConfigID = "slow"
	start := time.Now()
	if _, err := c.Plan(ctx, req); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("latency not applied: plan took %s", elapsed)
	}

	_, err := c.Configure(ctx, "bad", value.ObjectVal(map[string]value.Value{
		"latency": value.StringVal("soon"), "failOn": value.NullVal(value.Set(value.String)), "readOnly": value.NullVal(value.Bool),
	}))
	if err == nil || !strings.Contains(err.Error(), "latency: not a duration") {
		t.Errorf("bad latency: %v", err)
	}
}

func TestTypesNeedAnID(t *testing.T) {
	s := mock.ThingSchema()
	delete(s.Attributes, "id")
	if _, err := mock.New(mock.Options{Types: map[string]*schema.Schema{"Bad.mock": s}}); err == nil {
		t.Error("type without id accepted")
	}
}

func TestReadOnlyCredentials(t *testing.T) {
	ctx := context.Background()
	c := connect(t, mock.NewCloud())
	configure(t, c, "rw", nil)
	configure(t, c, "ro", map[string]value.Value{"readOnly": value.BoolVal(true)})
	null := value.NullVal(mock.ThingSchema().Type())
	desired := thing("a", 1, "")

	// Planning, reading and importing work; every write is refused.
	p, err := c.Plan(ctx, providerhost.PlanRequest{ConfigID: "ro", TypeName: mock.ThingType, Prior: null, Observed: null, Desired: desired})
	if err != nil {
		t.Fatal(err)
	}
	create := providerhost.ApplyRequest{
		TypeName: mock.ThingType, Action: plan.ActionCreate,
		Prior: null, Planned: p.Planned, Config: desired, PlannedPrivate: p.PlannedPrivate,
	}
	create.ConfigID = "ro"
	if _, err := c.Apply(ctx, create); err == nil || !strings.Contains(err.Error(), "read-only credentials can't create") {
		t.Fatalf("create with read-only credentials: %v", err)
	}
	create.ConfigID = "rw"
	made, err := c.Apply(ctx, create)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(ctx, "ro", mock.ThingType, made.State, made.Private); err != nil {
		t.Errorf("read with read-only credentials: %v", err)
	}
	if _, err := c.Import(ctx, "ro", mock.ThingType, made.State.Attr("id").AsString()); err != nil {
		t.Errorf("import with read-only credentials: %v", err)
	}
	del := providerhost.ApplyRequest{
		ConfigID: "ro", TypeName: mock.ThingType, Action: plan.ActionDelete,
		Prior: made.State, Planned: null, Config: null, PlannedPrivate: made.Private,
	}
	if _, err := c.Apply(ctx, del); err == nil || !strings.Contains(err.Error(), "read-only credentials can't delete") {
		t.Errorf("delete with read-only credentials: %v", err)
	}
}
