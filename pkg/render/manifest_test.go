package render

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
