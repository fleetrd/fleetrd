package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/render"
)

// A plan is carried out as steps, each a node of a graph that orders them.
type stepKind uint8

const (
	// stepPut creates or updates a resource of the revision, or, when
	// nothing changes, only records it.
	stepPut stepKind = iota + 1

	// stepDelete deletes an object: a resource removed from the revision,
	// or the old object of a replacement.
	stepDelete

	// stepForget drops a record without a provider call.
	stepForget
)

type step struct {
	kind stepKind
	c    *Change
}

// oldObject names the step that deletes the old object of a replacement.
const oldObject = " (old object)"

// steps returns the steps that carry out p, by name, and the graph of the
// order they run in. A step waits for:
//
//   - creating or updating each resource it takes values from;
//   - for a replacement, deleting its old object first, or with
//     CreateBeforeDelete, deleting the old object waits for the new one;
//   - for a delete, deleting each object that took values from the one
//     deleted;
//   - for deleting the old object of a create-before-delete replacement,
//     updating each resource that took values from it, so they have moved
//     to the new object;
//   - for a create-before-delete replacement, dealing with the deposed
//     record an earlier run left, so there is room to record another.
//
// Every cycle these rules can make involves a create-before-delete
// replacement that depends on a resource replaced the other way. steps
// reports it that way.
func (p *Plan) steps() (map[string]step, *graph.Graph, error) {
	steps := map[string]step{}
	g := graph.New()
	add := func(name string, kind stepKind, c *Change) {
		steps[name] = step{kind, c}
		g.Add(name)
	}
	deleteStep := map[string]string{} // address → the step deleting its object
	for _, c := range p.Changes {
		switch {
		case c.Forget:
			add(c.Address, stepForget, c)
		case c.Action == plan.ActionDelete:
			add(c.Address, stepDelete, c)
			deleteStep[c.Address] = c.Address
		case c.Action == plan.ActionReplace:
			add(c.Address, stepPut, c)
			add(c.Address+oldObject, stepDelete, c)
			deleteStep[c.Address] = c.Address + oldObject
			if c.CreateBeforeDelete {
				g.Depend(c.Address+oldObject, c.Address)
			} else {
				g.Depend(c.Address, c.Address+oldObject)
			}
		default:
			add(c.Address, stepPut, c)
		}
	}
	isPut := func(addr string) bool { return steps[addr].kind == stepPut }

	for _, c := range p.Changes {
		if isPut(c.Address) {
			for _, d := range c.DependsOn {
				g.Depend(c.Address, d)
			}
		}
		if c.record == nil {
			continue
		}
		del, deleted := deleteStep[c.Address]
		for _, d := range c.record.DependsOn {
			if dd, ok := deleteStep[d]; ok && deleted {
				g.Depend(dd, del)
			}
			if dc := p.Change(d); isPut(c.Address) && dc != nil && dc.Action == plan.ActionReplace && dc.CreateBeforeDelete {
				g.Depend(d+oldObject, c.Address)
			}
		}
		if c.Action == plan.ActionReplace && c.CreateBeforeDelete && g.Has(c.Address+DeposedSuffix) {
			g.Depend(c.Address, c.Address+DeposedSuffix)
		}
	}

	if _, err := g.Order(); err != nil {
		var cycle *graph.CycleError
		if !errors.As(err, &cycle) {
			return nil, nil, err
		}
		return nil, nil, p.unorderable(steps, cycle)
	}
	return steps, g, nil
}

// unorderable explains a cycle among the steps.
func (p *Plan) unorderable(steps map[string]step, cycle *graph.CycleError) error {
	var createFirst, deleteFirst []string
	for _, name := range cycle.Cycle {
		st := steps[name]
		if st.kind != stepPut || st.c.Action != plan.ActionReplace {
			continue
		}
		if st.c.CreateBeforeDelete {
			createFirst = append(createFirst, name)
		} else {
			deleteFirst = append(deleteFirst, name)
		}
	}
	slices.Sort(createFirst)
	slices.Sort(deleteFirst)
	if len(createFirst) == 0 || len(deleteFirst) == 0 {
		return fmt.Errorf("the changes can't be put in order: %w", cycle)
	}
	return fmt.Errorf("the replacements can't be put in order: the create-before-delete replacement of %s depends on the delete-before-create replacement of %s; set %s: %s on %s as well",
		strings.Join(createFirst, " and "), strings.Join(deleteFirst, " and "),
		render.ReplacementPolicyAnnotation, render.ReplacementPolicyCreateBeforeDelete, strings.Join(deleteFirst, " and "))
}
