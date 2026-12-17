// Package engine plans and applies revisions: the sets of resource
// manifests that describe a Stack. It has no Kubernetes dependency, so the
// controllers and the CLI can both call it, and its tests need no cluster.
package engine

import (
	"errors"
	"fmt"

	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/render"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Revision is a set of resources, checked against their schemas, and the
// dependencies their bindings make between them.
type Revision struct {
	// Resources holds every resource by address, such as Thing.mock/app.
	Resources map[string]*Resource

	// Graph has a node per resource address, and an edge from each
	// resource to every resource it takes a value from.
	Graph *graph.Graph
}

// Resource is one resource of a revision.
type Resource struct {
	Address string // such as Thing.mock/app
	Type    string // such as Thing.mock
	Name    string
	Source  string // where its manifest starts, as file:line
	Schema  *schema.Schema

	// Config is the resource's configuration from its spec. Every field a
	// binding sets is unknown here; planning fills it in.
	Config value.Value

	// Bindings are in the order the manifest lists them.
	Bindings []Binding

	// Retain is set by the manifest's deletion policy annotation. It is
	// recorded with the resource's state when it is applied, and keeps the
	// object in place if the manifest is later removed.
	Retain bool

	// CreateBeforeDelete is set by the manifest's replacement policy
	// annotation: when the resource has to be replaced, the new object is
	// created before the old one is deleted.
	CreateBeforeDelete bool
}

// Binding sets a field of a resource's configuration to the value of a
// field of another resource's state.
type Binding struct {
	Field     value.Path // in the resource's configuration
	From      string     // the address of the resource the value comes from
	FromField value.Path // in that resource's state
}

func (b Binding) String() string {
	return fmt.Sprintf("%s from %s %s", b.Field, b.From, b.FromField)
}

// SchemaFunc returns the schema of a resource type, or an error if no
// provider serves it.
type SchemaFunc func(typeName string) (*schema.Schema, error)

// NewRevision checks manifests against their schemas, and each binding
// against the schemas at both of its ends, then builds the dependency
// graph. It reports every problem it finds, each with the file and line
// of its manifest, and rejects dependency cycles.
func NewRevision(manifests []render.Manifest, schemaOf SchemaFunc) (*Revision, error) {
	rev := &Revision{Resources: map[string]*Resource{}, Graph: graph.New()}
	var errs []error

	// Every resource first, so bindings can name any of them.
	type entry struct {
		m render.Manifest
		r *Resource
	}
	var entries []entry
	for _, m := range manifests {
		addr := m.Address()
		if prev, dup := rev.Resources[addr]; dup {
			errs = append(errs, fmt.Errorf("%s: %s is already defined at %s", m.Source, addr, prev.Source))
			continue
		}
		typeName, err := m.TypeName()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", m.Source, err))
			continue
		}
		s, err := schemaOf(typeName)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %s: %w", m.Source, addr, err))
			continue
		}
		cfg, err := value.FromNative(m.Spec, s.Type())
		if err != nil {
			errs = append(errs, specError(m.Source, addr, err))
			continue
		}
		r := &Resource{
			Address: addr, Type: typeName, Name: m.Name, Source: m.Source, Schema: s, Config: cfg,
			Retain:             m.DeletionPolicy == render.DeletionPolicyRetain,
			CreateBeforeDelete: m.ReplacementPolicy == render.ReplacementPolicyCreateBeforeDelete,
		}
		rev.Resources[addr] = r
		rev.Graph.Add(addr)
		entries = append(entries, entry{m, r})
	}

	for _, e := range entries {
		r := e.r
		for i, b := range e.m.Bindings {
			at := fmt.Sprintf("%s: %s: spec.%s[%d]", r.Source, r.Address, schema.BindingsField, i)
			rb, ty, err := rev.checkBinding(r, b)
			if err == nil {
				r.Config, err = rb.Field.Set(r.Config, value.UnknownVal(ty))
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", at, err))
				continue
			}
			r.Bindings = append(r.Bindings, rb)
			rev.Graph.Depend(r.Address, rb.From)
		}
		if err := r.Schema.ValidateConfig(r.Config); err != nil {
			errs = append(errs, specError(r.Source, r.Address, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if _, err := rev.Graph.Order(); err != nil {
		return nil, err
	}
	return rev, nil
}

// checkBinding checks b, a binding of r, and returns it resolved, with the
// type of the field it sets.
func (rev *Revision) checkBinding(r *Resource, b render.Binding) (Binding, value.Type, error) {
	field, ty, err := value.ParsePath(b.Field, r.Schema.Type())
	if err != nil {
		return Binding{}, value.Type{}, fmt.Errorf("field %q: %w", b.Field, err)
	}
	name, _ := field[0].AttrName()
	if a := r.Schema.Attributes[name]; a.Computed && !a.Optional {
		return Binding{}, value.Type{}, fmt.Errorf("field %s is set by the provider, so it can't be bound", name)
	}
	for _, other := range r.Bindings {
		if field.HasPrefix(other.Field) || other.Field.HasPrefix(field) {
			return Binding{}, value.Type{}, fmt.Errorf("field %s overlaps %s, which another binding sets", field, other.Field)
		}
	}
	// Bindings that don't overlap this one leave nothing at its path, so
	// anything found there came from spec.
	if v, err := field.Get(r.Config); err == nil && !v.IsNull() {
		return Binding{}, value.Type{}, fmt.Errorf("field %s is set in spec as well; remove one", field)
	}

	from := b.From.Address()
	src, ok := rev.Resources[from]
	if !ok {
		return Binding{}, value.Type{}, fmt.Errorf("from: there is no %s in this revision", from)
	}
	fromField, fromTy, err := value.ParsePath(b.From.Field, src.Schema.Type())
	if err != nil {
		return Binding{}, value.Type{}, fmt.Errorf("from.field %q of %s: %w", b.From.Field, from, err)
	}
	fromName, _ := fromField[0].AttrName()
	if src.Schema.Attributes[fromName].WriteOnly {
		return Binding{}, value.Type{}, fmt.Errorf("from.field %s of %s is write-only: it is never stored, so it can't be bound", fromName, from)
	}
	if !ty.Accepts(fromTy) {
		return Binding{}, value.Type{}, fmt.Errorf("field %s is a %s, but %s of %s is a %s", field, ty, fromField, from, fromTy)
	}
	return Binding{Field: field, From: from, FromField: fromField}, ty, nil
}

// specError places a configuration error, or each of several joined ones,
// at its manifest.
func specError(source, addr string, err error) error {
	var errs []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	} else {
		errs = []error{err}
	}
	out := make([]error, len(errs))
	for i, e := range errs {
		var pe *value.PathError
		if errors.As(e, &pe) && len(pe.Path) > 0 {
			out[i] = fmt.Errorf("%s: %s: spec.%s: %w", source, addr, pe.Path, pe.Err)
		} else {
			out[i] = fmt.Errorf("%s: %s: spec: %w", source, addr, e)
		}
	}
	return errors.Join(out...)
}
