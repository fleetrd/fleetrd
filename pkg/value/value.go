package value

import (
	"bytes"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

type state uint8

const (
	stateKnown state = iota
	stateNull
	stateUnknown
)

// Value is an immutable value of some Type. Every value is known, null or
// unknown, and may carry a sensitive mark. The zero Value is invalid.
//
// A known value always has a concrete type at its top level; only null and
// unknown values can have type Dynamic. Collections whose element type is
// Dynamic may hold elements of different concrete types.
type Value struct {
	ty        Type
	state     state
	v         any // string, *big.Rat, bool, []Value (list, set) or map[string]Value (map, object)
	sensitive bool
}

// StringVal returns the string s. It panics if s is not valid UTF-8.
func StringVal(s string) Value {
	if !utf8.ValidString(s) {
		panic(fmt.Sprintf("value: string %q is not valid UTF-8", s))
	}
	return Value{ty: String, v: s}
}

// BoolVal returns the bool b.
func BoolVal(b bool) Value { return Value{ty: Bool, v: b} }

// NullVal returns the null value of type t.
func NullVal(t Type) Value {
	mustBeValidType(t)
	return Value{ty: t, state: stateNull}
}

// UnknownVal returns a value of type t that won't be known until apply.
func UnknownVal(t Type) Value {
	mustBeValidType(t)
	return Value{ty: t, state: stateUnknown}
}

func mustBeValidType(t Type) {
	if !t.IsValid() {
		panic("value: invalid type")
	}
}

// ListVal returns a list of elem holding elems in order.
func ListVal(elem Type, elems ...Value) Value {
	checkElems(elem, elems)
	return Value{ty: List(elem), v: slices.Clone(elems)}
}

// SetVal returns a set of elem holding the distinct values among elems.
// Elements are kept in canonical order. Sensitive marks on elements move to
// the set itself, so a set never reveals which of its elements is secret.
// Elements that aren't wholly known are never treated as duplicates.
func SetVal(elem Type, elems ...Value) Value {
	checkElems(elem, elems)
	type entry struct {
		v     Value
		enc   []byte
		known bool
	}
	sensitive := false
	entries := make([]entry, 0, len(elems))
	for _, e := range elems {
		if e.ContainsSensitive() {
			sensitive = true
			e = e.UnmarkDeep()
		}
		entries = append(entries, entry{v: e, enc: mustMarshal(e, elem), known: e.IsWhollyKnown()})
	}
	sort.SliceStable(entries, func(i, j int) bool { return bytes.Compare(entries[i].enc, entries[j].enc) < 0 })
	out := make([]Value, 0, len(entries))
	for i, e := range entries {
		if i > 0 && e.known && bytes.Equal(e.enc, entries[i-1].enc) {
			continue
		}
		out = append(out, e.v)
	}
	return Value{ty: Set(elem), v: out, sensitive: sensitive}
}

// MapVal returns a map of elem holding the entries of m.
func MapVal(elem Type, m map[string]Value) Value {
	mustBeValidType(elem)
	for k, e := range m {
		if !e.IsValid() || !elem.Accepts(e.ty) {
			panic(fmt.Sprintf("value: map element %q of type %s doesn't fit %s", k, e.ty, elem))
		}
	}
	return Value{ty: Map(elem), v: maps.Clone(nonNilMap(m))}
}

// ObjectVal returns an object whose type has exactly the attributes in m,
// each with the type of its value.
func ObjectVal(m map[string]Value) Value {
	types := make(map[string]Type, len(m))
	for name, a := range m {
		if !a.IsValid() {
			panic(fmt.Sprintf("value: object attribute %q is invalid", name))
		}
		types[name] = a.ty
	}
	return Value{ty: Object(types), v: maps.Clone(nonNilMap(m))}
}

func nonNilMap(m map[string]Value) map[string]Value {
	if m == nil {
		return map[string]Value{}
	}
	return m
}

func checkElems(elem Type, elems []Value) {
	mustBeValidType(elem)
	for i, e := range elems {
		if !e.IsValid() || !elem.Accepts(e.ty) {
			panic(fmt.Sprintf("value: element %d of type %s doesn't fit %s", i, e.ty, elem))
		}
	}
}

// IsValid reports whether v is a real value rather than the zero Value.
func (v Value) IsValid() bool { return v.ty.IsValid() }

// Type returns v's type.
func (v Value) Type() Type { return v.ty }

// IsNull reports whether v is null.
func (v Value) IsNull() bool { return v.state == stateNull }

// IsKnown reports whether v is known at its top level. A known value may
// still contain unknown values; see IsWhollyKnown.
func (v Value) IsKnown() bool { return v.state != stateUnknown }

// IsWhollyKnown reports whether v contains no unknown values.
func (v Value) IsWhollyKnown() bool {
	switch v.state {
	case stateUnknown:
		return false
	case stateNull:
		return true
	}
	switch p := v.v.(type) {
	case []Value:
		for _, e := range p {
			if !e.IsWhollyKnown() {
				return false
			}
		}
	case map[string]Value:
		for _, e := range p {
			if !e.IsWhollyKnown() {
				return false
			}
		}
	}
	return true
}

func (v Value) mustBeKnown(k Kind) {
	if v.ty.kind != k {
		panic(fmt.Sprintf("value: %s operation on %s value", k, v.ty))
	}
	if v.state != stateKnown {
		panic(fmt.Sprintf("value: %s operation on null or unknown value", k))
	}
}

// AsString returns a known string's contents.
func (v Value) AsString() string {
	v.mustBeKnown(KindString)
	return v.v.(string)
}

// AsBool returns a known bool.
func (v Value) AsBool() bool {
	v.mustBeKnown(KindBool)
	return v.v.(bool)
}

// Len returns the number of elements in a known list, set or map, or the
// number of attributes of a known object.
func (v Value) Len() int {
	if v.state != stateKnown {
		panic("value: Len of null or unknown value")
	}
	switch p := v.v.(type) {
	case []Value:
		return len(p)
	case map[string]Value:
		return len(p)
	}
	panic(fmt.Sprintf("value: Len of %s value", v.ty))
}

// Elements returns the elements of a known list in order, or of a known set
// in canonical order.
func (v Value) Elements() []Value {
	if v.ty.kind != KindList && v.ty.kind != KindSet {
		panic(fmt.Sprintf("value: Elements of %s value", v.ty))
	}
	v.mustBeKnown(v.ty.kind)
	return slices.Clone(v.v.([]Value))
}

// MapKeys returns a known map's keys in sorted order.
func (v Value) MapKeys() []string {
	v.mustBeKnown(KindMap)
	return slices.Sorted(maps.Keys(v.v.(map[string]Value)))
}

// MapIndex returns a known map's element for key k.
func (v Value) MapIndex(k string) (Value, bool) {
	v.mustBeKnown(KindMap)
	e, ok := v.v.(map[string]Value)[k]
	return e, ok
}

// Attr returns a known object's attribute. It panics if the object's type
// has no such attribute.
func (v Value) Attr(name string) Value {
	v.mustBeKnown(KindObject)
	a, ok := v.v.(map[string]Value)[name]
	if !ok {
		panic(fmt.Sprintf("value: object has no attribute %q", name))
	}
	return a
}

// AttrsMap returns a copy of a known object's attributes.
func (v Value) AttrsMap() map[string]Value {
	v.mustBeKnown(KindObject)
	return maps.Clone(v.v.(map[string]Value))
}

// Equal reports whether v and o are identical: the same type, the same
// state, the same marks and the same contents. Two unknown values of the
// same type are Equal; use IsWhollyKnown first where that matters. To
// compare ignoring sensitive marks, compare v.UnmarkDeep() with
// o.UnmarkDeep().
func (v Value) Equal(o Value) bool {
	if v.state != o.state || v.sensitive != o.sensitive || !v.ty.Equal(o.ty) {
		return false
	}
	if v.state != stateKnown {
		return true
	}
	switch p := v.v.(type) {
	case string:
		return p == o.v.(string)
	case bool:
		return p == o.v.(bool)
	case *big.Rat:
		return p.Cmp(o.v.(*big.Rat)) == 0
	case []Value:
		q := o.v.([]Value)
		return slices.EqualFunc(p, q, Value.Equal)
	case map[string]Value:
		q := o.v.(map[string]Value)
		return maps.EqualFunc(p, q, Value.Equal)
	}
	return false
}

// String formats v for logs, tests and debugging. Sensitive values are
// redacted, so the result is safe to log.
func (v Value) String() string {
	var b strings.Builder
	v.format(&b)
	return b.String()
}

func (v Value) format(b *strings.Builder) {
	switch {
	case !v.IsValid():
		b.WriteString("(invalid)")
		return
	case v.sensitive:
		b.WriteString("(sensitive)")
		return
	case v.state == stateUnknown:
		b.WriteString("(unknown)")
		return
	case v.state == stateNull:
		b.WriteString("null")
		return
	}
	switch v.ty.kind {
	case KindString:
		b.WriteString(strconv.Quote(v.v.(string)))
	case KindNumber:
		b.WriteString(formatDecimal(v.v.(*big.Rat)))
	case KindBool:
		b.WriteString(strconv.FormatBool(v.v.(bool)))
	case KindList, KindSet:
		if v.ty.kind == KindSet {
			b.WriteString("set")
		}
		b.WriteByte('[')
		for i, e := range v.v.([]Value) {
			if i > 0 {
				b.WriteString(", ")
			}
			e.format(b)
		}
		b.WriteByte(']')
	case KindMap:
		b.WriteString("map{")
		for i, k := range v.MapKeys() {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(k))
			b.WriteString(": ")
			v.v.(map[string]Value)[k].format(b)
		}
		b.WriteByte('}')
	case KindObject:
		b.WriteByte('{')
		for i, name := range v.ty.names {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(name)
			b.WriteString(": ")
			v.v.(map[string]Value)[name].format(b)
		}
		b.WriteByte('}')
	}
}
