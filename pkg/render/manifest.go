// Package render turns files people write into resource manifests. For now
// it reads plain YAML; Kustomize and Helm come later.
package render

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	// strings, bools, nil and json.Number for exact numbers.
	Spec map[string]any

	// Source is where the manifest starts, as file:line.
	Source string
}

// TypeName returns the resource type, such as Thing.mock, from the
// manifest's API group and kind.
func (m Manifest) TypeName() (string, error) {
	group, version, ok := strings.Cut(m.APIVersion, "/")
	if !ok || version != v1alpha1.Version {
		return "", fmt.Errorf("apiVersion %q must be <group>.%s/%s", m.APIVersion, v1alpha1.Domain, v1alpha1.Version)
	}
	rel, ok := strings.CutSuffix(group, "."+v1alpha1.Domain)
	if !ok || rel == "" {
		return "", fmt.Errorf("apiVersion %q is not a fleetrd resource group: it must end in .%s", m.APIVersion, v1alpha1.Domain)
	}
	name := m.Kind + "." + rel
	if err := schema.ValidateTypeName(name); err != nil {
		return "", fmt.Errorf("kind %q in group %q: %w", m.Kind, group, err)
	}
	return name, nil
}

// Address names the manifest's resource, such as Thing.mock/example.
func (m Manifest) Address() string {
	t, err := m.TypeName()
	if err != nil {
		t = m.Kind
	}
	return t + "/" + m.Name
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
	return m, nil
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
