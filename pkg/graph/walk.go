package graph

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// WalkOptions configures Walk.
type WalkOptions struct {
	// Parallelism is the most nodes visited at once. Less than 1 means 1.
	Parallelism int

	// Reverse visits a node only after every node that depends on it, as
	// deletes need: a resource goes before the ones it depends on.
	Reverse bool
}

// SkippedError is the outcome of a node that Walk didn't visit because a
// node it waits for failed.
type SkippedError struct {
	// Failed lists the failed nodes it waits for, directly or through
	// other skipped nodes, sorted.
	Failed []string
}

func (e *SkippedError) Error() string {
	switch len(e.Failed) {
	case 0:
		return "skipped because something it depends on failed"
	case 1:
		return fmt.Sprintf("skipped because %s failed", e.Failed[0])
	default:
		return fmt.Sprintf("skipped because %s and %s failed",
			strings.Join(e.Failed[:len(e.Failed)-1], ", "), e.Failed[len(e.Failed)-1])
	}
}

// Walk calls visit for every node, each once the nodes it waits for have
// all been visited without error. A node waits for the nodes it depends
// on, or with opts.Reverse for the nodes that depend on it. Nodes that are
// ready together start in name order, at most opts.Parallelism at a time.
//
// When a visit fails, every node waiting for that node, directly or not,
// is skipped. When ctx ends, nodes not yet started aren't visited.
//
// Walk returns every node's outcome: nil, the error its visit returned, a
// *SkippedError, or ctx's error if it never started. It returns an error
// of its own, and visits nothing, only if the graph has a cycle.
func (g *Graph) Walk(ctx context.Context, opts WalkOptions, visit func(ctx context.Context, node string) error) (map[string]error, error) {
	if _, err := g.Order(); err != nil {
		return nil, err
	}
	waitsFor, unblocks := g.deps, g.dependents
	if opts.Reverse {
		waitsFor, unblocks = g.dependents, g.deps
	}

	outcomes := make(map[string]error, len(g.deps))
	visited := make(map[string]bool, len(g.deps))
	skipped := map[string]bool{}
	var skip func(string)
	skip = func(n string) {
		if _, done := outcomes[n]; done {
			return
		}
		outcomes[n], skipped[n] = &SkippedError{}, true // Failed is filled in at the end
		for f := range unblocks[n] {
			skip(f)
		}
	}

	pending := make(map[string]int, len(g.deps))
	var ready []string
	for n, w := range waitsFor {
		pending[n] = len(w)
		if len(w) == 0 {
			ready = append(ready, n)
		}
	}
	slices.Sort(ready)

	type result struct {
		node string
		err  error
	}
	finished := make(chan result)
	running := 0
	for {
		for running < max(opts.Parallelism, 1) && len(ready) > 0 && ctx.Err() == nil {
			n := ready[0]
			ready = ready[1:]
			running++
			go func() { finished <- result{n, visit(ctx, n)} }()
		}
		if running == 0 {
			break
		}
		r := <-finished
		running--
		outcomes[r.node], visited[r.node] = r.err, true
		for f := range unblocks[r.node] {
			if r.err != nil {
				skip(f)
				continue
			}
			if pending[f]--; pending[f] == 0 {
				if _, done := outcomes[f]; !done {
					ready = insertSorted(ready, f)
				}
			}
		}
	}

	for n := range g.deps {
		if _, done := outcomes[n]; !done {
			if ctx.Err() == nil {
				panic("graph: walk ended with nodes neither visited nor skipped")
			}
			outcomes[n] = ctx.Err()
		}
	}
	for n := range skipped {
		outcomes[n] = &SkippedError{Failed: failedUpstream(n, waitsFor, outcomes, visited, skipped)}
	}
	return outcomes, nil
}

// failedUpstream lists the visited nodes whose visit failed that n waits
// for, directly or through any number of skipped nodes.
func failedUpstream(n string, waitsFor map[string]map[string]bool, outcomes map[string]error, visited, skipped map[string]bool) []string {
	var failed []string
	seen := map[string]bool{n: true}
	queue := []string{n}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for w := range waitsFor[cur] {
			if seen[w] {
				continue
			}
			seen[w] = true
			switch {
			case visited[w] && outcomes[w] != nil:
				failed = append(failed, w)
			case skipped[w]:
				queue = append(queue, w)
			}
		}
	}
	slices.Sort(failed)
	return failed
}
