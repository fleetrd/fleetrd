package engine

import (
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

func TestConforms(t *testing.T) {
	str, unknown := value.StringVal, value.UnknownVal(value.String)
	list := func(elems ...value.Value) value.Value { return value.ListVal(value.String, elems...) }
	set := func(elems ...value.Value) value.Value { return value.SetVal(value.String, elems...) }
	strMap := func(kv ...string) value.Value {
		m := map[string]value.Value{}
		for i := 0; i < len(kv); i += 2 {
			if kv[i+1] == "?" {
				m[kv[i]] = unknown
			} else {
				m[kv[i]] = str(kv[i+1])
			}
		}
		return value.MapVal(value.String, m)
	}
	obj := func(a, b value.Value) value.Value { return value.ObjectVal(map[string]value.Value{"a": a, "b": b}) }

	for _, tc := range []struct {
		planned, got value.Value
		want         bool
	}{
		{unknown, str("x"), true},
		{unknown.MarkSensitive(), str("x"), true},
		{str("x"), str("x").MarkSensitive(), true},
		{str("x"), str("y"), false},
		{list(str("a"), unknown), list(str("a"), str("b")), true},
		{list(str("a"), unknown), list(str("z"), str("b")), false},
		{list(str("a"), unknown), list(str("a")), false},
		{list(str("a"), unknown), value.NullVal(value.List(value.String)), false},
		{list(str("a"), unknown), value.UnknownVal(value.List(value.String)), false},
		{strMap("k", "v", "u", "?"), strMap("k", "v", "u", "w"), true},
		{strMap("k", "v", "u", "?"), strMap("k", "x", "u", "w"), false},
		{strMap("k", "v", "u", "?"), strMap("k", "v", "o", "w"), false},
		{obj(str("a"), unknown), obj(str("a"), str("b")), true},
		{obj(str("a"), unknown), obj(str("x"), str("b")), false},
		{set(str("a"), unknown), set(str("a"), str("b")), true},
		{set(str("a"), unknown), set(str("a")), true},
		{set(str("a"), unknown), set(str("a"), str("b"), str("c")), false},
		{list(unknown), value.ListVal(value.Number, value.NumberIntVal(1)), false},
	} {
		if got := conforms(tc.planned, tc.got); got != tc.want {
			t.Errorf("conforms(%v, %v) = %v, want %v", tc.planned, tc.got, got, tc.want)
		}
	}
}

func TestCheckResult(t *testing.T) {
	s := &schema.Schema{Attributes: map[string]*schema.Attribute{
		"id":     {Type: value.String, Computed: true},
		"token":  {Type: value.String, Computed: true, Sensitive: true},
		"secret": {Type: value.String, Optional: true, WriteOnly: true},
	}}
	state := func(id, token, secret value.Value) value.Value {
		return value.ObjectVal(map[string]value.Value{"id": id, "token": token, "secret": secret})
	}
	null := value.NullVal(value.String)
	planned := state(value.UnknownVal(value.String), value.StringVal("t"), null)

	for got, want := range map[*value.Value]string{
		new(state(value.StringVal("1"), value.StringVal("t"), null)):                 "",
		new(state(value.UnknownVal(value.String), value.StringVal("t"), null)):       "the provider's result has unknown values",
		new(state(value.StringVal("1"), value.StringVal("u").MarkSensitive(), null)): "token differs (sensitive)",
		new(state(value.StringVal("1"), value.StringVal("t"), value.StringVal("s"))): "secret is write-only, but the provider stored it",
	} {
		err := checkResult(s, planned, *got)
		switch {
		case want == "" && err != nil:
			t.Errorf("%v: %v", *got, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%v: %v, want %q", *got, err, want)
		}
	}
}
