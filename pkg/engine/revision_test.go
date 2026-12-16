package engine_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/render"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

var schemas = map[string]*schema.Schema{
	"Role.iam.test": {Attributes: map[string]*schema.Attribute{
		"name":    {Type: value.String, Required: true, CreateOnly: true},
		"arn":     {Type: value.String, Computed: true},
		"token":   {Type: value.String, Computed: true, Sensitive: true},
		"secret":  {Type: value.String, Optional: true, WriteOnly: true},
		"maxSecs": {Type: value.Number, Optional: true},
	}},
	"Policy.iam.test": {Attributes: map[string]*schema.Attribute{
		"id":      {Type: value.String, Computed: true},
		"roleArn": {Type: value.String, Required: true},
		"tags":    {Type: value.Map(value.String), Optional: true},
		"extra":   {Type: value.Dynamic, Optional: true},
	}},
	"Bucket.s3.other": {Attributes: map[string]*schema.Attribute{
		"name":  {Type: value.String, Required: true},
		"owner": {Type: value.String, Optional: true},
	}},
}

func schemaOf(typeName string) (*schema.Schema, error) {
	if s, ok := schemas[typeName]; ok {
		return s, nil
	}
	return nil, fmt.Errorf("no provider serves %s", typeName)
}

func manifests(t *testing.T, yaml string) []render.Manifest {
	t.Helper()
	ms, err := render.Parse(strings.NewReader(yaml), "stack.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func role(name string) string {
	return fmt.Sprintf(`---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: %s}
spec: {name: %s}
`, name, name)
}

func TestNewRevision(t *testing.T) {
	ms := manifests(t, role("app")+`---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: read}
spec:
  tags: {team: core}
  bindings:
    - field: roleArn
      from: {kind: Role, name: app, field: arn}
    - field: tags.roleName
      from: {kind: Role, name: app, field: name}
    - field: extra
      from: {kind: Role, name: app, field: token}
---
apiVersion: s3.other.fleetrd.com/v1alpha1
kind: Bucket
metadata: {name: logs}
spec:
  name: logs
  bindings:
    - field: owner
      from: {apiVersion: iam.test.fleetrd.com/v1alpha1, kind: Role, name: app, field: arn}
`)
	rev, err := engine.NewRevision(ms, schemaOf)
	if err != nil {
		t.Fatal(err)
	}

	order, _ := rev.Graph.Order()
	if want := []string{"Role.iam.test/app", "Bucket.s3.other/logs", "Policy.iam.test/read"}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
	if got := rev.Graph.DependsOn("Policy.iam.test/read"); !slices.Equal(got, []string{"Role.iam.test/app"}) {
		t.Errorf("policy depends on %v", got)
	}

	p := rev.Resources["Policy.iam.test/read"]
	var bound []string
	for _, b := range p.Bindings {
		bound = append(bound, b.String())
	}
	want := []string{
		"roleArn from Role.iam.test/app arn",
		`tags["roleName"] from Role.iam.test/app name`,
		"extra from Role.iam.test/app token",
	}
	if !slices.Equal(bound, want) {
		t.Errorf("bindings = %q, want %q", bound, want)
	}
	// Bound fields are unknown until planning; the rest come from spec.
	if v := p.Config.Attr("roleArn"); v.IsKnown() || !v.Type().Equal(value.String) {
		t.Errorf("roleArn = %v of type %s, want an unknown string", v, v.Type())
	}
	tags := p.Config.Attr("tags")
	if team, _ := tags.MapIndex("team"); team.AsString() != "core" {
		t.Errorf("tags = %v; the binding lost team", tags)
	}
	if name, _ := tags.MapIndex("roleName"); name.IsKnown() {
		t.Errorf("tags = %v; want roleName unknown", tags)
	}
	if b := rev.Resources["Bucket.s3.other/logs"]; b.Config.Attr("owner").IsKnown() || b.Config.Attr("name").AsString() != "logs" {
		t.Errorf("bucket config = %v", b.Config)
	}
}

func TestBindingErrors(t *testing.T) {
	ms := manifests(t, role("app")+`---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: bad}
spec:
  roleArn: set-directly
  bindings:
    - field: nope
      from: {kind: Role, name: app, field: arn}
    - field: id
      from: {kind: Role, name: app, field: arn}
    - field: roleArn
      from: {kind: Role, name: app, field: arn}
    - field: tags
      from: {kind: Role, name: ghost, field: arn}
    - field: tags.a
      from: {kind: Role, name: app, field: secret}
    - field: tags.b
      from: {kind: Role, name: app, field: maxSecs}
    - field: tags.c
      from: {kind: Role, name: app, field: arn.x}
    - field: tags.d
      from: {kind: Role, name: app, field: name}
    - field: tags
      from: {kind: Role, name: app, field: name}
---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: unbound}
spec: {}
`)
	_, err := engine.NewRevision(ms, schemaOf)
	if err == nil {
		t.Fatal("NewRevision accepted bad bindings")
	}
	// A manifest's position is the line of its --- separator.
	at := "stack.yaml:6: Policy.iam.test/bad: spec.bindings"
	for _, want := range []string{
		at + `[0]: field "nope": the value has no attribute "nope"`,
		at + "[1]: field id is set by the provider, so it can't be bound",
		at + "[2]: field roleArn is set in spec as well; remove one",
		at + "[3]: from: there is no Role.iam.test/ghost in this revision",
		at + "[4]: from.field secret of Role.iam.test/app is write-only: it is never stored, so it can't be bound",
		at + `[5]: field tags["b"] is a string, but maxSecs of Role.iam.test/app is a number`,
		at + `[6]: from.field "arn.x" of Role.iam.test/app: arn is a string, which has no attributes or keys`,
		at + `[8]: field tags overlaps tags["d"], which another binding sets`,
		"stack.yaml:31: Policy.iam.test/unbound: spec.roleArn: is required",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing error %q", want)
		}
	}
	if t.Failed() {
		t.Logf("errors:\n%v", err)
	}
}

func TestRevisionCycles(t *testing.T) {
	policy := func(name, from string) string {
		return fmt.Sprintf(`---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: %s}
spec:
  bindings:
    - field: roleArn
      from: {kind: Policy, name: %s, field: id}
`, name, from)
	}
	for _, tc := range []struct{ yaml, want string }{
		{policy("a", "b") + policy("b", "c") + policy("c", "a"),
			"dependency cycle: Policy.iam.test/a depends on Policy.iam.test/b, which depends on Policy.iam.test/c, which depends on Policy.iam.test/a"},
		{policy("self", "self"), "dependency cycle: Policy.iam.test/self depends on itself"},
	} {
		_, err := engine.NewRevision(manifests(t, tc.yaml), schemaOf)
		var ce *graph.CycleError
		if !errors.As(err, &ce) || err.Error() != tc.want {
			t.Errorf("NewRevision = %v, want %q", err, tc.want)
		}
	}
}

func TestRevisionManifestErrors(t *testing.T) {
	ms := manifests(t, role("app")+role("app")+`---
apiVersion: nope.test.fleetrd.com/v1alpha1
kind: Widget
metadata: {name: w}
spec: {}
---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: typo}
spec: {name: typo, maxSeconds: 3}
`)
	_, err := engine.NewRevision(ms, schemaOf)
	for _, want := range []string{
		"stack.yaml:6: Role.iam.test/app is already defined at stack.yaml:1",
		"stack.yaml:11: Widget.nope.test/w: no provider serves Widget.nope.test",
		`stack.yaml:16: Role.iam.test/typo: spec: unknown attribute "maxSeconds"`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("missing error %q in:\n%v", want, err)
		}
	}
}
