package plan

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/value"
)

// Plan is a plan document: what applying a revision would change, in the
// form that people review and approve and that fleetrd keeps. It holds no
// secrets. Each sensitive value is replaced by a keyed digest, so a change
// to a secret still shows as a change, and the digests of the revision and
// of each live state the plan was made from are keyed the same way.
//
// Hash identifies a plan. Planning the same revision against the same live
// state, with the same key, gives the same hash.
type Plan struct {
	// Revision is a digest of the revision planned.
	Revision string

	// Resources has an entry for each resource the plan covers, sorted by
	// address.
	Resources []ResourceChange
}

// ResourceChange is the plan for one resource.
type ResourceChange struct {
	Address string
	Type    string
	Action  Action

	// Forget means the resource leaves fleetrd's records without being
	// deleted: its manifest was removed and either its deletion policy is
	// Retain, or it was already deleted outside fleetrd.
	Forget bool

	// CreateBeforeDelete means a replacement creates the new object
	// before it deletes the old one, rather than after.
	CreateBeforeDelete bool

	// Drift reports that the live resource no longer matches fleetrd's
	// record, and DriftFields names the attributes changed outside
	// fleetrd. Drift with no fields means the resource was deleted.
	Drift       bool
	DriftFields []string

	// Observation is a digest of the live state the plan was made from.
	// It is empty for a new resource, for which there was nothing to read.
	Observation string

	// DependsOn lists the resources this one takes values from.
	DependsOn []string

	// Fields lists every attribute whose value changes, by name. Values
	// not known until apply are unknown.
	Fields []FieldChange

	// RequiresReplace lists the paths whose changes force a replacement.
	RequiresReplace []string

	// WriteOnlyChanged names the write-only attributes being set or
	// changed. Their values are never stored, so they aren't in Fields.
	WriteOnlyChanged []string
}

// FieldChange is the change to one attribute.
type FieldChange struct {
	Name   string
	Before value.Value // null for an attribute being set
	After  value.Value // null for an attribute being cleared
}

// formatVersion is the version of the document's encoding.
const formatVersion = 1

var (
	fieldType = value.Object(map[string]value.Type{
		"name":   value.String,
		"before": value.Dynamic,
		"after":  value.Dynamic,
	})
	resourceType = value.Object(map[string]value.Type{
		"address":          value.String,
		"type":             value.String,
		"action":           value.String,
		"forget":           value.Bool,
		"createFirst":      value.Bool,
		"drift":            value.Bool,
		"driftFields":      value.List(value.String),
		"observation":      value.String,
		"dependsOn":        value.List(value.String),
		"fields":           value.List(fieldType),
		"requiresReplace":  value.List(value.String),
		"writeOnlyChanged": value.List(value.String),
	})
	documentType = value.Object(map[string]value.Type{
		"formatVersion": value.Number,
		"revision":      value.String,
		"resources":     value.List(resourceType),
	})
)

// MarshalBinary returns the plan's canonical encoding: MessagePack, in the
// form the value package defines, of an object holding the document. Lists
// are written sorted, so the order of a Plan's slices doesn't matter.
func (p *Plan) MarshalBinary() ([]byte, error) {
	resources := slices.Clone(p.Resources)
	slices.SortFunc(resources, func(a, b ResourceChange) int { return strings.Compare(a.Address, b.Address) })
	rs := make([]value.Value, len(resources))
	for i, r := range resources {
		if i > 0 && r.Address == resources[i-1].Address {
			return nil, fmt.Errorf("plan: %s appears twice", r.Address)
		}
		fields := slices.Clone(r.Fields)
		slices.SortFunc(fields, func(a, b FieldChange) int { return strings.Compare(a.Name, b.Name) })
		fs := make([]value.Value, len(fields))
		for j, f := range fields {
			if !f.Before.IsValid() || !f.After.IsValid() {
				return nil, fmt.Errorf("plan: %s: field %s has no before or after value", r.Address, f.Name)
			}
			if f.Before.ContainsSensitive() && !redacted(f.Before) || f.After.ContainsSensitive() && !redacted(f.After) {
				return nil, fmt.Errorf("plan: %s: field %s holds a sensitive value that wasn't redacted", r.Address, f.Name)
			}
			fs[j] = value.ObjectVal(map[string]value.Value{
				"name": value.StringVal(f.Name), "before": f.Before, "after": f.After,
			})
		}
		rs[i] = value.ObjectVal(map[string]value.Value{
			"address":          value.StringVal(r.Address),
			"type":             value.StringVal(r.Type),
			"action":           value.StringVal(r.Action.String()),
			"forget":           value.BoolVal(r.Forget),
			"createFirst":      value.BoolVal(r.CreateBeforeDelete),
			"drift":            value.BoolVal(r.Drift),
			"driftFields":      sortedList(r.DriftFields),
			"observation":      value.StringVal(r.Observation),
			"dependsOn":        sortedList(r.DependsOn),
			"fields":           value.ListVal(fieldType, fs...),
			"requiresReplace":  sortedList(r.RequiresReplace),
			"writeOnlyChanged": sortedList(r.WriteOnlyChanged),
		})
	}
	doc := value.ObjectVal(map[string]value.Value{
		"formatVersion": value.NumberIntVal(formatVersion),
		"revision":      value.StringVal(p.Revision),
		"resources":     value.ListVal(resourceType, rs...),
	})
	return value.Marshal(doc, documentType)
}

// strings_ returns ss sorted, as a list value.
func sortedList(ss []string) value.Value {
	ss = slices.Clone(ss)
	slices.Sort(ss)
	out := make([]value.Value, len(ss))
	for i, s := range ss {
		out[i] = value.StringVal(s)
	}
	return value.ListVal(value.String, out...)
}

// UnmarshalBinary decodes a plan from its canonical encoding.
func (p *Plan) UnmarshalBinary(data []byte) error {
	doc, err := value.Unmarshal(data, documentType)
	if err != nil {
		return fmt.Errorf("plan: %w", err)
	}
	if doc.IsNull() || !doc.IsKnown() {
		return errors.New("plan: not a plan document")
	}
	if v := doc.Attr("formatVersion"); !v.Equal(value.NumberIntVal(formatVersion)) {
		return fmt.Errorf("plan: format version %v isn't supported; this fleetrd reads version %d", v, formatVersion)
	}
	out := Plan{Revision: docString(doc.Attr("revision"))}
	for _, r := range docElems(doc.Attr("resources")) {
		action, err := parseAction(docString(r.Attr("action")))
		if err != nil {
			return err
		}
		rc := ResourceChange{
			Address:            docString(r.Attr("address")),
			Type:               docString(r.Attr("type")),
			Action:             action,
			Forget:             docBool(r.Attr("forget")),
			CreateBeforeDelete: docBool(r.Attr("createFirst")),
			Drift:              docBool(r.Attr("drift")),
			DriftFields:        docStrings(r.Attr("driftFields")),
			Observation:        docString(r.Attr("observation")),
			DependsOn:          docStrings(r.Attr("dependsOn")),
			RequiresReplace:    docStrings(r.Attr("requiresReplace")),
			WriteOnlyChanged:   docStrings(r.Attr("writeOnlyChanged")),
		}
		for _, f := range docElems(r.Attr("fields")) {
			rc.Fields = append(rc.Fields, FieldChange{Name: docString(f.Attr("name")), Before: f.Attr("before"), After: f.Attr("after")})
		}
		out.Resources = append(out.Resources, rc)
	}
	*p = out
	return nil
}

func docElems(v value.Value) []value.Value {
	if v.IsNull() || !v.IsKnown() {
		return nil
	}
	return v.Elements()
}

func docString(v value.Value) string {
	if v.IsNull() || !v.IsKnown() {
		return ""
	}
	return v.AsString()
}

func docBool(v value.Value) bool { return !v.IsNull() && v.IsKnown() && v.AsBool() }

func docStrings(v value.Value) []string {
	var out []string
	for _, e := range docElems(v) {
		out = append(out, docString(e))
	}
	return out
}

func parseAction(s string) (Action, error) {
	for a := ActionNoop; a <= ActionDelete; a++ {
		if a.String() == s {
			return a, nil
		}
	}
	return 0, fmt.Errorf("plan: unknown action %q", s)
}

// Hash returns the SHA-256 hash of the plan's canonical encoding, written
// as sha256:<hex>.
func (p *Plan) Hash() (string, error) {
	enc, err := p.MarshalBinary()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(enc)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// MinKeySize is the shortest key a Redactor accepts, in bytes.
const MinKeySize = 32

// Redactor replaces sensitive values with digests keyed with a secret, so
// that a changed secret shows as a changed digest while the digest can't
// be checked against guesses by anyone without the key. The key must be
// random, kept secret, and stay the same for as long as plans should
// compare: a plan made with another key has other digests and another
// hash.
type Redactor struct {
	key []byte
}

// NewRedactor returns a Redactor that uses key, which must be at least
// MinKeySize bytes.
func NewRedactor(key []byte) (*Redactor, error) {
	if len(key) < MinKeySize {
		return nil, fmt.Errorf("plan: a redaction key must be at least %d bytes", MinKeySize)
	}
	return &Redactor{key: slices.Clone(key)}, nil
}

// Digest returns a keyed digest of v, written as hmac-sha256:<hex>. The
// context names where v is, such as a resource address and path, so that
// equal values in different places have different digests and reveal
// nothing by matching.
func (r *Redactor) Digest(context string, v value.Value) string {
	v = v.UnmarkDeep()
	enc, err := value.Marshal(v, value.Dynamic)
	if err != nil {
		panic(err) // every value encodes at a dynamic position
	}
	h := hmac.New(sha256.New, r.key)
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(context)))
	h.Write(n[:])
	h.Write([]byte(context))
	h.Write(enc)
	return "hmac-sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Value returns v with every known sensitive value in it replaced by its
// digest: a string, still marked sensitive. Unknown and null values have
// nothing to hide, so they keep their marks and stay as they are. The
// context is as for Digest; the path to each value inside v is added to
// it.
func (r *Redactor) Value(context string, v value.Value) value.Value {
	return r.redact(context, value.Path{}, v)
}

func (r *Redactor) redact(context string, at value.Path, v value.Value) value.Value {
	switch {
	case v.IsSensitive() && v.IsKnown() && !v.IsNull():
		return value.StringVal(r.Digest(context+" "+at.String(), v)).MarkSensitive()
	case v.IsNull() || !v.IsKnown() || !v.ContainsSensitive():
		return v
	}
	ty := v.Type()
	switch ty.Kind() {
	case value.KindList:
		out := make([]value.Value, v.Len())
		for i, e := range v.Elements() {
			out[i] = r.redact(context, at.Index(i), e)
		}
		return value.ListVal(listElem(out, ty), out...)
	case value.KindSet:
		out := make([]value.Value, v.Len())
		for i, e := range v.Elements() {
			// Set elements have no position; they share their set's path.
			out[i] = r.redact(context, at, e)
		}
		return value.SetVal(listElem(out, ty), out...)
	case value.KindMap:
		out := map[string]value.Value{}
		var all []value.Value
		for _, k := range v.MapKeys() {
			e, _ := v.MapIndex(k)
			out[k] = r.redact(context, at.Key(k), e)
			all = append(all, out[k])
		}
		return value.MapVal(listElem(all, ty), out)
	case value.KindObject:
		out := v.AttrsMap()
		for name, e := range out {
			out[name] = r.redact(context, at.Attr(name), e)
		}
		return value.ObjectVal(out)
	}
	return v
}

// listElem returns the element type for a collection rebuilt from elems:
// its own, unless a redacted element turned into a string, in which case
// the collection becomes dynamic.
func listElem(elems []value.Value, ty value.Type) value.Type {
	elem := ty.Elem()
	for _, e := range elems {
		if !elem.Accepts(e.Type()) {
			return value.Dynamic
		}
	}
	return elem
}

// redacted reports whether every sensitive value in v is a digest or has
// nothing to hide.
func redacted(v value.Value) bool {
	switch {
	case v.IsSensitive():
		return v.IsNull() || !v.IsKnown() || v.Type().Equal(value.String) && strings.HasPrefix(v.Unmark().AsString(), "hmac-sha256:")
	case v.IsNull() || !v.IsKnown() || !v.ContainsSensitive():
		return true
	case v.Type().Kind() == value.KindObject:
		for _, e := range v.AttrsMap() {
			if !redacted(e) {
				return false
			}
		}
		return true
	case v.Type().Kind() == value.KindMap:
		for _, k := range v.MapKeys() {
			if e, _ := v.MapIndex(k); !redacted(e) {
				return false
			}
		}
		return true
	default:
		for _, e := range v.Elements() {
			if !redacted(e) {
				return false
			}
		}
		return true
	}
}
