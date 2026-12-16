// Package schema describes the attributes of a resource type and the rules
// that govern them: which are required, which the provider computes, which
// force replacement, which are never read back, which are secret, and how
// equivalent values are recognized.
package schema

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/value"
)

// Schema describes one resource type, or a provider's own configuration.
type Schema struct {
	// Version increases whenever stored state must be migrated to match a
	// changed schema. Providers migrate state from older versions in
	// UpgradeState.
	Version int64

	Description string

	// Attributes are the resource's top-level attributes, keyed by name.
	Attributes map[string]*Attribute
}

// Attribute describes one attribute and its rules.
type Attribute struct {
	Type        value.Type
	Description string

	// Exactly one of Required, Optional or Computed must be set, except
	// that Optional and Computed may be set together: the user may set the
	// value, and if they don't, the provider chooses it.
	Required bool
	Optional bool
	Computed bool

	// CreateOnly means the attribute can't change after creation: changing
	// it replaces the resource.
	CreateOnly bool

	// WriteOnly means the value is sent to the provider but never read back
	// or stored in state, as with a password. The provider records a salted
	// digest of the applied value so that a change can still be detected.
	WriteOnly bool

	// Sensitive values are redacted in plans, diffs and audit records.
	Sensitive bool

	// Default, if valid, is used when an optional attribute is null in the
	// configuration.
	Default value.Value

	// Normalizer, if set, recognizes equivalent values, such as reformatted
	// JSON documents, so that they don't show as changes.
	Normalizer *Normalizer
}

var attributeNamePattern = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)

// Validate checks that the schema's rules are consistent with each other.
func (s *Schema) Validate() error {
	if s.Version < 0 {
		return errors.New("schema: version must not be negative")
	}
	var errs []error
	for _, name := range s.AttributeNames() {
		if err := s.Attributes[name].validate(name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *Attribute) validate(name string) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("schema: attribute %q: %s", name, fmt.Sprintf(format, args...))
	}
	switch {
	case a == nil:
		return fail("missing definition")
	case !attributeNamePattern.MatchString(name):
		return fail("name must be lowerCamelCase ASCII")
	case !a.Type.IsValid():
		return fail("type is missing")
	case a.Required && (a.Optional || a.Computed):
		return fail("required attributes can't also be optional or computed")
	case !a.Required && !a.Optional && !a.Computed:
		return fail("must be required, optional or computed")
	case a.WriteOnly && a.Computed:
		return fail("write-only attributes are never read back, so they can't be computed")
	case a.CreateOnly && !a.Required && !a.Optional:
		return fail("create-only attributes must be settable")
	case a.Normalizer != nil && (a.Normalizer.Name == "" || a.Normalizer.Normalize == nil):
		return fail("normalizer must have a name and a function")
	}
	if a.Default.IsValid() {
		switch {
		case !a.Optional || a.Computed:
			return fail("only optional, non-computed attributes can have a default")
		case !a.Default.IsWhollyKnown() || a.Default.IsNull():
			return fail("default must be known and not null")
		case !a.Type.Accepts(a.Default.Type()):
			return fail("default of type %s doesn't fit %s", a.Default.Type(), a.Type)
		}
	}
	return nil
}

// AttributeNames returns the attribute names in sorted order.
func (s *Schema) AttributeNames() []string {
	return slices.Sorted(maps.Keys(s.Attributes))
}

// Type returns the object type of values described by the schema.
func (s *Schema) Type() value.Type {
	attrs := make(map[string]value.Type, len(s.Attributes))
	for name, a := range s.Attributes {
		attrs[name] = a.Type
	}
	return value.Object(attrs)
}

// DecodeConfig converts configuration data decoded from YAML or JSON into
// a value of the schema's type and validates it.
func (s *Schema) DecodeConfig(data map[string]any) (value.Value, error) {
	v, err := value.FromNative(data, s.Type())
	if err != nil {
		return value.Value{}, err
	}
	if err := s.ValidateConfig(v); err != nil {
		return value.Value{}, err
	}
	return v, nil
}

// ValidateConfig checks a configuration value against the schema: required
// attributes are set and computed-only attributes are not. Unknown values
// pass, since they may only be resolved later.
func (s *Schema) ValidateConfig(cfg value.Value) error {
	if !cfg.IsValid() || !s.Type().Accepts(cfg.Type()) {
		return fmt.Errorf("schema: configuration of type %s doesn't fit %s", cfg.Type(), s.Type())
	}
	if cfg.IsNull() || !cfg.IsKnown() {
		return errors.New("schema: configuration must be a known object")
	}
	var errs []error
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		v := cfg.Attr(name)
		path := value.Path{}.Attr(name)
		switch {
		case a.Required && v.IsNull():
			errs = append(errs, &value.PathError{Path: path, Err: errors.New("is required")})
		case a.Computed && !a.Optional && !v.IsNull():
			errs = append(errs, &value.PathError{Path: path, Err: errors.New("is set by the provider and can't be configured")})
		}
	}
	return errors.Join(errs...)
}

// ApplyDefaults returns cfg with each null attribute that has a default
// set to that default.
func (s *Schema) ApplyDefaults(cfg value.Value) value.Value {
	return s.mapAttrs(cfg, func(a *Attribute, v value.Value) value.Value {
		if a.Default.IsValid() && v.IsNull() {
			return a.Default
		}
		return v
	})
}

// MarkSensitive returns v, an object of the schema's type, with each
// sensitive attribute's value marked sensitive. Null values stay unmarked:
// there is nothing to hide, and showing that no value is set is useful.
func (s *Schema) MarkSensitive(v value.Value) value.Value {
	return s.mapAttrs(v, func(a *Attribute, v value.Value) value.Value {
		if a.Sensitive && !v.IsNull() {
			return v.MarkSensitive()
		}
		return v
	})
}

// ClearWriteOnly returns v, an object of the schema's type, with every
// write-only attribute set to null, which is how they appear in state.
func (s *Schema) ClearWriteOnly(v value.Value) value.Value {
	return s.mapAttrs(v, func(a *Attribute, v value.Value) value.Value {
		if a.WriteOnly {
			return value.NullVal(a.Type)
		}
		return v
	})
}

func (s *Schema) mapAttrs(v value.Value, f func(*Attribute, value.Value) value.Value) value.Value {
	if v.IsNull() || !v.IsKnown() {
		return v
	}
	attrs := v.AttrsMap()
	for name, a := range s.Attributes {
		if cur, ok := attrs[name]; ok {
			attrs[name] = f(a, cur)
		}
	}
	out := value.ObjectVal(attrs)
	if v.IsSensitive() {
		out = out.MarkSensitive()
	}
	return out
}

// Provider holds everything a provider serves: the schema of its own
// configuration and the schema of each resource type, by type name.
type Provider struct {
	Config    *Schema
	Resources map[string]*Schema
}

// Validate checks every schema and type name.
func (p *Provider) Validate() error {
	var errs []error
	if p.Config != nil {
		if err := p.Config.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("provider config: %w", err))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Resources)) {
		if err := ValidateTypeName(name); err != nil {
			errs = append(errs, err)
			continue
		}
		if p.Resources[name] == nil {
			errs = append(errs, fmt.Errorf("%s: missing schema", name))
			continue
		}
		if err := p.Resources[name].Validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
		if _, ok := p.Resources[name].Attributes[BindingsField]; ok {
			errs = append(errs, fmt.Errorf("%s: attribute %q is reserved: manifests use spec.%s to set fields from other resources", name, BindingsField, BindingsField))
		}
	}
	return errors.Join(errs...)
}

// BindingsField is the field of a resource manifest's spec that lists its
// bindings, so no resource type can have an attribute of that name.
const BindingsField = "bindings"

var typeNamePattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)

// ValidateTypeName checks a resource type name of the form <Kind>.<group>,
// where the group is relative to fleetrd's API domain: Thing.mock, or
// Bucket.s3.aws.
func ValidateTypeName(name string) error {
	if !typeNamePattern.MatchString(name) {
		return fmt.Errorf("schema: invalid resource type name %q: want <Kind>.<group>, such as Bucket.s3.aws", name)
	}
	return nil
}

// SplitTypeName splits a valid type name into its kind and group.
func SplitTypeName(name string) (kind, group string, err error) {
	if err := ValidateTypeName(name); err != nil {
		return "", "", err
	}
	kind, group, _ = strings.Cut(name, ".")
	return kind, group, nil
}
