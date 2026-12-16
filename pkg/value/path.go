package value

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type stepKind uint8

const (
	stepAttr stepKind = iota + 1
	stepKey
	stepIndex
)

// PathStep is one step of a Path: an object attribute, a map key or a list
// index. Paths don't step into sets; a path to a set addresses the whole set.
type PathStep struct {
	kind  stepKind
	name  string // attribute name or map key
	index int
}

// AttrStep returns a step to an object attribute.
func AttrStep(name string) PathStep { return PathStep{kind: stepAttr, name: name} }

// KeyStep returns a step to a map element.
func KeyStep(key string) PathStep { return PathStep{kind: stepKey, name: key} }

// IndexStep returns a step to a list element.
func IndexStep(i int) PathStep { return PathStep{kind: stepIndex, index: i} }

// AttrName returns the attribute name of an attribute step.
func (s PathStep) AttrName() (string, bool) { return s.name, s.kind == stepAttr }

// MapKey returns the key of a map step.
func (s PathStep) MapKey() (string, bool) { return s.name, s.kind == stepKey }

// ListIndex returns the index of a list step.
func (s PathStep) ListIndex() (int, bool) { return s.index, s.kind == stepIndex }

// Path addresses a value inside another value. The empty Path addresses the
// whole value.
type Path []PathStep

// Attr returns p extended by an attribute step. p is not modified.
func (p Path) Attr(name string) Path { return append(slices.Clip(p), AttrStep(name)) }

// Key returns p extended by a map key step. p is not modified.
func (p Path) Key(key string) Path { return append(slices.Clip(p), KeyStep(key)) }

// Index returns p extended by a list index step. p is not modified.
func (p Path) Index(i int) Path { return append(slices.Clip(p), IndexStep(i)) }

// Equal reports whether p and o address the same place.
func (p Path) Equal(o Path) bool { return slices.Equal(p, o) }

// HasPrefix reports whether p starts with every step of prefix.
func (p Path) HasPrefix(prefix Path) bool {
	return len(p) >= len(prefix) && slices.Equal(p[:len(prefix)], prefix)
}

// String formats p as, for example, rules[0].port or tags["env"]. The empty
// path formats as an empty string.
func (p Path) String() string {
	var b strings.Builder
	for i, s := range p {
		switch s.kind {
		case stepAttr:
			if isIdentifier(s.name) {
				if i > 0 {
					b.WriteByte('.')
				}
				b.WriteString(s.name)
			} else {
				fmt.Fprintf(&b, "[%s]", strconv.Quote(s.name))
			}
		case stepKey:
			fmt.Fprintf(&b, "[%s]", strconv.Quote(s.name))
		case stepIndex:
			fmt.Fprintf(&b, "[%d]", s.index)
		}
	}
	return b.String()
}

func isIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// Get returns the value p addresses inside v. A value inside a sensitive
// value is itself marked sensitive. Stepping into an unknown value yields
// an unknown value of the right type.
func (p Path) Get(v Value) (Value, error) {
	sensitive := false
	for i, s := range p {
		sensitive = sensitive || v.sensitive
		if v.IsNull() {
			return Value{}, fmt.Errorf("value: %s is null", label(p[:i]))
		}
		switch s.kind {
		case stepAttr:
			if v.ty.kind != KindObject {
				return Value{}, fmt.Errorf("value: %s is a %s, not an object", label(p[:i]), v.ty)
			}
			at, ok := v.ty.attrs[s.name]
			if !ok {
				return Value{}, fmt.Errorf("value: %s has no attribute %q", label(p[:i]), s.name)
			}
			if !v.IsKnown() {
				v = UnknownVal(at)
				continue
			}
			v = v.v.(map[string]Value)[s.name]
		case stepKey:
			if v.ty.kind != KindMap {
				return Value{}, fmt.Errorf("value: %s is a %s, not a map", label(p[:i]), v.ty)
			}
			if !v.IsKnown() {
				v = UnknownVal(*v.ty.elem)
				continue
			}
			e, ok := v.v.(map[string]Value)[s.name]
			if !ok {
				return Value{}, fmt.Errorf("value: %s has no key %q", label(p[:i]), s.name)
			}
			v = e
		case stepIndex:
			if v.ty.kind != KindList {
				return Value{}, fmt.Errorf("value: %s is a %s, not a list", label(p[:i]), v.ty)
			}
			if !v.IsKnown() {
				v = UnknownVal(*v.ty.elem)
				continue
			}
			elems := v.v.([]Value)
			if s.index < 0 || s.index >= len(elems) {
				return Value{}, fmt.Errorf("value: %s has no index %d", label(p[:i]), s.index)
			}
			v = elems[s.index]
		default:
			return Value{}, fmt.Errorf("value: invalid path step at %s", label(p[:i]))
		}
	}
	if sensitive {
		v = v.MarkSensitive()
	}
	return v, nil
}

// label names a path in error messages.
func label(p Path) string {
	if len(p) == 0 {
		return "the value"
	}
	return p.String()
}
