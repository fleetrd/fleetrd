package providerhost_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
	"github.com/fleetrd/fleetrd/test/conformance"
)

var noteSchema = &schema.Schema{Attributes: map[string]*schema.Attribute{
	"id":   {Type: value.String, Computed: true},
	"text": {Type: value.String, Required: true},
}}

// notes is a resource kept in memory. Its client is the account name the
// provider configuration gave.
type notes struct {
	mu      sync.Mutex
	objs    map[string]value.Value
	creates int
}

func (n *notes) Schema() *schema.Schema { return noteSchema }

func (n *notes) Read(_ context.Context, _ string, req providersdk.ReadRequest) (providersdk.ReadResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	v, ok := n.objs[req.State.Attr("id").AsString()]
	if !ok {
		return providersdk.ReadResponse{State: value.NullVal(noteSchema.Type())}, nil
	}
	return providersdk.ReadResponse{State: v}, nil
}

func (n *notes) Create(_ context.Context, _ string, req providersdk.CreateRequest) (providersdk.CreateResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.creates++
	attrs := req.Config.AttrsMap()
	attrs["id"] = value.StringVal(fmt.Sprintf("note-%d", n.creates))
	v := value.ObjectVal(attrs)
	n.objs[attrs["id"].AsString()] = v
	return providersdk.CreateResponse{State: v}, nil
}

func (n *notes) Update(context.Context, string, providersdk.UpdateRequest) (providersdk.UpdateResponse, error) {
	return providersdk.UpdateResponse{}, errors.New("not used")
}

func (n *notes) Delete(context.Context, string, providersdk.DeleteRequest) error {
	return errors.New("not used")
}

// restartable is a provider served in process that the test can restart.
// A restart replaces the server with a new one that has forgotten every
// configuration, as a new provider process would have. The notes survive,
// as cloud resources survive a provider restart.
type restartable struct {
	pb.UnimplementedProviderServiceServer

	p     *providersdk.Provider[string]
	notes *notes
	reads atomic.Int64

	mu         sync.Mutex
	srv        pb.ProviderServiceServer
	attempts   int      // Configure calls, across restarts
	configured []string // accounts configured, across restarts
	expired    bool     // makes Configure fail, as expired credentials would
	forgetful  bool     // restarts before every Read
}

func newRestartable() *restartable {
	r := &restartable{notes: &notes{objs: map[string]value.Value{}}}
	r.p = &providersdk.Provider[string]{
		ConfigSchema: &schema.Schema{Attributes: map[string]*schema.Attribute{
			"account": {Type: value.String, Required: true},
		}},
		Configure: func(_ context.Context, cfg value.Value) (string, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.attempts++
			if r.expired {
				return "", errors.New("credentials expired")
			}
			account := cfg.Attr("account").AsString()
			r.configured = append(r.configured, account)
			return account, nil
		},
		Resources: map[string]providersdk.Resource[string]{"Note.test": r.notes},
	}
	r.restart()
	return r
}

func (r *restartable) restart() {
	srv, err := providersdk.NewServer(r.p)
	if err != nil {
		panic(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.srv = srv
}

func (r *restartable) set(f func(*restartable)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

func (r *restartable) log() (attempts int, configured []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts, slices.Clone(r.configured)
}

func (r *restartable) server() pb.ProviderServiceServer {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.srv
}

func (r *restartable) GetSchema(ctx context.Context, req *pb.GetSchemaRequest) (*pb.GetSchemaResponse, error) {
	return r.server().GetSchema(ctx, req)
}

func (r *restartable) ValidateConfig(ctx context.Context, req *pb.ValidateConfigRequest) (*pb.ValidateConfigResponse, error) {
	return r.server().ValidateConfig(ctx, req)
}

func (r *restartable) Configure(ctx context.Context, req *pb.ConfigureRequest) (*pb.ConfigureResponse, error) {
	return r.server().Configure(ctx, req)
}

func (r *restartable) Read(ctx context.Context, req *pb.ReadRequest) (*pb.ReadResponse, error) {
	r.reads.Add(1)
	r.mu.Lock()
	forgetful := r.forgetful
	r.mu.Unlock()
	if forgetful {
		r.restart()
	}
	return r.server().Read(ctx, req)
}

func (r *restartable) Plan(ctx context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	return r.server().Plan(ctx, req)
}

func (r *restartable) Apply(ctx context.Context, req *pb.ApplyRequest) (*pb.ApplyResponse, error) {
	return r.server().Apply(ctx, req)
}

func (r *restartable) Import(ctx context.Context, req *pb.ImportRequest) (*pb.ImportResponse, error) {
	return r.server().Import(ctx, req)
}

func (r *restartable) UpgradeState(ctx context.Context, req *pb.UpgradeStateRequest) (*pb.UpgradeStateResponse, error) {
	return r.server().UpgradeState(ctx, req)
}

func account(name string) value.Value {
	return value.ObjectVal(map[string]value.Value{"account": value.StringVal(name)})
}

func configureAccount(t *testing.T, c *providerhost.Client, id, name string) {
	t.Helper()
	if _, err := c.Configure(t.Context(), id, account(name)); err != nil {
		t.Fatal(err)
	}
}

// createNote plans and applies a new note, restarting the provider in
// between if restart is set.
func createNote(t *testing.T, c *providerhost.Client, r *restartable, configID string, restart bool) value.Value {
	t.Helper()
	null := value.NullVal(noteSchema.Type())
	desired := value.ObjectVal(map[string]value.Value{"id": value.NullVal(value.String), "text": value.StringVal("hello")})
	p, err := c.Plan(t.Context(), providerhost.PlanRequest{ConfigID: configID, TypeName: "Note.test", Prior: null, Observed: null, Desired: desired})
	if err != nil {
		t.Fatal(err)
	}
	if restart {
		r.restart()
	}
	res, err := c.Apply(t.Context(), providerhost.ApplyRequest{
		ConfigID: configID, TypeName: "Note.test", Action: plan.ActionCreate,
		Prior: null, Planned: p.Planned, Config: desired, PlannedPrivate: p.PlannedPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.State
}

func TestReconfiguresAfterRestart(t *testing.T) {
	r := newRestartable()
	c := conformance.ServeInProcess(t, r)
	configureAccount(t, c, "prod", "111")
	configureAccount(t, c, "dev", "222")

	// An Apply the restarted provider refuses is retried, and makes one
	// note, not two.
	note := createNote(t, c, r, "prod", true)
	if r.notes.creates != 1 {
		t.Errorf("%d notes created, want 1", r.notes.creates)
	}
	if _, got := r.log(); !slices.Equal(got, []string{"111", "222", "111"}) {
		t.Errorf("configured %v; want prod configured again, and dev left until used", got)
	}

	// After another restart, calls that fail together configure the
	// provider once.
	r.restart()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := c.Read(t.Context(), "prod", "Note.test", note, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := c.Read(t.Context(), "dev", "Note.test", note, nil); err != nil {
		t.Fatal(err)
	}
	if _, got := r.log(); !slices.Equal(got, []string{"111", "222", "111", "111", "222"}) {
		t.Errorf("configured %v; want prod and dev configured once each after the second restart", got)
	}
}

func TestReconfiguresTheLastAcceptedConfiguration(t *testing.T) {
	r := newRestartable()
	c := conformance.ServeInProcess(t, r)
	configureAccount(t, c, "prod", "111")
	configureAccount(t, c, "prod", "333")
	r.set(func(r *restartable) { r.expired = true })
	if _, err := c.Configure(t.Context(), "prod", account("444")); err == nil {
		t.Fatal("Configure with expired credentials succeeded")
	}
	r.set(func(r *restartable) { r.expired = false })

	r.restart()
	createNote(t, c, r, "prod", false)
	if _, got := r.log(); !slices.Equal(got, []string{"111", "333", "333"}) {
		t.Errorf("configured %v; want 333, the last configuration the provider accepted, sent again", got)
	}
}

func TestDoesNotReconfigureWhatWasNeverConfigured(t *testing.T) {
	r := newRestartable()
	c := conformance.ServeInProcess(t, r)
	r.set(func(r *restartable) { r.expired = true })
	if _, err := c.Configure(t.Context(), "rejected", account("111")); err == nil {
		t.Fatal("Configure with expired credentials succeeded")
	}
	r.set(func(r *restartable) { r.expired = false })

	note := value.ObjectVal(map[string]value.Value{"id": value.StringVal("note-1"), "text": value.StringVal("hello")})
	for _, id := range []string{"never-configured", "rejected"} {
		_, err := c.Read(t.Context(), id, "Note.test", note, nil)
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("Read under %s: %v, want FAILED_PRECONDITION", id, err)
		}
	}
	if attempts, _ := r.log(); attempts != 1 {
		t.Errorf("Configure called %d times, want 1: only the rejected attempt", attempts)
	}
}

func TestReconfigureFailure(t *testing.T) {
	r := newRestartable()
	c := conformance.ServeInProcess(t, r)
	configureAccount(t, c, "prod", "111")
	note := createNote(t, c, r, "prod", false)

	// The credentials expire while the provider restarts.
	r.set(func(r *restartable) { r.expired = true })
	r.restart()
	_, err := c.Read(t.Context(), "prod", "Note.test", note, nil)
	if err == nil || !strings.Contains(err.Error(), `provider configuration "prod" was lost`) || !strings.Contains(err.Error(), "credentials expired") {
		t.Fatalf("Read after a failed re-configure: %v", err)
	}

	// Once they work again, the next call configures the provider and
	// succeeds.
	r.set(func(r *restartable) { r.expired = false })
	if _, err := c.Read(t.Context(), "prod", "Note.test", note, nil); err != nil {
		t.Fatal(err)
	}
}

func TestRetriesOnce(t *testing.T) {
	r := newRestartable()
	c := conformance.ServeInProcess(t, r)
	configureAccount(t, c, "prod", "111")
	note := createNote(t, c, r, "prod", false)

	r.set(func(r *restartable) { r.forgetful = true })
	before := r.reads.Load()
	_, err := c.Read(t.Context(), "prod", "Note.test", note, nil)
	if status.Code(err) != codes.FailedPrecondition {
		t.Errorf("Read from a provider that keeps restarting: %v, want FAILED_PRECONDITION", err)
	}
	if n := r.reads.Load() - before; n != 2 {
		t.Errorf("Read sent %d times, want 2: the call and one retry", n)
	}
}
