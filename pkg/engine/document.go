package engine

import (
	"errors"
	"maps"
	"slices"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Document returns the plan as a plan document, for review, approval and
// records. Sensitive values, and the digests of the revision and of each
// live state the plan was made from, are keyed with key: see
// plan.Redactor for what the key must be.
//
// The same revision planned against the same live state gives the same
// document, and so the same hash, as long as the key stays the same.
func (p *Plan) Document(key []byte) (*plan.Plan, error) {
	if p.rev == nil {
		return nil, errors.New("engine: Document needs a plan made by Revision.Plan")
	}
	r, err := plan.NewRedactor(key)
	if err != nil {
		return nil, err
	}
	doc := &plan.Plan{Revision: p.rev.digest(r)}
	for _, c := range p.Changes {
		rc := plan.ResourceChange{
			Address:            c.Address,
			Type:               c.Type,
			Action:             c.Action,
			Forget:             c.Forget,
			CreateBeforeDelete: c.CreateBeforeDelete,
			Drift:              c.Drift,
			DriftFields:        c.DriftFields,
			DependsOn:          c.DependsOn,
			WriteOnlyChanged:   c.WriteOnlyChanged,
			Fields:             fieldChanges(r, c),
		}
		if !c.Prior.IsNull() {
			rc.Observation = r.Digest("observation "+c.Address, c.Observed)
		}
		for _, path := range c.RequiresReplace {
			rc.RequiresReplace = append(rc.RequiresReplace, path.String())
		}
		doc.Resources = append(doc.Resources, rc)
	}
	return doc, nil
}

// fieldChanges lists the attributes c changes, from the live state to the
// planned one, with sensitive values redacted. What the schema calls
// sensitive is redacted even if the provider didn't mark it.
func fieldChanges(r *plan.Redactor, c *Change) []plan.FieldChange {
	if c.Forget {
		return nil
	}
	s := c.schema
	before, after := s.MarkSensitive(c.Observed), s.MarkSensitive(c.Planned)
	shownBefore, shownAfter := r.Value(c.Address, before), r.Value(c.Address, after)
	var out []plan.FieldChange
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		if a.WriteOnly {
			continue // never stored; WriteOnlyChanged says what changes
		}
		b, f := attrOrNull(before, name, a), attrOrNull(after, name, a)
		if f.IsWhollyKnown() && b.UnmarkDeep().Equal(f.UnmarkDeep()) {
			continue
		}
		out = append(out, plan.FieldChange{
			Name:   name,
			Before: attrOrNull(shownBefore, name, a),
			After:  attrOrNull(shownAfter, name, a),
		})
	}
	return out
}

// attrOrNull returns v's attribute name, which is null or unknown when v
// is.
func attrOrNull(v value.Value, name string, a *schema.Attribute) value.Value {
	if v.IsNull() {
		return value.NullVal(a.Type)
	}
	if !v.IsKnown() {
		return value.UnknownVal(a.Type)
	}
	return v.Attr(name)
}

// digest returns a keyed digest of the revision: every resource, with its
// configuration, bindings, and deletion and replacement policies. Where
// manifests came from doesn't count, so moving one to another file
// changes nothing.
func (rev *Revision) digest(r *plan.Redactor) string {
	bindingType := value.Object(map[string]value.Type{"field": value.String, "from": value.String, "fromField": value.String})
	resources := map[string]value.Value{}
	for _, addr := range slices.Sorted(maps.Keys(rev.Resources)) {
		res := rev.Resources[addr]
		bs := make([]value.Value, len(res.Bindings))
		for i, b := range res.Bindings {
			bs[i] = value.ObjectVal(map[string]value.Value{
				"field":     value.StringVal(b.Field.String()),
				"from":      value.StringVal(b.From),
				"fromField": value.StringVal(b.FromField.String()),
			})
		}
		resources[addr] = value.ObjectVal(map[string]value.Value{
			"type":               value.StringVal(res.Type),
			"config":             res.Config,
			"bindings":           value.ListVal(bindingType, bs...),
			"retain":             value.BoolVal(res.Retain),
			"createBeforeDelete": value.BoolVal(res.CreateBeforeDelete),
		})
	}
	return r.Digest("revision", value.ObjectVal(resources))
}
