package diff

import (
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/internal/golden"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/value"
)

var thingType = value.Object(map[string]value.Type{
	"id":       value.String,
	"name":     value.String,
	"size":     value.Number,
	"tags":     value.Map(value.String),
	"ports":    value.Set(value.Number),
	"password": value.String,
	"token":    value.String,
	"policy":   value.String,
	"network":  value.Object(map[string]value.Type{"cidr": value.String, "public": value.Bool}),
})

func thing(attrs map[string]value.Value) value.Value {
	full := map[string]value.Value{}
	for _, name := range thingType.AttrNames() {
		at, _ := thingType.AttrType(name)
		full[name] = value.NullVal(at)
		if v, ok := attrs[name]; ok {
			full[name] = v
		}
	}
	return value.ObjectVal(full)
}

func str(s string) value.Value { return value.StringVal(s) }
func num(n int64) value.Value  { return value.NumberIntVal(n) }
func ports(ns ...int64) value.Value {
	var vs []value.Value
	for _, n := range ns {
		vs = append(vs, num(n))
	}
	return value.SetVal(value.Number, vs...)
}

func tags(kv ...string) value.Value {
	m := map[string]value.Value{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = str(kv[i+1])
	}
	return value.MapVal(value.String, m)
}

func network(cidr string, public bool) value.Value {
	return value.ObjectVal(map[string]value.Value{"cidr": str(cidr), "public": value.BoolVal(public)})
}

// with returns v with some attributes changed.
func with(v value.Value, attrs map[string]value.Value) value.Value {
	all := v.AttrsMap()
	for name, a := range attrs {
		all[name] = a
	}
	return value.ObjectVal(all)
}

var live = thing(map[string]value.Value{
	"id":      str("thing-1"),
	"name":    str("alpha"),
	"size":    num(2),
	"tags":    tags("env", "dev", "owner", "platform"),
	"ports":   ports(80, 443),
	"token":   str("abc").MarkSensitive(),
	"network": network("10.0.0.0/16", false),
})

func TestRenderGolden(t *testing.T) {
	null := value.NullVal(thingType)
	tests := []struct {
		name    string
		changes []Change
	}{
		{"create", []Change{{
			Address: "Thing.mock/example", Action: plan.ActionCreate, Before: null,
			After: thing(map[string]value.Value{
				"id":      value.UnknownVal(value.String),
				"name":    str("example"),
				"size":    num(3),
				"tags":    tags("env", "dev", "team", "infra"),
				"ports":   ports(443),
				"token":   str("secret").MarkSensitive(),
				"network": network("10.1.0.0/16", true),
			}),
			WriteOnlyChanged: []string{"password"},
		}}},
		{"update", []Change{{
			Address: "Thing.mock/alpha", Action: plan.ActionUpdate, Before: live,
			After: thing(map[string]value.Value{
				"id":      str("thing-1"),
				"name":    str("alpha"),
				"size":    num(5),
				"tags":    tags("env", "prod", "team", "infra"),
				"ports":   ports(443, 8443),
				"token":   str("rotated").MarkSensitive(),
				"policy":  value.UnknownVal(value.String),
				"network": network("10.0.0.0/16", true),
			}),
			WriteOnlyChanged: []string{"password"},
		}}},
		{"replace", []Change{{
			Address: "Thing.mock/alpha", Action: plan.ActionReplace, Before: live,
			After: thing(map[string]value.Value{
				"id":      value.UnknownVal(value.String),
				"name":    str("beta"),
				"size":    num(2),
				"tags":    tags("env", "dev", "owner", "platform"),
				"ports":   ports(80, 443),
				"token":   str("abc").MarkSensitive(),
				"network": network("10.0.0.0/16", false),
			}),
			RequiresReplace: []value.Path{value.Path{}.Attr("name")},
		}}},
		{"delete", []Change{{Address: "Thing.mock/alpha", Action: plan.ActionDelete, Before: live, After: null}}},
		{"no-changes", []Change{{Address: "Thing.mock/alpha", Action: plan.ActionNoop, Before: live, After: live}}},
		{"mixed", []Change{
			{Address: "Thing.mock/a", Action: plan.ActionNoop, Before: live, After: live},
			{Address: "Thing.mock/b", Action: plan.ActionDelete, Before: live, After: null},
			{Address: "Thing.mock/c", Action: plan.ActionCreate, Before: null, After: thing(map[string]value.Value{"name": str("c")})},
		}},
		{"replace-create-first", []Change{{
			Address: "Thing.mock/alpha", Action: plan.ActionReplace, Before: live,
			After:           with(live, map[string]value.Value{"id": value.UnknownVal(value.String), "name": str("beta")}),
			RequiresReplace: []value.Path{value.Path{}.Attr("name")}, CreateBeforeDelete: true,
		}}},
		{"forget", []Change{
			// Retained, and still there.
			{Address: "Thing.mock/kept", Action: plan.ActionNoop, Forget: true, Before: live, After: null, Recorded: live},
			// Deleted outside fleetrd after its manifest was removed.
			{Address: "Thing.mock/lost", Action: plan.ActionNoop, Forget: true, Before: null, After: null, Recorded: live, Drift: true},
		}},
		{"drift", []Change{
			// Changed outside fleetrd, and changed back.
			{
				Address: "Thing.mock/a", Action: plan.ActionUpdate, Recorded: live,
				Before: with(live, map[string]value.Value{"size": num(7), "tags": tags("env", "dev", "owner", "someone")}),
				After:  live, Drift: true, DriftFields: []string{"size", "tags"},
			},
			// Deleted outside fleetrd, and created again.
			{
				Address: "Thing.mock/b", Action: plan.ActionCreate, Recorded: live, Before: null, Drift: true,
				After: with(live, map[string]value.Value{"id": value.UnknownVal(value.String)}),
			},
			// Unchanged, so not shown.
			{Address: "Thing.mock/c", Action: plan.ActionNoop, Recorded: live, Before: live, After: live},
		}},
		{"drift-only", []Change{{
			Address: "Thing.mock/a", Action: plan.ActionNoop, Recorded: live,
			Before: with(live, map[string]value.Value{"network": network("10.0.0.0/16", true)}),
			After:  with(live, map[string]value.Value{"network": network("10.0.0.0/16", true)}),
			Drift:  true, DriftFields: []string{"network"},
		}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			if err := Render(&b, tt.changes, Options{}); err != nil {
				t.Fatal(err)
			}
			golden.Check(t, tt.name, b.String())
		})
	}
}

func TestRenderNeverShowsSensitiveValues(t *testing.T) {
	after := thing(map[string]value.Value{
		"name":  str("x"),
		"token": str("hunter2").MarkSensitive(),
		"tags":  value.MapVal(value.String, map[string]value.Value{"k": str("hunter2").MarkSensitive()}),
	})
	for _, c := range []Change{
		{Address: "a", Action: plan.ActionCreate, Before: value.NullVal(thingType), After: after},
		{Address: "b", Action: plan.ActionUpdate, Before: live, After: after},
		{Address: "c", Action: plan.ActionDelete, Before: after, After: value.NullVal(thingType)},
		{Address: "d", Action: plan.ActionNoop, Recorded: after, Before: live, After: live, Drift: true, DriftFields: []string{"tags", "token"}},
		{Address: "e", Action: plan.ActionNoop, Recorded: live, Before: after, After: after, Drift: true, DriftFields: []string{"tags", "token"}},
	} {
		var b strings.Builder
		if err := Render(&b, []Change{c}, Options{}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(b.String(), "hunter2") {
			t.Errorf("%s leaks a sensitive value:\n%s", c.Action, b.String())
		}
	}
}

func TestRenderColor(t *testing.T) {
	var b strings.Builder
	c := Change{Address: "Thing.mock/a", Action: plan.ActionDelete, Before: live, After: value.NullVal(thingType)}
	if err := Render(&b, []Change{c}, Options{Color: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "\x1b[31m") {
		t.Error("no color in colored output")
	}
}
