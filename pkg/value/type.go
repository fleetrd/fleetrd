package value

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Kind identifies the shape of a Type.
type Kind uint8

// The kinds of Type. The zero Kind is invalid.
const (
	KindInvalid Kind = iota
	KindString
	KindNumber
	KindBool
	KindList
	KindSet
	KindMap
	KindObject
	KindDynamic
)

func (k Kind) String() string {
	switch k {
	case KindString:
		return "string"
	case KindNumber:
		return "number"
	case KindBool:
		return "bool"
	case KindList:
		return "list"
	case KindSet:
		return "set"
	case KindMap:
		return "map"
	case KindObject:
		return "object"
	case KindDynamic:
		return "dynamic"
	default:
		return "invalid"
	}
}

// Type describes the values an attribute can hold. Types are immutable and
// safe to share. The zero Type is invalid.
type Type struct {
	kind  Kind
	elem  *Type           // list, set and map
	attrs map[string]Type // object
	names []string        // object attribute names, sorted
}

// The primitive types, and Dynamic, which stands for any type. A value at a
// dynamic position carries its own concrete type.
var (
	String  = Type{kind: KindString}
	Number  = Type{kind: KindNumber}
	Bool    = Type{kind: KindBool}
	Dynamic = Type{kind: KindDynamic}
)

// List returns the type of ordered sequences of elem.
func List(elem Type) Type { return collection(KindList, elem) }

// Set returns the type of unordered collections of distinct elem values.
func Set(elem Type) Type { return collection(KindSet, elem) }

// Map returns the type of string-keyed maps of elem.
func Map(elem Type) Type { return collection(KindMap, elem) }

func collection(k Kind, elem Type) Type {
	if !elem.IsValid() {
		panic(fmt.Sprintf("value: %s of invalid element type", k))
	}
	return Type{kind: k, elem: &elem}
}

// Object returns the type of objects with exactly the given attributes.
func Object(attrs map[string]Type) Type {
	t := Type{kind: KindObject, attrs: make(map[string]Type, len(attrs))}
	for name, at := range attrs {
		if !at.IsValid() {
			panic(fmt.Sprintf("value: object attribute %q has invalid type", name))
		}
		t.attrs[name] = at
	}
	t.names = slices.Sorted(maps.Keys(t.attrs))
	return t
}

// Kind returns the type's kind.
func (t Type) Kind() Kind { return t.kind }

// IsValid reports whether t is a real type rather than the zero Type.
func (t Type) IsValid() bool { return t.kind != KindInvalid }

// IsPrimitive reports whether t is a string, number or bool type.
func (t Type) IsPrimitive() bool {
	return t.kind == KindString || t.kind == KindNumber || t.kind == KindBool
}

// IsCollection reports whether t is a list, set or map type.
func (t Type) IsCollection() bool {
	return t.kind == KindList || t.kind == KindSet || t.kind == KindMap
}

// Elem returns the element type of a list, set or map type.
func (t Type) Elem() Type {
	if !t.IsCollection() {
		panic(fmt.Sprintf("value: Elem of %s type", t.kind))
	}
	return *t.elem
}

// AttrNames returns an object type's attribute names in sorted order.
func (t Type) AttrNames() []string {
	t.mustBe(KindObject)
	return slices.Clone(t.names)
}

// AttrType returns the type of an object type's attribute.
func (t Type) AttrType(name string) (Type, bool) {
	t.mustBe(KindObject)
	at, ok := t.attrs[name]
	return at, ok
}

func (t Type) mustBe(k Kind) {
	if t.kind != k {
		panic(fmt.Sprintf("value: %s operation on %s type", k, t.kind))
	}
}

// Equal reports whether t and o are the same type.
func (t Type) Equal(o Type) bool {
	if t.kind != o.kind {
		return false
	}
	switch t.kind {
	case KindList, KindSet, KindMap:
		return t.elem.Equal(*o.elem)
	case KindObject:
		if len(t.attrs) != len(o.attrs) {
			return false
		}
		for name, at := range t.attrs {
			ot, ok := o.attrs[name]
			if !ok || !at.Equal(ot) {
				return false
			}
		}
	}
	return true
}

// Accepts reports whether a value of type o may appear where t is expected:
// the types are equal except that Dynamic in t accepts any type.
func (t Type) Accepts(o Type) bool {
	if t.kind == KindDynamic {
		return o.IsValid()
	}
	if t.kind != o.kind {
		return false
	}
	switch t.kind {
	case KindList, KindSet, KindMap:
		return t.elem.Accepts(*o.elem)
	case KindObject:
		if len(t.attrs) != len(o.attrs) {
			return false
		}
		for name, at := range t.attrs {
			ot, ok := o.attrs[name]
			if !ok || !at.Accepts(ot) {
				return false
			}
		}
	}
	return true
}

// HasDynamic reports whether Dynamic appears anywhere in t.
func (t Type) HasDynamic() bool {
	switch t.kind {
	case KindDynamic:
		return true
	case KindList, KindSet, KindMap:
		return t.elem.HasDynamic()
	case KindObject:
		for _, at := range t.attrs {
			if at.HasDynamic() {
				return true
			}
		}
	}
	return false
}

// String returns a compact description of t, such as list(string) or
// object({name=string, size=number}).
func (t Type) String() string {
	switch t.kind {
	case KindList, KindSet, KindMap:
		return fmt.Sprintf("%s(%s)", t.kind, t.elem)
	case KindObject:
		var b strings.Builder
		b.WriteString("object({")
		for i, name := range t.names {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s=%s", name, t.attrs[name])
		}
		b.WriteString("})")
		return b.String()
	default:
		return t.kind.String()
	}
}

// maxTypeDepth bounds the nesting of types read from JSON, so hostile input
// can't drive the decoders into deep recursion.
const maxTypeDepth = 64

// MarshalJSON encodes t as "string", "number", "bool", "dynamic",
// ["list", T], ["set", T], ["map", T] or ["object", {"name": T, ...}].
// Object attributes are written in sorted order, so the encoding is canonical.
func (t Type) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := t.writeJSON(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (t Type) writeJSON(buf *bytes.Buffer) error {
	switch t.kind {
	case KindString, KindNumber, KindBool, KindDynamic:
		fmt.Fprintf(buf, "%q", t.kind)
	case KindList, KindSet, KindMap:
		fmt.Fprintf(buf, "[%q,", t.kind)
		if err := t.elem.writeJSON(buf); err != nil {
			return err
		}
		buf.WriteByte(']')
	case KindObject:
		buf.WriteString(`["object",{`)
		for i, name := range t.names {
			if i > 0 {
				buf.WriteByte(',')
			}
			key, err := json.Marshal(name)
			if err != nil {
				return err
			}
			buf.Write(key)
			buf.WriteByte(':')
			if err := t.attrs[name].writeJSON(buf); err != nil {
				return err
			}
		}
		buf.WriteString("}]")
	default:
		return errors.New("value: cannot encode invalid type")
	}
	return nil
}

// UnmarshalJSON decodes the encoding written by MarshalJSON.
func (t *Type) UnmarshalJSON(data []byte) error {
	parsed, err := parseTypeJSON(data, 0)
	if err != nil {
		return err
	}
	*t = parsed
	return nil
}

// ParseTypeJSON decodes a type from its JSON encoding.
func ParseTypeJSON(data []byte) (Type, error) {
	return parseTypeJSON(data, 0)
}

func parseTypeJSON(data []byte, depth int) (Type, error) {
	if depth > maxTypeDepth {
		return Type{}, fmt.Errorf("value: type nested deeper than %d levels", maxTypeDepth)
	}
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var name string
		if err := json.Unmarshal(data, &name); err != nil {
			return Type{}, fmt.Errorf("value: invalid type: %w", err)
		}
		switch name {
		case "string":
			return String, nil
		case "number":
			return Number, nil
		case "bool":
			return Bool, nil
		case "dynamic":
			return Dynamic, nil
		}
		return Type{}, fmt.Errorf("value: unknown type %q", name)
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(data, &parts); err != nil {
		return Type{}, fmt.Errorf("value: invalid type: %w", err)
	}
	if len(parts) != 2 {
		return Type{}, errors.New("value: invalid type: compound types are 2-element arrays")
	}
	var kind string
	if err := json.Unmarshal(parts[0], &kind); err != nil {
		return Type{}, fmt.Errorf("value: invalid type kind: %w", err)
	}
	switch kind {
	case "list", "set", "map":
		elem, err := parseTypeJSON(parts[1], depth+1)
		if err != nil {
			return Type{}, err
		}
		switch kind {
		case "list":
			return List(elem), nil
		case "set":
			return Set(elem), nil
		default:
			return Map(elem), nil
		}
	case "object":
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(parts[1], &raw); err != nil {
			return Type{}, fmt.Errorf("value: invalid object type: %w", err)
		}
		if raw == nil {
			return Type{}, errors.New("value: invalid object type: attributes must be an object")
		}
		attrs := make(map[string]Type, len(raw))
		for name, r := range raw {
			at, err := parseTypeJSON(r, depth+1)
			if err != nil {
				return Type{}, fmt.Errorf("attribute %q: %w", name, err)
			}
			attrs[name] = at
		}
		return Object(attrs), nil
	}
	return Type{}, fmt.Errorf("value: unknown type kind %q", kind)
}
