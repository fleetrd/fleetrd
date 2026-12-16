package graph_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fleetrd/fleetrd/pkg/graph"
)

// build makes a graph from node → dependencies, adding edges in a shuffled
// order so tests show the result doesn't depend on it.
func build(t *testing.T, deps map[string][]string, seed uint64) *graph.Graph {
	t.Helper()
	type edge struct{ from, to string }
	var nodes []string
	var edges []edge
	for n, ds := range deps {
		nodes = append(nodes, n)
		for _, d := range ds {
			edges = append(edges, edge{n, d})
		}
	}
	r := rand.New(rand.NewPCG(seed, seed))
	r.Shuffle(len(nodes), func(i, j int) { nodes[i], nodes[j] = nodes[j], nodes[i] })
	r.Shuffle(len(edges), func(i, j int) { edges[i], edges[j] = edges[j], edges[i] })
	g := graph.New()
	for _, n := range nodes {
		g.Add(n)
	}
	for _, e := range edges {
		g.Depend(e.from, e.to)
	}
	return g
}

// diamond: app depends on db and cache, which both depend on net. logs
// stands alone.
var diamond = map[string][]string{
	"app": {"db", "cache"}, "db": {"net"}, "cache": {"net"}, "net": nil, "logs": nil,
}

func TestOrder(t *testing.T) {
	want := []string{"logs", "net", "cache", "db", "app"}
	for seed := range uint64(20) {
		got, err := build(t, diamond, seed).Order()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d: Order = %v, want %v", seed, got, want)
		}
	}
	g := build(t, diamond, 0)
	if got := g.DependsOn("app"); !slices.Equal(got, []string{"cache", "db"}) {
		t.Errorf("DependsOn(app) = %v", got)
	}
	if got := g.Dependents("net"); !slices.Equal(got, []string{"cache", "db"}) {
		t.Errorf("Dependents(net) = %v", got)
	}
	if g.Len() != 5 || !g.Has("logs") || g.Has("nope") {
		t.Errorf("Len = %d, Has(logs) = %v, Has(nope) = %v", g.Len(), g.Has("logs"), g.Has("nope"))
	}
}

func TestCycles(t *testing.T) {
	for _, tc := range []struct {
		deps map[string][]string
		want string
	}{
		{map[string][]string{"a": {"a"}}, "dependency cycle: a depends on itself"},
		{map[string][]string{"a": {"b"}, "b": {"a"}}, "dependency cycle: a depends on b, which depends on a"},
		// The cycle is named from its first node, whatever leads into it.
		{map[string][]string{"x": {"c"}, "c": {"d"}, "d": {"b"}, "b": {"c"}, "ok": nil},
			"dependency cycle: b depends on c, which depends on d, which depends on b"},
		{map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"a"}, "z": {"a"}},
			"dependency cycle: a depends on b, which depends on c, which depends on a"},
	} {
		for seed := range uint64(10) {
			_, err := build(t, tc.deps, seed).Order()
			var ce *graph.CycleError
			if !errors.As(err, &ce) || err.Error() != tc.want {
				t.Fatalf("Order of %v: %v, want %q", tc.deps, err, tc.want)
			}
		}
		// A walk refuses to start.
		visited := false
		_, err := build(t, tc.deps, 0).Walk(t.Context(), graph.WalkOptions{}, func(context.Context, string) error {
			visited = true
			return nil
		})
		if err == nil || visited {
			t.Errorf("Walk of a cycle: %v, visited %v", err, visited)
		}
	}
}

// recorder is a visit function that checks, as each node starts, that
// every node it waits for has finished.
type recorder struct {
	g       *graph.Graph
	reverse bool
	fail    map[string]bool

	mu       sync.Mutex
	order    []string
	finished map[string]bool
	errs     []error
}

func (r *recorder) visit(_ context.Context, n string) error {
	waits := r.g.DependsOn(n)
	if r.reverse {
		waits = r.g.Dependents(n)
	}
	r.mu.Lock()
	r.order = append(r.order, n)
	for _, w := range waits {
		if !r.finished[w] {
			r.errs = append(r.errs, fmt.Errorf("%s started before %s finished", n, w))
		}
	}
	r.mu.Unlock()
	time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished[n] = true
	if r.fail[n] {
		return fmt.Errorf("%s broke", n)
	}
	return nil
}

func walk(t *testing.T, g *graph.Graph, opts graph.WalkOptions, fail ...string) (map[string]error, *recorder) {
	t.Helper()
	r := &recorder{g: g, reverse: opts.Reverse, finished: map[string]bool{}, fail: map[string]bool{}}
	for _, f := range fail {
		r.fail[f] = true
	}
	out, err := g.Walk(t.Context(), opts, r.visit)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range r.errs {
		t.Error(e)
	}
	return out, r
}

func TestWalkOrder(t *testing.T) {
	g := build(t, diamond, 0)
	// One at a time, a walk visits in Order's order.
	_, r := walk(t, g, graph.WalkOptions{})
	if want, _ := g.Order(); !slices.Equal(r.order, want) {
		t.Errorf("visited %v, want %v", r.order, want)
	}
	_, r = walk(t, g, graph.WalkOptions{Reverse: true})
	if want := []string{"app", "cache", "db", "logs", "net"}; !slices.Equal(r.order, want) {
		t.Errorf("reverse visited %v, want %v", r.order, want)
	}
	// In parallel, nothing starts before what it waits for; the recorder
	// checks that.
	for range 20 {
		walk(t, g, graph.WalkOptions{Parallelism: 4})
		walk(t, g, graph.WalkOptions{Parallelism: 4, Reverse: true})
	}
}

func TestWalkParallelism(t *testing.T) {
	g := graph.New()
	for i := range 10 {
		g.Add(fmt.Sprintf("n%d", i))
	}
	var running, most atomic.Int32
	gate := make(chan struct{})
	var once sync.Once
	out, err := g.Walk(t.Context(), graph.WalkOptions{Parallelism: 3}, func(ctx context.Context, n string) error {
		now := running.Add(1)
		defer running.Add(-1)
		for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
		}
		if now == 3 {
			once.Do(func() { close(gate) })
		}
		select {
		case <-gate:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("three visits never ran at once")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	for n, err := range out {
		if err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	if m := most.Load(); m != 3 {
		t.Errorf("at most %d visits ran at once, want 3", m)
	}
}

func TestWalkSkipsWhatDependsOnAFailure(t *testing.T) {
	g := build(t, diamond, 0)
	out, r := walk(t, g, graph.WalkOptions{Parallelism: 2}, "db")
	want := map[string]string{
		"net":   "",
		"logs":  "",
		"cache": "",
		"db":    "db broke",
		"app":   "skipped because db failed",
	}
	for n, w := range want {
		if got := errString(out[n]); got != w {
			t.Errorf("%s: %q, want %q", n, got, w)
		}
	}
	if slices.Contains(r.order, "app") {
		t.Error("app was visited after db failed")
	}

	// Skips reach through other skipped nodes, and name every failure.
	out, _ = walk(t, g, graph.WalkOptions{}, "net")
	for _, n := range []string{"db", "cache", "app"} {
		var se *graph.SkippedError
		if !errors.As(out[n], &se) || !slices.Equal(se.Failed, []string{"net"}) {
			t.Errorf("%s: %v, want skipped because net failed", n, out[n])
		}
	}
	two := build(t, map[string][]string{"a": {"b", "c"}, "b": nil, "c": nil}, 0)
	out, _ = walk(t, two, graph.WalkOptions{Parallelism: 2}, "b", "c")
	if got := errString(out["a"]); got != "skipped because b and c failed" {
		t.Errorf("a: %q", got)
	}

	// In reverse, a failure skips what the failed node depends on.
	out, _ = walk(t, g, graph.WalkOptions{Reverse: true}, "app")
	for _, n := range []string{"db", "cache", "net"} {
		if got := errString(out[n]); got != "skipped because app failed" {
			t.Errorf("reverse, %s: %q", n, got)
		}
	}
	if out["logs"] != nil {
		t.Errorf("reverse, logs: %v", out["logs"])
	}
}

func TestWalkStopsWhenCanceled(t *testing.T) {
	g := build(t, diamond, 0)
	ctx, cancel := context.WithCancel(t.Context())
	var visited []string
	out, err := g.Walk(ctx, graph.WalkOptions{}, func(_ context.Context, n string) error {
		visited = append(visited, n)
		if n == "net" {
			cancel()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(visited, []string{"logs", "net"}) {
		t.Errorf("visited %v after cancel", visited)
	}
	for _, n := range []string{"db", "cache", "app"} {
		if !errors.Is(out[n], context.Canceled) {
			t.Errorf("%s: %v, want context.Canceled", n, out[n])
		}
	}
	if out["logs"] != nil || out["net"] != nil {
		t.Errorf("visited nodes: logs %v, net %v", out["logs"], out["net"])
	}
}

func TestWalkEmpty(t *testing.T) {
	out, err := graph.New().Walk(t.Context(), graph.WalkOptions{}, func(context.Context, string) error {
		t.Error("visited a node of an empty graph")
		return nil
	})
	if err != nil || len(out) != 0 {
		t.Errorf("Walk = %v, %v", out, err)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
