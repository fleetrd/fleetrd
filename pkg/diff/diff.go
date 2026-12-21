// Package diff renders plans for people to review. It is the part of
// fleetrd people look at most, so its output is pinned by golden files and
// changes to it deserve a design review.
//
// This is the first pass: one resource per block, unchanged attributes
// hidden, nested maps and objects diffed key by key, and lists and sets
// diffed by element. Changes made outside fleetrd come first, in a section
// of their own, so a reviewer sees what drifted before what fleetrd will do
// about it.
package diff

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Change is one resource's plan.
type Change struct {
	// Address names the resource, such as Thing.mock/example.
	Address string

	Action plan.Action

	// Before is the live state, null for a create. After is the planned
	// state, null for a delete.
	Before, After value.Value

	RequiresReplace  []value.Path
	WriteOnlyChanged []string

	// CreateBeforeDelete means a replacement creates the new object before
	// it deletes the old one.
	CreateBeforeDelete bool

	// Forget means fleetrd stops managing the resource without deleting
	// it: its manifest was removed and either its deletion policy is
	// Retain, or Before is null because it was already deleted outside
	// fleetrd. Its Action is noop.
	Forget bool

	// Drift reports that the live resource no longer matches Recorded, the
	// state fleetrd recorded when it last applied it: it was changed or
	// deleted outside fleetrd. DriftFields names the attributes that
	// changed; none means it was deleted.
	Drift       bool
	DriftFields []string
	Recorded    value.Value
}

// Options controls rendering.
type Options struct {
	// Color adds ANSI colors for terminals.
	Color bool
}

// Render writes changes for review, followed by a summary. Resources that
// drifted come first, then what fleetrd will do. Resources with nothing to
// do are left out.
func Render(w io.Writer, changes []Change, opts Options) error {
	r := &renderer{color: opts.Color}
	var b strings.Builder
	counts := map[plan.Action]int{}
	forgotten := 0
	var drifted, shown []Change
	for _, c := range changes {
		if c.Drift {
			drifted = append(drifted, c)
		}
		switch {
		case c.Forget:
			forgotten++
			shown = append(shown, c)
		case c.Action != plan.ActionNoop:
			counts[c.Action]++
			shown = append(shown, c)
		}
	}
	if len(drifted) > 0 {
		b.WriteString("Changed outside fleetrd since it was last applied:\n")
		for _, c := range drifted {
			b.WriteString("\n")
			r.drift(&b, c)
		}
		b.WriteString("\n")
	}
	if len(shown) == 0 {
		b.WriteString("No changes: live infrastructure matches the configuration.\n")
		if len(drifted) > 0 {
			b.WriteString("Applying this plan records the changes made outside fleetrd.\n")
		}
		_, err := io.WriteString(w, b.String())
		return err
	}
	b.WriteString("fleetrd will make these changes:\n")
	for _, c := range shown {
		b.WriteString("\n")
		r.resource(&b, c)
	}
	fmt.Fprintf(&b, "\nPlan: %d to create, %d to update, %d to replace, %d to delete",
		counts[plan.ActionCreate], counts[plan.ActionUpdate], counts[plan.ActionReplace], counts[plan.ActionDelete])
	if forgotten > 0 {
		fmt.Fprintf(&b, ", %d to forget", forgotten)
	}
	b.WriteString(".\n")
	_, err := io.WriteString(w, b.String())
	return err
}

type renderer struct {
	color   bool
	replace []value.Path
}

var headers = map[plan.Action]struct{ sym, phrase string }{
	plan.ActionCreate:  {"+", "will be created"},
	plan.ActionUpdate:  {"~", "will be updated in place"},
	plan.ActionReplace: {"-/+", "will be replaced"},
	plan.ActionDelete:  {"-", "will be deleted"},
}

func (r *renderer) resource(b *strings.Builder, c Change) {
	h, ok := headers[c.Action]
	switch {
	case c.Forget:
		h.sym, h.phrase = ".", "will be forgotten but not deleted, as its deletion policy is Retain"
		if c.Before.IsNull() {
			h.phrase = "will be forgotten, as it was deleted outside fleetrd"
		}
	case c.Action == plan.ActionReplace && c.CreateBeforeDelete:
		h.sym, h.phrase = "+/-", "will be replaced, creating the new object first"
	case !ok:
		h.sym, h.phrase = "?", "has action "+c.Action.String()
	}
	r.header(b, h.sym, c.Address, h.phrase)
	if c.Forget {
		return
	}
	r.replace = c.RequiresReplace

	var items []item
	switch c.Action {
	case plan.ActionCreate:
		items = r.created(c.After, c.WriteOnlyChanged)
	case plan.ActionDelete:
		items = r.deleted(c.Before)
	default:
		items = r.changed(c.Before, c.After, c.WriteOnlyChanged)
	}
	r.body(b, items)
}

// drift writes how a resource changed outside fleetrd: from its record to
// how it is now.
func (r *renderer) drift(b *strings.Builder, c Change) {
	if c.Before.IsNull() {
		r.header(b, "-", c.Address, "was deleted")
		return
	}
	r.header(b, "~", c.Address, "was changed")
	if !c.Recorded.IsValid() || c.Recorded.IsNull() || !c.Before.IsKnown() {
		return
	}
	r.replace = nil
	var items []item
	for _, name := range c.DriftFields {
		if _, ok := c.Before.Type().AttrType(name); !ok {
			continue
		}
		if it, changed := r.diff(name, value.Path{}.Attr(name), c.Recorded.Attr(name), c.Before.Attr(name)); changed {
			items = append(items, it)
		}
	}
	r.body(b, items)
}

func (r *renderer) header(b *strings.Builder, sym, addr, phrase string) {
	fmt.Fprintf(b, "%s %s %s\n", r.paint(fmt.Sprintf("%3s", sym), sym), addr, phrase)
}

// body writes a resource's items, indented under its header.
func (r *renderer) body(b *strings.Builder, items []item) {
	for _, line := range r.format(items) {
		b.WriteString("      ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

// item is one line of a block, such as `~ size = 2 -> 3`, whose value may
// continue over more lines.
type item struct {
	sym   string   // "+", "-", "~" or "" for hidden-count notes
	key   string   // attribute name or quoted map key; empty for list elements
	lines []string // the value, one or more lines
	note  string   // a comment after the value
}

func (r *renderer) created(after value.Value, writeOnly []string) []item {
	var items []item
	for _, name := range after.Type().AttrNames() {
		a := after.Attr(name)
		switch {
		case slices.Contains(writeOnly, name):
			items = append(items, item{sym: "+", key: name, lines: []string{"(write-only value)"}})
		case !a.IsNull():
			items = append(items, item{sym: "+", key: name, lines: r.value(a)})
		}
	}
	return items
}

func (r *renderer) deleted(before value.Value) []item {
	var items []item
	for _, name := range before.Type().AttrNames() {
		if b := before.Attr(name); !b.IsNull() {
			items = append(items, item{sym: "-", key: name, lines: r.value(b)})
		}
	}
	return items
}

func (r *renderer) changed(before, after value.Value, writeOnly []string) []item {
	var items []item
	hidden := 0
	for _, name := range after.Type().AttrNames() {
		if slices.Contains(writeOnly, name) {
			items = append(items, item{sym: "~", key: name, lines: []string{"(write-only value changed)"}})
			continue
		}
		it, changed := r.diff(name, value.Path{}.Attr(name), before.Attr(name), after.Attr(name))
		if !changed {
			hidden++
			continue
		}
		items = append(items, it)
	}
	return withHidden(items, hidden, "attribute")
}

func withHidden(items []item, n int, noun string) []item {
	if n == 0 {
		return items
	}
	if n != 1 {
		noun += "s"
	}
	return append(items, item{lines: []string{fmt.Sprintf("# (%d unchanged %s hidden)", n, noun)}})
}

// diff describes the change from b to a at path, and reports whether there
// is one.
func (r *renderer) diff(key string, path value.Path, b, a value.Value) (item, bool) {
	if a.IsWhollyKnown() && b.UnmarkDeep().Equal(a.UnmarkDeep()) {
		return item{}, false
	}
	it := item{sym: "~", key: key}
	for _, p := range r.replace {
		if p.Equal(path) {
			it.note = "# forces replacement"
		}
	}
	switch {
	case b.IsNull():
		it.sym, it.lines = "+", r.value(a)
	case a.IsNull():
		it.sym, it.lines = "-", arrow(r.value(b), []string{"null"})
	case b.IsSensitive() || a.IsSensitive():
		it.lines = []string{"(sensitive value)"}
	case !a.IsKnown():
		it.lines = arrow(r.value(b), []string{"(known after apply)"})
	case sameKind(a, b, value.KindMap) || sameKind(a, b, value.KindObject):
		it.lines = block("{", r.fieldsDiff(path, b, a), "}")
	case sameKind(a, b, value.KindList) || sameKind(a, b, value.KindSet):
		it.lines = block("[", r.elementsDiff(b, a), "]")
	default:
		it.lines = arrow(r.value(b), r.value(a))
	}
	return it, true
}

func sameKind(a, b value.Value, k value.Kind) bool {
	return a.Type().Kind() == k && b.Type().Kind() == k
}

// fieldsDiff diffs two known maps, or two known objects, key by key.
func (r *renderer) fieldsDiff(path value.Path, b, a value.Value) []item {
	var items []item
	hidden := 0
	noun := "attribute"
	if a.Type().Kind() == value.KindObject {
		for _, name := range a.Type().AttrNames() {
			if it, ok := r.diff(name, path.Attr(name), b.Attr(name), a.Attr(name)); ok {
				items = append(items, it)
			} else {
				hidden++
			}
		}
		return withHidden(items, hidden, noun)
	}
	noun = "element"
	keys := map[string]bool{}
	for _, k := range b.MapKeys() {
		keys[k] = true
	}
	for _, k := range a.MapKeys() {
		keys[k] = true
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		bv, inB := b.MapIndex(k)
		av, inA := a.MapIndex(k)
		label := strconv.Quote(k)
		switch {
		case !inB:
			items = append(items, item{sym: "+", key: label, lines: r.value(av)})
		case !inA:
			items = append(items, item{sym: "-", key: label, lines: arrow(r.value(bv), []string{"null"})})
		default:
			if it, ok := r.diff(label, path.Key(k), bv, av); ok {
				items = append(items, it)
			} else {
				hidden++
			}
		}
	}
	return withHidden(items, hidden, noun)
}

// elementsDiff diffs two known lists or sets as collections: elements
// only before are removed, elements only after are added.
func (r *renderer) elementsDiff(b, a value.Value) []item {
	before, after := b.Elements(), a.Elements()
	used := make([]bool, len(after))
	var removed []value.Value
	hidden := 0
outer:
	for _, e := range before {
		for i, f := range after {
			if !used[i] && f.IsWhollyKnown() && e.UnmarkDeep().Equal(f.UnmarkDeep()) {
				used[i] = true
				hidden++
				continue outer
			}
		}
		removed = append(removed, e)
	}
	var items []item
	for _, e := range removed {
		items = append(items, item{sym: "-", lines: r.value(e)})
	}
	for i, f := range after {
		if !used[i] {
			items = append(items, item{sym: "+", lines: r.value(f)})
		}
	}
	return withHidden(items, hidden, "element")
}

// value renders a value on its own: one line for a primitive, a block for
// a collection.
func (r *renderer) value(v value.Value) []string {
	switch {
	case v.IsSensitive():
		return []string{"(sensitive value)"}
	case !v.IsKnown():
		return []string{"(known after apply)"}
	case v.IsNull():
		return []string{"null"}
	}
	switch v.Type().Kind() {
	case value.KindString:
		return stringLines(v.AsString())
	case value.KindNumber:
		return []string{v.NumberString()}
	case value.KindBool:
		return []string{strconv.FormatBool(v.AsBool())}
	case value.KindList, value.KindSet:
		if v.Len() == 0 {
			return []string{"[]"}
		}
		var items []item
		for _, e := range v.Elements() {
			items = append(items, item{lines: r.value(e)})
		}
		return block("[", items, "]")
	case value.KindMap:
		if v.Len() == 0 {
			return []string{"{}"}
		}
		var items []item
		for _, k := range v.MapKeys() {
			e, _ := v.MapIndex(k)
			items = append(items, item{key: strconv.Quote(k), lines: r.value(e)})
		}
		return block("{", items, "}")
	case value.KindObject:
		var items []item
		for _, name := range v.Type().AttrNames() {
			if a := v.Attr(name); !a.IsNull() {
				items = append(items, item{key: name, lines: r.value(a)})
			}
		}
		if len(items) == 0 {
			return []string{"{}"}
		}
		return block("{", items, "}")
	}
	return []string{v.String()}
}

// stringLines renders a string quoted, or as a heredoc when it spans lines
// and every line is printable, which keeps documents such as JSON policies
// readable.
func stringLines(s string) []string {
	body := strings.TrimSuffix(s, "\n")
	if !strings.Contains(body, "\n") {
		return []string{strconv.Quote(s)}
	}
	lines := strings.Split(body, "\n")
	for _, l := range lines {
		if strconv.Quote(l) != `"`+strings.ReplaceAll(l, `"`, `\"`)+`"` || l == "EOT" {
			return []string{strconv.Quote(s)}
		}
	}
	out := []string{"<<EOT"}
	for _, l := range lines {
		out = append(out, "  "+l)
	}
	return append(out, "EOT")
}

// block nests items between open and close lines. Nested items render
// without colors; only the outermost symbols are painted.
func block(open string, items []item, closing string) []string {
	plain := &renderer{}
	lines := []string{open}
	for _, l := range plain.format(items) {
		lines = append(lines, "  "+l)
	}
	return append(lines, closing)
}

// format lays out items with their symbols in one column and their "="
// signs aligned.
func (r *renderer) format(items []item) []string {
	width := 0
	hasSym := false
	for _, it := range items {
		width = max(width, len(it.key))
		hasSym = hasSym || it.sym != ""
	}
	var out []string
	for _, it := range items {
		var b strings.Builder
		if hasSym {
			sym := it.sym
			if sym == "" {
				sym = " "
			}
			b.WriteString(r.paint(sym, sym))
			b.WriteByte(' ')
		}
		if it.key != "" {
			b.WriteString(it.key)
			b.WriteString(strings.Repeat(" ", width-len(it.key)))
			b.WriteString(" = ")
		}
		b.WriteString(it.lines[0])
		if len(it.lines) == 1 && it.note != "" {
			b.WriteString("  ")
			b.WriteString(it.note)
		}
		out = append(out, b.String())
		for i, l := range it.lines[1:] {
			last := i == len(it.lines)-2
			line := l
			if hasSym {
				line = "  " + l
			}
			if last && it.note != "" {
				line += "  " + it.note
			}
			out = append(out, line)
		}
	}
	return out
}

// arrow joins a before and an after value: on one line if both fit,
// otherwise one after the other.
func arrow(before, after []string) []string {
	if len(before) == 1 && len(after) == 1 {
		return []string{before[0] + " -> " + after[0]}
	}
	out := append([]string{}, before...)
	out[len(out)-1] += " ->"
	return append(out, after...)
}

var colors = map[string]string{"+": "32", "-": "31", "~": "33", "-/+": "35", "+/-": "35"}

func (r *renderer) paint(s, sym string) string {
	c, ok := colors[strings.TrimSpace(sym)]
	if !r.color || !ok {
		return s
	}
	return "\x1b[" + c + "m" + s + "\x1b[0m"
}
