// Package graph orders work by what depends on what. Nodes are named by
// strings, such as resource addresses, and an edge says that one node
// depends on another.
//
// Everything the package returns comes in a fixed order, so the same graph
// always plans and applies the same way: among nodes free to go in any
// order, the one whose name sorts first goes first.
package graph

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Graph is a set of nodes and the dependencies between them. It is not safe
// to change a Graph while another goroutine uses it.
type Graph struct {
	deps       map[string]map[string]bool // node → the nodes it depends on
	dependents map[string]map[string]bool // node → the nodes that depend on it
}

// New returns an empty graph.
func New() *Graph {
	return &Graph{deps: map[string]map[string]bool{}, dependents: map[string]map[string]bool{}}
}

// Add adds a node. Adding a node that is already there does nothing.
func (g *Graph) Add(node string) {
	if g.deps[node] == nil {
		g.deps[node] = map[string]bool{}
		g.dependents[node] = map[string]bool{}
	}
}

// Depend records that node depends on dep, adding either node if it is
// missing. A node that depends on itself is a cycle, which Order reports.
func (g *Graph) Depend(node, dep string) {
	g.Add(node)
	g.Add(dep)
	g.deps[node][dep] = true
	g.dependents[dep][node] = true
}

// Has reports whether node is in the graph.
func (g *Graph) Has(node string) bool { return g.deps[node] != nil }

// Len returns the number of nodes.
func (g *Graph) Len() int { return len(g.deps) }

// Nodes returns every node, sorted.
func (g *Graph) Nodes() []string { return slices.Sorted(maps.Keys(g.deps)) }

// DependsOn returns the nodes that node depends on directly, sorted.
func (g *Graph) DependsOn(node string) []string { return slices.Sorted(maps.Keys(g.deps[node])) }

// Dependents returns the nodes that depend on node directly, sorted.
func (g *Graph) Dependents(node string) []string {
	return slices.Sorted(maps.Keys(g.dependents[node]))
}

// Order returns every node after the nodes it depends on. If the graph has
// a cycle, Order returns a *CycleError naming one.
func (g *Graph) Order() ([]string, error) {
	pending := make(map[string]int, len(g.deps))
	var ready []string
	for n, deps := range g.deps {
		pending[n] = len(deps)
		if len(deps) == 0 {
			ready = append(ready, n)
		}
	}
	slices.Sort(ready)
	order := make([]string, 0, len(g.deps))
	for len(ready) > 0 {
		n := ready[0]
		ready = ready[1:]
		order = append(order, n)
		for _, d := range g.Dependents(n) {
			if pending[d]--; pending[d] == 0 {
				ready = insertSorted(ready, d)
			}
		}
	}
	if len(order) < len(g.deps) {
		return nil, g.cycle(pending)
	}
	return order, nil
}

func insertSorted(s []string, x string) []string {
	i, _ := slices.BinarySearch(s, x)
	return slices.Insert(s, i, x)
}

// cycle finds a cycle among the nodes Order couldn't place. Each of them
// still waits for another of them, so following those waits from any one
// must come back around.
func (g *Graph) cycle(pending map[string]int) *CycleError {
	stuck := func(n string) bool { return pending[n] > 0 }
	var start string
	for _, n := range g.Nodes() {
		if stuck(n) {
			start = n
			break
		}
	}
	var path []string
	seen := map[string]int{}
	for n := start; ; {
		if i, ok := seen[n]; ok {
			return newCycleError(path[i:])
		}
		seen[n] = len(path)
		path = append(path, n)
		for _, d := range g.DependsOn(n) {
			if stuck(d) {
				n = d
				break
			}
		}
	}
}

// CycleError reports nodes that depend on each other in a circle, so none
// of them can go first.
type CycleError struct {
	// Cycle lists the nodes in order, each depending on the next and the
	// last on the first. It starts at the node whose name sorts first.
	Cycle []string
}

func newCycleError(cycle []string) *CycleError {
	first := slices.Index(cycle, slices.Min(cycle))
	return &CycleError{Cycle: append(slices.Clone(cycle[first:]), cycle[:first]...)}
}

func (e *CycleError) Error() string {
	if len(e.Cycle) == 1 {
		return fmt.Sprintf("dependency cycle: %s depends on itself", e.Cycle[0])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "dependency cycle: %s depends on %s", e.Cycle[0], e.Cycle[1])
	for _, n := range e.Cycle[2:] {
		fmt.Fprintf(&b, ", which depends on %s", n)
	}
	fmt.Fprintf(&b, ", which depends on %s", e.Cycle[0])
	return b.String()
}
