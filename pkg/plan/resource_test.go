package plan

import (
	"fmt"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/internal/golden"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// thingSchema exercises every rule the generic planner implements.
var thingSchema = &schema.Schema{
	Version: 1,
	Attributes: map[string]*schema.Attribute{
		"id":       {Type: value.String, Computed: true},
		"name":     {Type: value.String, Required: true, CreateOnly: true},
		"size":     {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
		"tags":     {Type: value.Map(value.String), Optional: true},
		"zone":     {Type: value.String, Optional: true, Computed: true},
		"password": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
		"policy":   {Type: value.String, Optional: true, Normalizer: schema.JSON},
	},
}

// obj builds an object of thingSchema's type: attributes not given are null.
func obj(attrs map[string]value.Value) value.Value {
	full := map[string]value.Value{}
	for name, a := range thingSchema.Attributes {
		full[name] = value.NullVal(a.Type)
		if v, ok := attrs[name]; ok {
			full[name] = v
		}
	}
	return value.ObjectVal(full)
}

func str(s string) value.Value { return value.StringVal(s) }

func tags(kv ...string) value.Value {
	m := map[string]value.Value{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = str(kv[i+1])
	}
	return value.MapVal(value.String, m)
}

// live is the state of an existing thing.
var live = obj(map[string]value.Value{
	"id":     str("thing-1"),
	"name":   str("alpha"),
	"size":   value.NumberIntVal(2),
	"tags":   tags("env", "dev"),
	"zone":   str("zone-b"),
	"policy": str(`{"Statement":[{"Effect":"Allow"}],"Version":"2012-10-17"}`),
})

// config matches live.
var config = map[string]value.Value{
	"name":   str("alpha"),
	"size":   value.NumberIntVal(2),
	"tags":   tags("env", "dev"),
	"policy": str(`{"Statement":[{"Effect":"Allow"}],"Version":"2012-10-17"}`),
}

func with(base map[string]value.Value, changes map[string]value.Value) value.Value {
	m := map[string]value.Value{}
	for k, v := range base {
		m[k] = v
	}
	for k, v := range changes {
		m[k] = v
	}
	return obj(m)
}

var salt = []byte("test-salt")

func TestPlanResourceGolden(t *testing.T) {
	passwordApplied := RecordWriteOnly(thingSchema, obj(map[string]value.Value{"password": str("hunter2")}), salt)
	null := value.NullVal(thingSchema.Type())

	tests := []struct {
		name      string
		observed  value.Value
		desired   value.Value
		writeOnly WriteOnlyDigests
	}{
		{name: "create-minimal", observed: null, desired: obj(map[string]value.Value{"name": str("alpha")})},
		{name: "create-full", observed: null, desired: with(config, map[string]value.Value{"zone": str("zone-a"), "password": str("hunter2")})},
		{name: "noop", observed: live, desired: obj(config)},
		{name: "update-tags-and-size", observed: live, desired: with(config, map[string]value.Value{"size": value.NumberIntVal(3), "tags": tags("env", "prod", "team", "infra")})},
		{name: "update-default-restores-size", observed: live, desired: with(config, map[string]value.Value{"size": value.NullVal(value.Number)})},
		{name: "replace-name", observed: live, desired: with(config, map[string]value.Value{"name": str("beta")})},
		{name: "replace-unknown-name", observed: live, desired: with(config, map[string]value.Value{"name": value.UnknownVal(value.String)})},
		{name: "update-unknown-tags", observed: live, desired: with(config, map[string]value.Value{"tags": value.UnknownVal(value.Map(value.String))})},
		{name: "noop-reformatted-policy", observed: live, desired: with(config, map[string]value.Value{"policy": str("{\n  \"Version\": \"2012-10-17\",\n  \"Statement\": [{\"Effect\": \"Allow\"}]\n}")})},
		{name: "update-policy", observed: live, desired: with(config, map[string]value.Value{"policy": str(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny"}]}`)})},
		{name: "noop-zone-left-to-provider", observed: live, desired: with(config, map[string]value.Value{"zone": value.NullVal(value.String)})},
		{name: "update-zone-set", observed: live, desired: with(config, map[string]value.Value{"zone": str("zone-c")})},
		{name: "noop-password-unchanged", observed: live, desired: with(config, map[string]value.Value{"password": str("hunter2")}), writeOnly: passwordApplied},
		{name: "update-password-changed", observed: live, desired: with(config, map[string]value.Value{"password": str("correct horse")}), writeOnly: passwordApplied},
		{name: "update-password-removed", observed: live, desired: obj(config), writeOnly: passwordApplied},
		{name: "delete", observed: live, desired: null},
		{name: "noop-absent", observed: null, desired: null},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := PlanResource(ResourceInput{
				Schema:    thingSchema,
				Observed:  tt.observed,
				Desired:   tt.desired,
				WriteOnly: tt.writeOnly,
			})
			if err != nil {
				t.Fatal(err)
			}
			golden.Check(t, tt.name, describe(p))
		})
	}
}

// describe formats a plan one attribute per line, for golden files.
func describe(p *ResourcePlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "action: %s\n", p.Action)
	if len(p.RequiresReplace) > 0 {
		var paths []string
		for _, path := range p.RequiresReplace {
			paths = append(paths, path.String())
		}
		fmt.Fprintf(&b, "requires replace: %s\n", strings.Join(paths, ", "))
	}
	if len(p.WriteOnlyChanged) > 0 {
		fmt.Fprintf(&b, "write-only changes: %s\n", strings.Join(p.WriteOnlyChanged, ", "))
	}
	if p.Planned.IsNull() {
		b.WriteString("planned: null\n")
		return b.String()
	}
	b.WriteString("planned:\n")
	for _, name := range p.Planned.Type().AttrNames() {
		fmt.Fprintf(&b, "  %s: %s\n", name, p.Planned.Attr(name))
	}
	return b.String()
}

func TestPlanResourceErrors(t *testing.T) {
	null := value.NullVal(thingSchema.Type())
	tests := []struct {
		name     string
		observed value.Value
		desired  value.Value
		want     string
	}{
		{"missing required", null, obj(nil), "name: is required"},
		{"computed configured", null, obj(map[string]value.Value{"name": str("a"), "id": str("x")}), "id: is set by the provider"},
		{"wrong type", null, value.StringVal("x"), "doesn't fit the schema type"},
		{"unknown observed", value.UnknownVal(thingSchema.Type()), obj(config), "wholly known"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := PlanResource(ResourceInput{Schema: thingSchema, Observed: tt.observed, Desired: tt.desired})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestPlanIsDeterministic(t *testing.T) {
	in := ResourceInput{Schema: thingSchema, Observed: live, Desired: with(config, map[string]value.Value{"name": str("beta"), "tags": tags("a", "1", "b", "2")})}
	first, err := PlanResource(in)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := value.Marshal(first.Planned, thingSchema.Type())
	for range 50 {
		p, err := PlanResource(in)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := value.Marshal(p.Planned, thingSchema.Type())
		if string(got) != string(want) || describe(p) != describe(first) {
			t.Fatal("planning the same input twice gave different plans")
		}
	}
}

func TestWriteOnlyDigests(t *testing.T) {
	cfg := obj(map[string]value.Value{"password": str("hunter2")})
	w := RecordWriteOnly(thingSchema, cfg, salt)
	if w.Changed("password", str("hunter2")) || !w.Changed("password", str("hunter3")) {
		t.Error("digest comparison")
	}
	if !w.Changed("password", value.NullVal(value.String)) {
		t.Error("clearing a write-only value isn't a change")
	}
	other := RecordWriteOnly(thingSchema, cfg, []byte("other-salt"))
	if string(other.Digests["password"]) == string(w.Digests["password"]) {
		t.Error("digest doesn't depend on the salt")
	}
	if (WriteOnlyDigests{}).Changed("password", value.NullVal(value.String)) {
		t.Error("never-set value reported as changed")
	}
}
