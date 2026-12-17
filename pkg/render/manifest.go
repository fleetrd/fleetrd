// Package render turns files people write into resource manifests. For now
// it reads plain YAML; Kustomize and Helm come later.
package render

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/fleetrd/fleetrd/api/v1alpha1"
	"github.com/fleetrd/fleetrd/pkg/schema"
)

// Manifest is one typed resource, such as a Thing.mock, as written in a
// file:
//
//	apiVersion: mock.fleetrd.com/v1alpha1
//	kind: Thing
//	metadata:
//	  name: example
//	spec:
//	  name: example-thing
type Manifest struct {
	APIVersion string
	Kind       string
	Name       string

	// Spec is the resource's configuration as decoded YAML: maps, slices,
	// strings, bools, nil and json.Number for exact numbers. It doesn't
	// include spec.bindings, which is parsed into Bindings.
	Spec map[string]any

	// Bindings set fields of Spec from other resources, in the order
	// written.
	Bindings []Binding

	// Annotations are the manifest's metadata.annotations.
	Annotations map[string]string

	// DeletionPolicy is what happens to the resource's object when the
	// manifest is removed, from the DeletionPolicyAnnotation.
	DeletionPolicy DeletionPolicy

	// ReplacementPolicy is the order of the steps when the resource is
	// replaced, from the ReplacementPolicyAnnotation.
	ReplacementPolicy ReplacementPolicy

	// Source is where the manifest starts, as file:line.
	Source string
}

// DeletionPolicyAnnotation sets a resource's deletion policy:
//
//	metadata:
//	  name: logs
//	  annotations:
//	    fleetrd.com/deletion-policy: Retain
//
// The policy is recorded when the resource is applied, and acts when the
// manifest is later removed. So to keep an object, apply the annotation
// first, then remove the manifest.
const DeletionPolicyAnnotation = "fleetrd.com/deletion-policy"

// DeletionPolicy is what happens to a resource's object when its manifest
// is removed.
type DeletionPolicy string

const (
	// DeletionPolicyDelete deletes the object. It is the default.
	DeletionPolicyDelete DeletionPolicy = "Delete"

	// DeletionPolicyRetain leaves the object in place, and fleetrd stops
	// managing it.
	DeletionPolicyRetain DeletionPolicy = "Retain"
)

// ReplacementPolicyAnnotation sets the order in which a resource is
// replaced, when a change can't be made in place:
//
//	metadata:
//	  name: web
//	  annotations:
//	    fleetrd.com/replacement-policy: CreateBeforeDelete
//
// Creating the new object first avoids a gap in service, but the old and
// new objects must be able to exist at once: two objects with the same
// unique name can't.
const ReplacementPolicyAnnotation = "fleetrd.com/replacement-policy"

// ReplacementPolicy is the order of the steps of a replacement.
type ReplacementPolicy string

const (
	// ReplacementPolicyDeleteBeforeCreate deletes the old object, then
	// creates the new one. It is the default.
	ReplacementPolicyDeleteBeforeCreate ReplacementPolicy = "DeleteBeforeCreate"

	// ReplacementPolicyCreateBeforeDelete creates the new object, moves
	// the resources that take values from it over, then deletes the old
	// one.
	ReplacementPolicyCreateBeforeDelete ReplacementPolicy = "CreateBeforeDelete"
)

// policies are the annotations fleetrd reads: what each sets, and the
// values it takes, the default first.
var policies = map[string]struct {
	what   string
	values []string
}{
	DeletionPolicyAnnotation:    {"deletion policy", []string{string(DeletionPolicyDelete), string(DeletionPolicyRetain)}},
	ReplacementPolicyAnnotation: {"replacement policy", []string{string(ReplacementPolicyDeleteBeforeCreate), string(ReplacementPolicyCreateBeforeDelete)}},
}

// Binding sets a field of a resource's configuration to the value of a
// field of another resource's state, such as a role's ARN, known once
// that resource exists. It is written in a manifest's spec as
//
//	bindings:
//	  - field: roleArn
//	    from:
//	      kind: Role
//	      name: app
//	      field: arn
//
// from.apiVersion names another API group, when the resource comes from
// another provider; it defaults to the manifest's own.
type Binding struct {
	// Field is the path of the value to set in this resource's
	// configuration, such as roleArn or tags.owner.
	Field string

	// From is where the value comes from.
	From Ref
}

// Ref names a field of another resource in the same revision.
type Ref struct {
	APIVersion string
	Kind       string
	Name       string

	// Field is the path of the value in that resource's state, such as
	// arn or endpoints[0].address.
	Field string
}

// TypeName returns the type of the resource ref names.
func (r Ref) TypeName() (string, error) { return typeName(r.APIVersion, r.Kind) }

// Address names the resource ref names, such as Role.iam.aws/app.
func (r Ref) Address() string { return address(r.APIVersion, r.Kind, r.Name) }

// TypeName returns the resource type, such as Thing.mock, from the
// manifest's API group and kind.
func (m Manifest) TypeName() (string, error) { return typeName(m.APIVersion, m.Kind) }

// Address names the manifest's resource, such as Thing.mock/example.
func (m Manifest) Address() string { return address(m.APIVersion, m.Kind, m.Name) }

func typeName(apiVersion, kind string) (string, error) {
	group, version, ok := strings.Cut(apiVersion, "/")
	if !ok || version != v1alpha1.Version {
		return "", fmt.Errorf("apiVersion %q must be <group>.%s/%s", apiVersion, v1alpha1.Domain, v1alpha1.Version)
	}
	rel, ok := strings.CutSuffix(group, "."+v1alpha1.Domain)
	if !ok || rel == "" {
		return "", fmt.Errorf("apiVersion %q is not a fleetrd resource group: it must end in .%s", apiVersion, v1alpha1.Domain)
	}
	name := kind + "." + rel
	if err := schema.ValidateTypeName(name); err != nil {
		return "", fmt.Errorf("kind %q in group %q: %w", kind, group, err)
	}
	return name, nil
}

func address(apiVersion, kind, name string) string {
	t, err := typeName(apiVersion, kind)
	if err != nil {
		t = kind
	}
	return t + "/" + name
}

// Load reads manifests from a YAML file, or from every .yaml and .yml file
// directly inside a directory, in name order.
func Load(path string) ([]Manifest, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	files := []string{path}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		files = nil
		for _, e := range entries {
			if ext := filepath.Ext(e.Name()); !e.IsDir() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("no .yaml or .yml files in %s", path)
		}
	}
	var all []Manifest
	seen := map[string]string{}
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		ms, err := Parse(f, file)
		f.Close()
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			if prev, dup := seen[m.Address()]; dup {
				return nil, fmt.Errorf("%s: %s is already defined at %s", m.Source, m.Address(), prev)
			}
			seen[m.Address()] = m.Source
		}
		all = append(all, ms...)
	}
	return all, nil
}

var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// Parse reads the manifests in a YAML stream. Empty documents are skipped.
func Parse(r io.Reader, source string) ([]Manifest, error) {
	loader, err := yaml.NewLoader(r)
	if err != nil {
		return nil, err
	}
	var out []Manifest
	for {
		var doc yaml.Node
		err := loader.Load(&doc)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source, err)
		}
		at := fmt.Sprintf("%s:%d", source, doc.Line)
		c := &converter{}
		data, err := c.native(&doc, 0)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		if data == nil {
			continue
		}
		m, err := manifestFrom(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", at, err)
		}
		m.Source = at
		out = append(out, m)
	}
}

func manifestFrom(data any) (Manifest, error) {
	top, ok := data.(map[string]any)
	if !ok {
		return Manifest{}, errors.New("a manifest must be a mapping")
	}
	var m Manifest
	for k := range top {
		if !slices.Contains([]string{"apiVersion", "kind", "metadata", "spec"}, k) {
			return Manifest{}, fmt.Errorf("unknown field %q; a manifest has apiVersion, kind, metadata and spec", k)
		}
	}
	m.APIVersion, _ = top["apiVersion"].(string)
	m.Kind, _ = top["kind"].(string)
	if m.APIVersion == "" || m.Kind == "" {
		return Manifest{}, errors.New("apiVersion and kind are required strings")
	}
	meta, ok := top["metadata"].(map[string]any)
	if !ok {
		return Manifest{}, errors.New("metadata is required")
	}
	for k := range meta {
		if !slices.Contains([]string{"name", "labels", "annotations"}, k) {
			return Manifest{}, fmt.Errorf("unsupported metadata field %q", k)
		}
	}
	m.Name, _ = meta["name"].(string)
	if !namePattern.MatchString(m.Name) || len(m.Name) > 253 {
		return Manifest{}, fmt.Errorf("metadata.name %q must be a DNS subdomain name: lowercase letters, digits, '-' and '.'", m.Name)
	}
	if _, err := stringMap(meta["labels"], "metadata.labels"); err != nil {
		return Manifest{}, err
	}
	var err error
	if m.Annotations, err = stringMap(meta["annotations"], "metadata.annotations"); err != nil {
		return Manifest{}, err
	}
	if err := checkAnnotations(m.Annotations); err != nil {
		return Manifest{}, err
	}
	deletion, err := policy(m.Annotations, DeletionPolicyAnnotation)
	if err != nil {
		return Manifest{}, err
	}
	replacement, err := policy(m.Annotations, ReplacementPolicyAnnotation)
	if err != nil {
		return Manifest{}, err
	}
	m.DeletionPolicy, m.ReplacementPolicy = DeletionPolicy(deletion), ReplacementPolicy(replacement)
	switch spec := top["spec"].(type) {
	case nil:
		m.Spec = map[string]any{}
	case map[string]any:
		m.Spec = spec
	default:
		return Manifest{}, errors.New("spec must be a mapping")
	}
	if _, err := m.TypeName(); err != nil {
		return Manifest{}, err
	}
	if b, ok := m.Spec[schema.BindingsField]; ok {
		delete(m.Spec, schema.BindingsField)
		if m.Bindings, err = parseBindings(b, m.APIVersion); err != nil {
			return Manifest{}, err
		}
	}
	return m, nil
}

// stringMap reads a mapping of strings to strings, or nothing.
func stringMap(data any, at string) (map[string]string, error) {
	if data == nil {
		return nil, nil
	}
	in, ok := data.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a mapping", at)
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s[%q] must be a string; quote it", at, k)
		}
		out[k] = s
	}
	return out, nil
}

// checkAnnotations rejects annotations in fleetrd's domain that fleetrd
// doesn't read, which are likely typos.
func checkAnnotations(annotations map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(annotations)) {
		if _, known := policies[k]; strings.HasPrefix(k, "fleetrd.com/") && !known {
			return fmt.Errorf("metadata.annotations: unknown annotation %q; fleetrd reads %s",
				k, strings.Join(slices.Sorted(maps.Keys(policies)), " and "))
		}
	}
	return nil
}

// policy returns the value of the policy annotation key, or its default.
func policy(annotations map[string]string, key string) (string, error) {
	p := policies[key]
	v, ok := annotations[key]
	if !ok {
		return p.values[0], nil
	}
	if !slices.Contains(p.values, v) {
		return "", fmt.Errorf("metadata.annotations[%q]: %q isn't a %s; use %s",
			key, v, p.what, strings.Join(p.values, " or "))
	}
	return v, nil
}

func parseBindings(data any, apiVersion string) ([]Binding, error) {
	list, ok := data.([]any)
	if !ok {
		return nil, fmt.Errorf("spec.%s must be a list", schema.BindingsField)
	}
	out := make([]Binding, 0, len(list))
	for i, item := range list {
		at := fmt.Sprintf("spec.%s[%d]", schema.BindingsField, i)
		fields, err := stringFields(item, at, []string{"field"}, nil, "from")
		if err != nil {
			return nil, err
		}
		from, err := stringFields(item.(map[string]any)["from"], at+".from", []string{"kind", "name", "field"}, []string{"apiVersion"}, "")
		if err != nil {
			return nil, err
		}
		b := Binding{Field: fields["field"], From: Ref{
			APIVersion: cmp.Or(from["apiVersion"], apiVersion),
			Kind:       from["kind"],
			Name:       from["name"],
			Field:      from["field"],
		}}
		if _, err := b.From.TypeName(); err != nil {
			return nil, fmt.Errorf("%s.from: %w", at, err)
		}
		if !namePattern.MatchString(b.From.Name) || len(b.From.Name) > 253 {
			return nil, fmt.Errorf("%s.from.name %q must be a DNS subdomain name: lowercase letters, digits, '-' and '.'", at, b.From.Name)
		}
		out = append(out, b)
	}
	return out, nil
}

// stringFields reads a mapping whose fields are the required and optional
// strings named, plus at most one nested mapping, nested, which the caller
// reads itself.
func stringFields(data any, at string, required, optional []string, nested string) (map[string]string, error) {
	m, ok := data.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a mapping", at)
	}
	out := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		switch {
		case k == nested && nested != "":
			continue
		case !slices.Contains(required, k) && !slices.Contains(optional, k):
			all := append(slices.Clone(required), optional...)
			if nested != "" {
				all = append(all, nested)
			}
			slices.Sort(all)
			return nil, fmt.Errorf("%s: unknown field %q; it has %s", at, k, strings.Join(all, ", "))
		}
		s, ok := m[k].(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("%s.%s must be a non-empty string", at, k)
		}
		out[k] = s
	}
	for _, k := range required {
		if _, ok := out[k]; !ok {
			return nil, fmt.Errorf("%s.%s is required", at, k)
		}
	}
	if _, ok := m[nested]; nested != "" && !ok {
		return nil, fmt.Errorf("%s.%s is required", at, nested)
	}
	return out, nil
}

// Limits that keep a hostile file, such as a YAML alias bomb, from using
// unbounded memory.
const (
	maxNodes = 1_000_000
	maxDepth = 100
)

var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

type converter struct{ nodes int }

// native converts a YAML node to plain Go data. Numbers become json.Number
// holding the exact text when it is a JSON-style decimal, so that 0.1 stays
// 0.1 rather than the nearest float.
func (c *converter) native(n *yaml.Node, depth int) (any, error) {
	c.nodes++
	if c.nodes > maxNodes {
		return nil, fmt.Errorf("more than %d YAML nodes, after expanding aliases", maxNodes)
	}
	if depth > maxDepth {
		return nil, fmt.Errorf("line %d: nested deeper than %d levels", n.Line, maxDepth)
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return c.native(n.Content[0], depth)
	case yaml.AliasNode:
		return c.native(n.Alias, depth+1)
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, e := range n.Content {
			v, err := c.native(e, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.ShortTag() == "!!merge" {
				return nil, fmt.Errorf("line %d: mapping keys must be plain scalars", k.Line)
			}
			if _, dup := out[k.Value]; dup {
				return nil, fmt.Errorf("line %d: duplicate key %q", k.Line, k.Value)
			}
			v, err := c.native(n.Content[i+1], depth+1)
			if err != nil {
				return nil, err
			}
			out[k.Value] = v
		}
		return out, nil
	case yaml.ScalarNode:
		return scalar(n)
	}
	return nil, fmt.Errorf("line %d: unsupported YAML node", n.Line)
}

func scalar(n *yaml.Node) (any, error) {
	switch tag := n.ShortTag(); tag {
	case "!!null":
		return nil, nil
	case "!!str", "!!timestamp":
		return n.Value, nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			return nil, fmt.Errorf("line %d: %w", n.Line, err)
		}
		return b, nil
	case "!!int", "!!float":
		if jsonNumber.MatchString(n.Value) {
			return json.Number(n.Value), nil
		}
		// Other spellings, such as 0x1F or 1_000, go through the YAML
		// library's own parsing.
		if tag == "!!int" {
			var i int64
			if err := n.Decode(&i); err == nil {
				return json.Number(strconv.FormatInt(i, 10)), nil
			}
			var u uint64
			if err := n.Decode(&u); err == nil {
				return json.Number(strconv.FormatUint(u, 10)), nil
			}
			return nil, fmt.Errorf("line %d: integer %s is out of range", n.Line, n.Value)
		}
		var f float64
		if err := n.Decode(&f); err != nil {
			return nil, fmt.Errorf("line %d: %w", n.Line, err)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("line %d: %s is not a finite number", n.Line, n.Value)
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	}
	return nil, fmt.Errorf("line %d: unsupported YAML tag %s", n.Line, n.ShortTag())
}
