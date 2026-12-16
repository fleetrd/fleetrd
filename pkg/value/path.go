package value

import (
	"errors"
	"fmt"
	"maps"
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

// ParsePath reads a path written as String writes it, such as rules[0].port
// or tags["app.kubernetes.io/name"], and checks it against ty, the type of
// the value it will address. A dot can also step into a map, as in
// tags.env, so paths read the way they would in YAML. ParsePath returns the
// path and the type of the value it addresses.
//
// Paths can't step into sets, whose elements have no stable position, or
// into dynamic values, whose structure isn't known until they are set.
// Errors describe the problem without repeating s, so callers can say
// which path they were reading.
func ParsePath(s string, ty Type) (Path, Type, error) {
	if s == "" {
		return nil, Type{}, errors.New("empty path")
	}
	var p Path
	rest := s
	for rest != "" {
		var name string
		quoted := false
		switch {
		case rest[0] == '[' && len(rest) > 1 && rest[1] == '"':
			q, err := strconv.QuotedPrefix(rest[1:])
			if err != nil {
				return nil, Type{}, fmt.Errorf("unterminated string after %s", label(p))
			}
			if !strings.HasPrefix(rest[1+len(q):], "]") {
				return nil, Type{}, fmt.Errorf("missing ] after %s", q)
			}
			name, _ = strconv.Unquote(q)
			quoted = true
			rest = rest[1+len(q)+1:]
		case rest[0] == '[':
			end := strings.IndexByte(rest, ']')
			if end < 0 {
				return nil, Type{}, errors.New("missing ]")
			}
			i, err := strconv.Atoi(rest[1:end])
			if err != nil || i < 0 || rest[1] == '+' {
				return nil, Type{}, fmt.Errorf("%q is not a list index or a quoted key", rest[:end+1])
			}
			switch ty.kind {
			case KindList:
			case KindSet:
				return nil, Type{}, fmt.Errorf("%s is a set, whose elements can't be addressed", label(p))
			case KindDynamic:
				return nil, Type{}, fmt.Errorf("%s can hold any type, so what's inside it can't be addressed", label(p))
			default:
				return nil, Type{}, fmt.Errorf("%s is a %s, not a list", label(p), ty)
			}
			p, ty = p.Index(i), *ty.elem
			rest = rest[end+1:]
			continue
		default:
			if len(p) > 0 {
				if rest[0] != '.' {
					return nil, Type{}, fmt.Errorf("expected . or [ after %s", label(p))
				}
				rest = rest[1:]
			}
			end := strings.IndexAny(rest, ".[")
			if end < 0 {
				end = len(rest)
			}
			name, rest = rest[:end], rest[end:]
			if !isIdentifier(name) {
				return nil, Type{}, fmt.Errorf("%q is not a name; quote it, as in [%q]", name, name)
			}
		}
		switch ty.kind {
		case KindObject:
			at, ok := ty.attrs[name]
			if !ok {
				return nil, Type{}, fmt.Errorf("%s has no attribute %q", label(p), name)
			}
			p, ty = p.Attr(name), at
		case KindMap:
			p, ty = p.Key(name), *ty.elem
		case KindSet:
			return nil, Type{}, fmt.Errorf("%s is a set, whose elements can't be addressed", label(p))
		case KindDynamic:
			return nil, Type{}, fmt.Errorf("%s can hold any type, so what's inside it can't be addressed", label(p))
		default:
			what := "attributes or keys"
			if quoted {
				what = "keys"
			}
			return nil, Type{}, fmt.Errorf("%s is a %s, which has no %s", label(p), ty, what)
		}
	}
	return p, ty, nil
}

// Set returns v with the value p addresses replaced by x. Null objects and
// maps along the way are filled in: an object with every attribute null, an
// empty map. A list element must already exist, and unknown values and sets
// can't be stepped into. Sensitive marks on the values along the way are
// kept.
//
// x must fit the type of the value it replaces. That is the declared type
// for a null or unknown value and for a list or map element, but a known
// value in an attribute declared Dynamic has the type of its content, so
// callers that know the declared type check against it.
func (p Path) Set(v, x Value) (Value, error) {
	return p.set(v, x, 0)
}

func (p Path) set(v, x Value, i int) (Value, error) {
	if i == len(p) {
		if !x.IsValid() || !v.ty.Accepts(x.ty) {
			return Value{}, fmt.Errorf("value: %s is a %s, which a %s doesn't fit", label(p), v.ty, x.ty)
		}
		return x, nil
	}
	if !v.IsKnown() {
		return Value{}, fmt.Errorf("value: %s is unknown", label(p[:i]))
	}
	var out Value
	switch s := p[i]; s.kind {
	case stepAttr:
		if v.ty.kind != KindObject {
			return Value{}, fmt.Errorf("value: %s is a %s, not an object", label(p[:i]), v.ty)
		}
		at, ok := v.ty.attrs[s.name]
		if !ok {
			return Value{}, fmt.Errorf("value: %s has no attribute %q", label(p[:i]), s.name)
		}
		attrs := make(map[string]Value, len(v.ty.attrs))
		if v.IsNull() {
			for name, t := range v.ty.attrs {
				attrs[name] = NullVal(t)
			}
		} else {
			maps.Copy(attrs, v.v.(map[string]Value))
		}
		if !attrs[s.name].IsValid() {
			attrs[s.name] = NullVal(at)
		}
		e, err := p.set(attrs[s.name], x, i+1)
		if err != nil {
			return Value{}, err
		}
		attrs[s.name] = e
		out = ObjectVal(attrs)
	case stepKey:
		if v.ty.kind != KindMap {
			return Value{}, fmt.Errorf("value: %s is a %s, not a map", label(p[:i]), v.ty)
		}
		elems := map[string]Value{}
		if !v.IsNull() {
			maps.Copy(elems, v.v.(map[string]Value))
		}
		old, ok := elems[s.name]
		if !ok {
			old = NullVal(*v.ty.elem)
		}
		e, err := p.set(old, x, i+1)
		if err != nil {
			return Value{}, err
		}
		elems[s.name] = e
		out = MapVal(*v.ty.elem, elems)
	case stepIndex:
		if v.ty.kind != KindList {
			return Value{}, fmt.Errorf("value: %s is a %s, not a list", label(p[:i]), v.ty)
		}
		var elems []Value
		if !v.IsNull() {
			elems = slices.Clone(v.v.([]Value))
		}
		if s.index < 0 || s.index >= len(elems) {
			return Value{}, fmt.Errorf("value: %s has no index %d", label(p[:i]), s.index)
		}
		e, err := p.set(elems[s.index], x, i+1)
		if err != nil {
			return Value{}, err
		}
		elems[s.index] = e
		out = ListVal(*v.ty.elem, elems...)
	default:
		return Value{}, fmt.Errorf("value: invalid path step at %s", label(p[:i]))
	}
	out.sensitive = v.sensitive
	return out, nil
}
