package render

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const thing = `
apiVersion: mock.fleetrd.com/v1alpha1
kind: Thing
metadata:
  name: example
spec:
  name: example-thing
  size: 0.1
  big: 123456789012345678901234567890
  hex: 0x1F
  tags: &tags
    env: dev
  copy: *tags
  empty: null
---
# an empty document is skipped
---
apiVersion: s3.aws.fleetrd.com/v1alpha1
kind: Bucket
metadata:
  name: logs
`

func TestParse(t *testing.T) {
	ms, err := Parse(strings.NewReader(thing), "things.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 {
		t.Fatalf("got %d manifests", len(ms))
	}
	m := ms[0]
	if m.Address() != "Thing.mock/example" || m.Source != "things.yaml:2" {
		t.Errorf("address %s at %s", m.Address(), m.Source)
	}
	for k, want := range map[string]any{
		"size": json.Number("0.1"),
		"big":  json.Number("123456789012345678901234567890"),
		"hex":  json.Number("31"),
		"name": "example-thing",
	} {
		if got := m.Spec[k]; got != want {
			t.Errorf("spec.%s = %#v, want %#v", k, got, want)
		}
	}
	if m.Spec["copy"].(map[string]any)["env"] != "dev" {
		t.Error("alias not expanded")
	}
	if typ, _ := ms[1].TypeName(); typ != "Bucket.s3.aws" {
		t.Errorf("type = %s", typ)
	}
}

func TestParseErrors(t *testing.T) {
	head := "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\n"
	tests := map[string]string{
		"not fleetrd":    "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: a}\n",
		"old domain":     "apiVersion: mock.fleetrd.dev/v1alpha1\nkind: Thing\nmetadata: {name: a}\n",
		"wrong version":  "apiVersion: mock.fleetrd.com/v1\nkind: Thing\nmetadata: {name: a}\n",
		"lowercase kind": "apiVersion: mock.fleetrd.com/v1alpha1\nkind: thing\nmetadata: {name: a}\n",
		"no name":        head + "metadata: {}\n",
		"bad name":       head + "metadata: {name: Bad_Name}\n",
		"extra field":    head + "metadata: {name: a}\nstatus: {}\n",
		"spec list":      head + "metadata: {name: a}\nspec: [1]\n",
		"duplicate key":  head + "metadata: {name: a}\nspec: {a: 1, a: 2}\n",
		"infinity":       head + "metadata: {name: a}\nspec: {a: .inf}\n",
		"binary":         head + "metadata: {name: a}\nspec: {a: !!binary aGk=}\n",
		"not a mapping":  "- a\n",
		"alias bomb": "a: &a [x,x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]\nc: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]\n" +
			"d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]\ne: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]\nf: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e,*e]\n" +
			"g: [*f,*f,*f,*f,*f,*f,*f,*f,*f,*f]\n",
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(strings.NewReader(in), "x.yaml"); err == nil {
				t.Error("parsed")
			}
		})
	}
}

func TestLoadDirectory(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	doc := func(name string) string {
		return "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\nmetadata: {name: " + name + "}\n"
	}
	write("b.yaml", doc("b"))
	write("a.yml", doc("a"))
	write("notes.txt", "ignored")
	ms, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Name != "a" || ms[1].Name != "b" {
		t.Errorf("loaded %v", ms)
	}
	write("c.yaml", doc("a"))
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Errorf("duplicate address: %v", err)
	}
}

func TestParseBindings(t *testing.T) {
	in := `apiVersion: mock.fleetrd.com/v1alpha1
kind: Thing
metadata: {name: app}
spec:
  name: app
  bindings:
    - field: tags.parent
      from: {kind: Thing, name: base, field: id}
    - field: zone
      from: {apiVersion: net.other.fleetrd.com/v1alpha1, kind: Subnet, name: a.b, field: zone}
`
	ms, err := Parse(strings.NewReader(in), "x.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := ms[0]
	if _, ok := m.Spec["bindings"]; ok || m.Spec["name"] != "app" {
		t.Errorf("Spec = %v; want bindings taken out of it", m.Spec)
	}
	want := []Binding{
		{Field: "tags.parent", From: Ref{APIVersion: "mock.fleetrd.com/v1alpha1", Kind: "Thing", Name: "base", Field: "id"}},
		{Field: "zone", From: Ref{APIVersion: "net.other.fleetrd.com/v1alpha1", Kind: "Subnet", Name: "a.b", Field: "zone"}},
	}
	if diff := cmp.Diff(want, m.Bindings); diff != "" {
		t.Errorf("Bindings (-want +got):\n%s", diff)
	}
	if got := m.Bindings[1].From.Address(); got != "Subnet.net.other/a.b" {
		t.Errorf("Address = %q", got)
	}
}

func TestParseBindingErrors(t *testing.T) {
	head := "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\nmetadata: {name: a}\nspec:\n  bindings: "
	for in, want := range map[string]string{
		"{}":  "spec.bindings must be a list",
		"[x]": "spec.bindings[0] must be a mapping",
		"[{from: {kind: Thing, name: b, field: id}}]": "spec.bindings[0].field is required",
		"[{field: x}]":          "spec.bindings[0].from is required",
		"[{field: x, from: y}]": "spec.bindings[0].from must be a mapping",
		"[{field: x, to: y, from: {kind: Thing, name: b, field: id}}]":        `spec.bindings[0]: unknown field "to"; it has field, from`,
		"[{field: 3, from: {kind: Thing, name: b, field: id}}]":               "spec.bindings[0].field must be a non-empty string",
		"[{field: x, from: {kind: Thing, name: b}}]":                          "spec.bindings[0].from.field is required",
		"[{field: x, from: {kind: Thing, name: b, field: id, ns: c}}]":        `spec.bindings[0].from: unknown field "ns"; it has apiVersion, field, kind, name`,
		"[{field: x, from: {kind: thing, name: b, field: id}}]":               `spec.bindings[0].from: kind "thing"`,
		"[{field: x, from: {kind: Thing, name: B_, field: id}}]":              `spec.bindings[0].from.name "B_" must be a DNS subdomain name`,
		"[{field: x, from: {apiVersion: v1, kind: Pod, name: b, field: id}}]": `spec.bindings[0].from: apiVersion "v1" must be`,
	} {
		_, err := Parse(strings.NewReader(head+in+"\n"), "x.yaml")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error containing %q", in, err, want)
		}
	}
}

func TestDeletionPolicy(t *testing.T) {
	head := "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\n"
	for meta, want := range map[string]DeletionPolicy{
		"{name: a}": DeletionPolicyDelete,
		"{name: a, labels: {team: core}, annotations: {note: hi}}":                     DeletionPolicyDelete,
		"{name: a, annotations: {fleetrd.com/deletion-policy: Delete}}":                DeletionPolicyDelete,
		"{name: a, annotations: {fleetrd.com/deletion-policy: Retain, other.io/x: y}}": DeletionPolicyRetain,
	} {
		ms, err := Parse(strings.NewReader(head+"metadata: "+meta+"\n"), "x.yaml")
		if err != nil {
			t.Errorf("%s: %v", meta, err)
			continue
		}
		if got := ms[0].DeletionPolicy; got != want {
			t.Errorf("%s: deletion policy %q, want %q", meta, got, want)
		}
	}

	for meta, want := range map[string]string{
		"{name: a, annotations: [x]}":                                   "metadata.annotations must be a mapping",
		"{name: a, labels: x}":                                          "metadata.labels must be a mapping",
		"{name: a, annotations: {fleetrd.com/deletion-policy: true}}":   `metadata.annotations["fleetrd.com/deletion-policy"] must be a string; quote it`,
		"{name: a, annotations: {fleetrd.com/deletion-policy: retain}}": `metadata.annotations["fleetrd.com/deletion-policy"]: "retain" isn't a deletion policy; use Delete or Retain`,
		"{name: a, annotations: {fleetrd.com/deletion-polcy: Retain}}":  `metadata.annotations: unknown annotation "fleetrd.com/deletion-polcy"; fleetrd reads fleetrd.com/deletion-policy and fleetrd.com/replacement-policy`,
	} {
		_, err := Parse(strings.NewReader(head+"metadata: "+meta+"\n"), "x.yaml")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error containing %q", meta, err, want)
		}
	}
}

func TestReplacementPolicy(t *testing.T) {
	head := "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\n"
	for meta, want := range map[string]ReplacementPolicy{
		"{name: a}": ReplacementPolicyDeleteBeforeCreate,
		"{name: a, annotations: {fleetrd.com/replacement-policy: DeleteBeforeCreate}}": ReplacementPolicyDeleteBeforeCreate,
		"{name: a, annotations: {fleetrd.com/replacement-policy: CreateBeforeDelete}}": ReplacementPolicyCreateBeforeDelete,
	} {
		ms, err := Parse(strings.NewReader(head+"metadata: "+meta+"\n"), "x.yaml")
		if err != nil {
			t.Errorf("%s: %v", meta, err)
			continue
		}
		if got := ms[0].ReplacementPolicy; got != want {
			t.Errorf("%s: replacement policy %q, want %q", meta, got, want)
		}
	}

	_, err := Parse(strings.NewReader(head+"metadata: {name: a, annotations: {fleetrd.com/replacement-policy: CreateFirst}}\n"), "x.yaml")
	want := `metadata.annotations["fleetrd.com/replacement-policy"]: "CreateFirst" isn't a replacement policy; use DeleteBeforeCreate or CreateBeforeDelete`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%v, want an error containing %q", err, want)
	}
}
