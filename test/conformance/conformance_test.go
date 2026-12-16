package conformance_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/fleetrd/fleetrd/internal/wire"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
	"github.com/fleetrd/fleetrd/test/conformance"
)

// The suite is tested on a small provider of boxes, first as written, then
// with one bug at a time that the suite must catch.

var boxSchema = &schema.Schema{
	Version: 1,
	Attributes: map[string]*schema.Attribute{
		"id":     {Type: value.String, Computed: true},
		"name":   {Type: value.String, Required: true, CreateOnly: true},
		"size":   {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
		"secret": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
		"token":  {Type: value.String, Computed: true, Sensitive: true},
	},
}

type boxes struct {
	bug string

	mu    sync.Mutex
	store map[string]value.Value
	next  int
}

func (b *boxes) get(id string) (value.Value, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.store[id]
	return v, ok
}

func (b *boxes) put(id string, v value.Value) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.store[id] = v
}

func (b *boxes) remove(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.store, id)
}

func (b *boxes) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.store)
}

func withSize(v value.Value, delta int64) value.Value {
	attrs := v.AttrsMap()
	n, _ := attrs["size"].AsInt64()
	attrs["size"] = value.NumberIntVal(n + delta)
	return value.ObjectVal(attrs)
}

// boxClient is what one provider configuration gets.
type boxClient struct{ readOnly bool }

func (b *boxes) Schema() *schema.Schema { return boxSchema }

func (b *boxes) Read(_ context.Context, _ boxClient, req providersdk.ReadRequest) (providersdk.ReadResponse, error) {
	v, ok := b.get(req.State.Attr("id").AsString())
	switch {
	case !ok:
		return providersdk.ReadResponse{State: value.NullVal(boxSchema.Type())}, nil
	case b.bug == "read-drifts":
		v = withSize(v, 1)
	}
	return providersdk.ReadResponse{State: v}, nil
}

func (b *boxes) Create(_ context.Context, c boxClient, req providersdk.CreateRequest) (providersdk.CreateResponse, error) {
	if c.readOnly {
		return providersdk.CreateResponse{}, errors.New("access denied")
	}
	b.mu.Lock()
	b.next++
	n := b.next
	b.mu.Unlock()
	attrs := req.Config.UnmarkDeep().AttrsMap()
	attrs["id"] = value.StringVal(fmt.Sprintf("box-%d", n))
	attrs["token"] = value.StringVal(fmt.Sprintf("token-%d", n))
	attrs["secret"] = value.NullVal(value.String)
	v := value.ObjectVal(attrs)
	b.put(attrs["id"].AsString(), v)
	return providersdk.CreateResponse{State: v}, nil
}

func (b *boxes) Update(_ context.Context, c boxClient, req providersdk.UpdateRequest) (providersdk.UpdateResponse, error) {
	if c.readOnly {
		return providersdk.UpdateResponse{}, errors.New("access denied")
	}
	if b.bug == "update-ignored" {
		return providersdk.UpdateResponse{State: req.Prior}, nil
	}
	attrs := req.Config.UnmarkDeep().AttrsMap()
	attrs["id"] = req.Prior.Attr("id")
	attrs["token"] = req.Prior.Attr("token").Unmark()
	attrs["secret"] = value.NullVal(value.String)
	v := value.ObjectVal(attrs)
	b.put(attrs["id"].AsString(), v)
	return providersdk.UpdateResponse{State: v}, nil
}

func (b *boxes) Delete(_ context.Context, c boxClient, req providersdk.DeleteRequest) error {
	if c.readOnly {
		return errors.New("access denied")
	}
	id := req.State.Attr("id").AsString()
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.store[id]
	switch {
	case b.bug == "delete-noop":
	case b.bug == "delete-gone-fails" && !ok:
		return fmt.Errorf("no box %s", id)
	default:
		delete(b.store, id)
	}
	return nil
}

func (b *boxes) Import(_ context.Context, _ boxClient, id string) (providersdk.ImportResponse, error) {
	v, ok := b.get(id)
	switch {
	case !ok:
		return providersdk.ImportResponse{State: value.NullVal(boxSchema.Type())}, nil
	case b.bug == "import-differs":
		v = withSize(v, 5)
	}
	return providersdk.ImportResponse{State: v}, nil
}

func (b *boxes) ModifyPlan(_ context.Context, c boxClient, req providersdk.ModifyPlanRequest, p *plan.ResourcePlan) error {
	switch b.bug {
	case "plan-needs-write":
		if c.readOnly {
			return errors.New("access denied")
		}
	case "plan-writes":
		// Starts making the change it was only asked to plan.
		if !req.Observed.IsNull() && p.Action != plan.ActionNoop {
			id := req.Observed.Attr("id").AsString()
			if v, ok := b.get(id); ok {
				b.put(id, withSize(v, 10))
			}
		}
	case "replace-in-place":
		if p.Action == plan.ActionReplace {
			p.Action, p.RequiresReplace = plan.ActionUpdate, nil
		}
	case "unknown-resolved":
		// Guesses a value the configuration doesn't know yet.
		if name := p.Planned.Attr("name"); !name.IsKnown() {
			attrs := p.Planned.AttrsMap()
			attrs["name"] = value.StringVal("guess")
			p.Planned = value.ObjectVal(attrs)
		}
	}
	return nil
}

// wireBugs are bugs the SDK prevents, so they're made by changing the
// provider's responses on the way out, as a provider not built on the SDK
// might send them.
type wireBugs struct {
	pb.ProviderServiceServer
	bug   string
	boxes *boxes
}

func (w wireBugs) Read(ctx context.Context, req *pb.ReadRequest) (*pb.ReadResponse, error) {
	resp, err := w.ProviderServiceServer.Read(ctx, req)
	if w.bug == "unknown-config-wrong-code" && status.Code(err) == codes.FailedPrecondition {
		return nil, status.Error(codes.InvalidArgument, "no such configuration")
	}
	return resp, err
}

func (w wireBugs) Apply(ctx context.Context, req *pb.ApplyRequest) (*pb.ApplyResponse, error) {
	resp, err := w.ProviderServiceServer.Apply(ctx, req)
	if w.bug == "unknown-config-acts" && status.Code(err) == codes.FailedPrecondition {
		// Starts deleting before checking the configuration.
		if prior, derr := wire.DecodeValue(req.GetPriorState(), boxSchema.Type()); derr == nil && !prior.IsNull() {
			w.boxes.remove(prior.Attr("id").AsString())
		}
		return resp, err
	}
	if err != nil || resp.GetNewState() == nil {
		return resp, err
	}
	ty := boxSchema.Type()
	state, err := wire.DecodeValue(resp.GetNewState(), ty)
	if err != nil || state.IsNull() {
		return resp, err
	}
	switch w.bug {
	case "write-only-stored":
		cfg, err := wire.DecodeValue(req.GetConfig(), ty)
		if err != nil {
			return nil, err
		}
		attrs := state.AttrsMap()
		attrs["secret"] = cfg.Attr("secret")
		state = value.ObjectVal(attrs)
	case "sensitive-unmarked":
		state = state.UnmarkDeep()
	}
	resp.NewState, err = wire.EncodeValue(state, ty)
	return resp, err
}

func boxSuite(t *testing.T, bug string) (conformance.Provider, *boxes) {
	b := &boxes{bug: bug, store: map[string]value.Value{}}
	p := &providersdk.Provider[boxClient]{
		ConfigSchema: &schema.Schema{Attributes: map[string]*schema.Attribute{
			"readOnly": {Type: value.Bool, Optional: true},
		}},
		Configure: func(_ context.Context, cfg value.Value) (boxClient, error) {
			ro := cfg.Attr("readOnly")
			return boxClient{readOnly: !ro.IsNull() && ro.AsBool()}, nil
		},
		Resources: map[string]providersdk.Resource[boxClient]{"Box.test": b},
	}
	srv, err := providersdk.NewServer(p)
	if err != nil {
		t.Fatal(err)
	}
	return conformance.Provider{
		Client:         conformance.ServeInProcess(t, wireBugs{srv, bug, b}),
		ReadOnlyConfig: map[string]any{"readOnly": true},
		Resources: []conformance.Resource{{
			Type:     "Box.test",
			Create:   map[string]any{"name": "a", "secret": "s3cret"},
			Update:   map[string]any{"name": "a", "size": 3, "secret": "s3cret"},
			Replace:  map[string]any{"name": "b", "size": 3, "secret": "other"},
			ImportID: func(state value.Value) string { return state.Attr("id").AsString() },
		}},
	}, b
}

func TestPassesACorrectProvider(t *testing.T) {
	p, b := boxSuite(t, "")
	conformance.Run(t, p)
	if n := b.len(); n != 0 {
		t.Errorf("the suite left %d boxes behind", n)
	}
}

// TestCatchesBugs runs the suite on each broken provider in a child
// process, since a run that catches the bug fails.
func TestCatchesBugs(t *testing.T) {
	for _, tc := range []struct{ bug, want string }{
		{"update-ignored", "size: planned 3, applied 1"},
		{"read-drifts", "planning again planned update, want no changes"},
		{"plan-writes", "planning changed the resource"},
		{"plan-needs-write", "Plan with read-only credentials: "},
		{"unknown-resolved", "name is unknown in the configuration but planned as"},
		{"replace-in-place", "planned update, want replace"},
		{"import-differs", "Import returned a different state than Read"},
		{"delete-noop", "the resource still exists after delete"},
		{"delete-gone-fails", "deleting a resource that's already gone must succeed"},
		{"write-only-stored", "write-only attribute secret was stored in state"},
		{"sensitive-unmarked", "sensitive attribute token came back without a sensitive mark"},
		{"unknown-config-wrong-code", "Read under a configuration the provider doesn't know returned"},
		{"unknown-config-acts", "a delete refused for an unknown configuration deleted the resource"},
	} {
		t.Run(tc.bug, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBuggyProvider$", "-test.v")
			cmd.Env = append(os.Environ(), "CONFORMANCE_BUG="+tc.bug)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("the suite passed a provider with the bug:\n%s", out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("the suite failed without reporting %q:\n%s", tc.want, out)
			}
			if strings.Contains(string(out), "left behind") {
				t.Errorf("the suite didn't clean up:\n%s", out)
			}
			if strings.Contains(string(out), "s3cret") {
				t.Errorf("the suite printed a sensitive value:\n%s", out)
			}
		})
	}
}

func TestBuggyProvider(t *testing.T) {
	bug := os.Getenv("CONFORMANCE_BUG")
	if bug == "" {
		t.Skip("TestCatchesBugs runs this")
	}
	p, b := boxSuite(t, bug)
	conformance.Run(t, p)
	if n := b.len(); n != 0 && bug != "delete-noop" {
		t.Errorf("the suite left %d boxes behind", n)
	}
}
