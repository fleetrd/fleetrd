package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/value"
)

// Normalizer recognizes equivalent values of an attribute. Two values are
// equivalent when their normalized forms are equal, and the planner then
// keeps the live value instead of showing a change.
type Normalizer struct {
	// Name identifies the normalizer in schemas sent over the wire.
	Name string

	// Normalize returns the canonical form of a known, non-null value. An
	// error means the value can't be normalized, and it is compared as is.
	Normalize func(value.Value) (value.Value, error)
}

// Equivalent reports whether a and b normalize to the same value. Values
// that are null, unknown or fail to normalize are equivalent only if they
// are equal.
func (n *Normalizer) Equivalent(a, b value.Value) bool {
	a, b = a.UnmarkDeep(), b.UnmarkDeep()
	if a.Equal(b) {
		return true
	}
	if n == nil || a.IsNull() || b.IsNull() || !a.IsWhollyKnown() || !b.IsWhollyKnown() {
		return false
	}
	na, err := n.Normalize(a)
	if err != nil {
		return false
	}
	nb, err := n.Normalize(b)
	if err != nil {
		return false
	}
	return na.Equal(nb)
}

// JSON treats strings holding the same JSON document as equivalent,
// whatever their whitespace and object key order, as with IAM policies.
var JSON = &Normalizer{Name: "json", Normalize: normalizeJSON}

// CaseInsensitive treats strings that differ only in letter case as
// equivalent, as with identifiers that a cloud API lowercases.
var CaseInsensitive = &Normalizer{Name: "case-insensitive", Normalize: func(v value.Value) (value.Value, error) {
	if v.Type().Kind() != value.KindString {
		return value.Value{}, errors.New("case-insensitive normalizer needs a string")
	}
	return value.StringVal(strings.ToLower(v.AsString())), nil
}}

func normalizeJSON(v value.Value) (value.Value, error) {
	if v.Type().Kind() != value.KindString {
		return value.Value{}, errors.New("json normalizer needs a string")
	}
	dec := json.NewDecoder(strings.NewReader(v.AsString()))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return value.Value{}, err
	}
	if dec.More() {
		return value.Value{}, errors.New("json normalizer: more than one document")
	}
	// encoding/json writes object keys in sorted order and json.Number
	// verbatim, so this is canonical apart from number spelling.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return value.Value{}, err
	}
	return value.StringVal(strings.TrimSuffix(buf.String(), "\n")), nil
}

// BuiltinNormalizers are the normalizers known by name.
var BuiltinNormalizers = map[string]*Normalizer{
	JSON.Name:            JSON,
	CaseInsensitive.Name: CaseInsensitive,
}
