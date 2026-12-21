package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/fleetrd/fleetrd/internal/cli"
	"github.com/fleetrd/fleetrd/internal/golden"
	"github.com/fleetrd/fleetrd/pkg/diff"
	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/render"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

const (
	exampleAddr = "Thing.mock/example"
	childAddr   = "Thing.mock/child"
	configID    = "e2e"
)

// TestStackLifecycle takes the mock example through a Stack's life with the
// engine and the real mock provider plugin, as a user editing its manifests
// would: create, update, replace, replace creating first, delete, and
// forget. The child thing takes its parent tag from the example's ID, so
// every replacement of the example reaches it. After each apply, planning
// again must show no changes, twice over with the same hash.
func TestStackLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("builds binaries")
	}
	s := newStack(t, binaries(t))

	_, here, _, _ := runtime.Caller(0)
	dir := t.TempDir()
	for _, name := range []string{"thing.yaml", "child.yaml"} {
		b, err := os.ReadFile(filepath.Join(filepath.Dir(here), "..", "..", "examples", "mock", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Each step starts from where the last one left off, so stop at the
	// first that fails.
	step := func(name string, f func(t *testing.T)) {
		if !t.Failed() {
			t.Run(name, f)
		}
	}

	step("create", func(t *testing.T) {
		s.apply(t, dir, "create", map[string]string{exampleAddr: "create", childAddr: "create"})
		s.checkParent(t)
	})

	step("update", func(t *testing.T) {
		before := s.recorded(t, exampleAddr).Attr("id")
		edit(t, dir, "thing.yaml", "size: 3 ", "size: 4 ")
		s.apply(t, dir, "update", map[string]string{exampleAddr: "update", childAddr: "no-op"})
		example := s.recorded(t, exampleAddr)
		if got := example.Attr("size").NumberString(); got != "4" {
			t.Errorf("size %s, want 4", got)
		}
		if !example.Attr("id").Equal(before) {
			t.Errorf("an update changed the ID from %v to %v", before, example.Attr("id"))
		}
	})

	step("replace", func(t *testing.T) {
		before := s.recorded(t, exampleAddr)
		edit(t, dir, "thing.yaml", "name: example-thing ", "name: example-thing-2 ")
		// The child's parent tag is known only once the new thing exists.
		s.apply(t, dir, "replace", map[string]string{exampleAddr: "replace", childAddr: "update"})
		s.checkParent(t)
		if s.exists(t, exampleAddr, before) {
			t.Error("the replaced thing still exists")
		}
	})

	step("replace creating first", func(t *testing.T) {
		before := s.recorded(t, exampleAddr)
		edit(t, dir, "thing.yaml", "  name: example\n",
			"  name: example\n  annotations:\n    "+render.ReplacementPolicyAnnotation+": CreateBeforeDelete\n")
		edit(t, dir, "thing.yaml", "name: example-thing-2 ", "name: example-thing-3 ")
		s.apply(t, dir, "replace-create-first", map[string]string{exampleAddr: "replace (create first)", childAddr: "update"})
		s.checkParent(t)
		if s.exists(t, exampleAddr, before) {
			t.Error("the replaced thing still exists")
		}
	})

	step("delete", func(t *testing.T) {
		before := s.recorded(t, childAddr)
		if err := os.Remove(filepath.Join(dir, "child.yaml")); err != nil {
			t.Fatal(err)
		}
		s.apply(t, dir, "delete", map[string]string{exampleAddr: "no-op", childAddr: "delete"})
		if s.exists(t, childAddr, before) {
			t.Error("the deleted thing still exists")
		}
	})

	step("forget", func(t *testing.T) {
		edit(t, dir, "thing.yaml", "  annotations:\n",
			"  annotations:\n    "+render.DeletionPolicyAnnotation+": Retain\n")
		s.apply(t, dir, "retain", map[string]string{exampleAddr: "no-op"})
		before := s.recorded(t, exampleAddr)
		if err := os.Remove(filepath.Join(dir, "thing.yaml")); err != nil {
			t.Fatal(err)
		}
		s.apply(t, dir, "forget", map[string]string{exampleAddr: "forget"})
		if !s.exists(t, exampleAddr, before) {
			t.Error("the retained thing was deleted")
		}
	})
}

// stack is a Stack whose resources the engine plans and applies through a
// mock provider plugin, with its state kept in memory.
type stack struct {
	client *providerhost.Client
	schema *schema.Schema
	store  *engine.MemoryStore
	opts   engine.Options
}

func newStack(t *testing.T, bin string) *stack {
	t.Helper()
	ctx := t.Context()
	var stderr syncBuffer
	client, err := providerhost.Start(ctx, filepath.Join(bin, "fleetrd-provider-mock"), providerhost.StartOptions{Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		if t.Failed() && stderr.Len() > 0 {
			t.Logf("provider output:\n%s", stderr.String())
		}
	})
	schemas, err := client.Schemas(ctx)
	if err != nil {
		t.Fatal(err)
	}
	config := value.NullVal(value.Object(nil))
	if schemas.Config != nil {
		config = value.NullVal(schemas.Config.Type())
	}
	if _, err := client.Configure(ctx, configID, config); err != nil {
		t.Fatal(err)
	}
	p := &engine.Provider{Name: "mock", Client: client, ConfigID: configID}
	return &stack{
		client: client,
		schema: schemas.Resources["Thing.mock"],
		store:  engine.NewMemoryStore(nil),
		opts:   engine.Options{Provider: func(string) (*engine.Provider, error) { return p, nil }},
	}
}

// plan plans the manifests in dir against the recorded state. A directory
// with no manifests is a revision with no resources.
func (s *stack) plan(t *testing.T, dir string) *engine.Plan {
	t.Helper()
	var manifests []render.Manifest
	if files, _ := filepath.Glob(filepath.Join(dir, "*.yaml")); len(files) > 0 {
		var err error
		if manifests, err = render.Load(dir); err != nil {
			t.Fatal(err)
		}
	}
	rev, err := engine.NewRevision(manifests, func(string) (*schema.Schema, error) { return s.schema, nil })
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pl, err := rev.Plan(t.Context(), st, s.opts)
	if err != nil {
		t.Fatal(err)
	}
	return pl
}

// apply plans dir, checks the plan against want, a summary of each change
// by address, and its rendered diff against the golden file
// stack-<name>.golden. Then it applies the plan, and checks that planning
// again shows no changes, and that doing so twice gives the same plan hash.
func (s *stack) apply(t *testing.T, dir, name string, want map[string]string) {
	t.Helper()
	pl := s.plan(t, dir)
	if d := cmp.Diff(want, summary(pl)); d != "" {
		t.Fatalf("plan (-want +got):\n%s", d)
	}
	var out strings.Builder
	if err := diff.Render(&out, cli.DiffChanges(pl), diff.Options{}); err != nil {
		t.Fatal(err)
	}
	golden.Check(t, "stack-"+name, out.String())

	results, err := pl.Apply(t.Context(), s.store, s.opts)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, r := range results {
		if r.Err != nil || len(r.Warnings) > 0 {
			t.Errorf("%s: %v, warnings %v", r.Address, r.Err, r.Warnings)
		}
	}

	again := s.plan(t, dir)
	for _, c := range again.Changes {
		if c.Action != plan.ActionNoop || c.Forget || c.Drift {
			t.Errorf("planning again after apply: %s: %s", c.Address, describe(c))
		}
	}
	if st, _ := s.store.Load(t.Context()); len(again.Changes) != len(st.Resources) {
		t.Errorf("planning again covers %d resources; %d are recorded", len(again.Changes), len(st.Resources))
	}
	if h1, h2 := hash(t, again), hash(t, s.plan(t, dir)); h1 != h2 {
		t.Errorf("planning the same revision against the same state gave hashes %s and %s", h1, h2)
	}
}

// summary describes each change of a plan by address.
func summary(pl *engine.Plan) map[string]string {
	out := map[string]string{}
	for _, c := range pl.Changes {
		out[c.Address] = describe(c)
	}
	return out
}

func describe(c *engine.Change) string {
	switch {
	case c.Forget:
		return "forget"
	case c.CreateBeforeDelete:
		return c.Action.String() + " (create first)"
	case c.Drift:
		return c.Action.String() + " (drift)"
	}
	return c.Action.String()
}

func hash(t *testing.T, pl *engine.Plan) string {
	t.Helper()
	doc, err := pl.Document(bytes.Repeat([]byte{7}, plan.MinKeySize))
	if err != nil {
		t.Fatal(err)
	}
	h, err := doc.Hash()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// recorded returns the recorded state of the resource at addr.
func (s *stack) recorded(t *testing.T, addr string) value.Value {
	t.Helper()
	st, err := s.store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rs, ok := st.Resources[addr]
	if !ok {
		t.Fatalf("%s isn't recorded", addr)
	}
	v, err := value.Unmarshal(rs.Raw, s.schema.Type())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// exists reports whether the object whose state was once state still
// exists in the mock cloud.
func (s *stack) exists(t *testing.T, addr string, state value.Value) bool {
	t.Helper()
	typeName, _, _ := strings.Cut(addr, "/")
	res, err := s.client.Read(t.Context(), configID, typeName, state, nil)
	if err != nil {
		t.Fatal(err)
	}
	return !res.State.IsNull()
}

// checkParent checks that the child's parent tag holds the example's ID,
// and that nothing else is recorded under a deposed address.
func (s *stack) checkParent(t *testing.T) {
	t.Helper()
	id := s.recorded(t, exampleAddr).Attr("id")
	parent, ok := s.recorded(t, childAddr).Attr("tags").MapIndex("parent")
	if !ok || !parent.Equal(id) {
		t.Errorf("child's parent tag is %v, want the example's ID %v", parent, id)
	}
	st, _ := s.store.Load(t.Context())
	for addr := range st.Resources {
		if strings.HasSuffix(addr, engine.DeposedSuffix) {
			t.Errorf("%s is still recorded", addr)
		}
	}
}

// edit replaces old, which must appear exactly once, with new in the file
// name in dir.
func edit(t *testing.T, dir, name, old, new string) {
	t.Helper()
	path := filepath.Join(dir, name)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), old); n != 1 {
		t.Fatalf("%s has %q %d times, want once", name, old, n)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use, for a
// provider's log output.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Len()
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
