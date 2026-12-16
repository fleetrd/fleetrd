package value_test

import (
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/value"
)

var pathType = value.Object(map[string]value.Type{
	"name":  value.String,
	"tags":  value.Map(value.String),
	"ports": value.List(value.Number),
	"rules": value.List(value.Object(map[string]value.Type{"port": value.Number, "cidrs": value.Set(value.String)})),
	"extra": value.Dynamic,
	"nested": value.Object(map[string]value.Type{
		"labels": value.Map(value.Map(value.Bool)),
	}),
})

func TestParsePath(t *testing.T) {
	for _, tc := range []struct {
		in, want string // want is the path as String prints it
		ty       value.Type
	}{
		{"name", "name", value.String},
		{"tags.env", `tags["env"]`, value.String},
		{`tags["app.kubernetes.io/name"]`, `tags["app.kubernetes.io/name"]`, value.String},
		{`tags["say \"hi\""]`, `tags["say \"hi\""]`, value.String},
		{`["name"]`, "name", value.String},
		{"ports[2]", "ports[2]", value.Number},
		{"rules[0].port", "rules[0].port", value.Number},
		{"rules[0].cidrs", "rules[0].cidrs", value.Set(value.String)},
		{"nested.labels.a.b", `nested.labels["a"]["b"]`, value.Bool},
		{"extra", "extra", value.Dynamic},
	} {
		p, ty, err := value.ParsePath(tc.in, pathType)
		if err != nil {
			t.Errorf("ParsePath(%q): %v", tc.in, err)
			continue
		}
		if p.String() != tc.want || !ty.Equal(tc.ty) {
			t.Errorf("ParsePath(%q) = %s of type %s, want %s of type %s", tc.in, p, ty, tc.want, tc.ty)
		}
	}
}

func TestParsePathErrors(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "empty path"},
		{"nope", `has no attribute "nope"`},
		{"name.first", "is a string, which has no attributes or keys"},
		{"ports.first", "is a list(number), which has no attributes or keys"},
		{"tags[0]", "is a map(string), not a list"},
		{"ports[-1]", "is not a list index"},
		{"ports[+1]", "is not a list index"},
		{"ports[x]", "is not a list index"},
		{"ports[1", "missing ]"},
		{`tags["env]`, "unterminated string"},
		{`tags["env"`, "missing ]"},
		{"rules[0].cidrs[0]", "is a set, whose elements can't be addressed"},
		{"rules[0].cidrs.x", "is a set, whose elements can't be addressed"},
		{"extra.x", "can hold any type"},
		{"tags.", `"" is not a name`},
		{"tags..env", `"" is not a name`},
		{"tags.a b", `"a b" is not a name; quote it`},
		{"name[0]", "is a string, not a list"},
		{"tags[\"a\"]x", "expected . or [ after"},
	} {
		_, _, err := value.ParsePath(tc.in, pathType)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParsePath(%q) = %v, want an error containing %q", tc.in, err, tc.want)
		}
	}
}

func FuzzParsePath(f *testing.F) {
	for _, s := range []string{"name", "tags.env", `tags["a.b"]`, "rules[0].port", `nested.labels["x"].y`, "ports[10]"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		p, ty, err := value.ParsePath(s, pathType)
		if err != nil {
			return
		}
		// Whatever parses prints in a form that parses back to the same
		// path, and the type matches what the path addresses.
		again, ty2, err := value.ParsePath(p.String(), pathType)
		if err != nil || !again.Equal(p) || !ty2.Equal(ty) {
			t.Fatalf("%q parsed to %s, which parses back to %s, %v", s, p, again, err)
		}
	})
}

func obj(attrs map[string]value.Value) value.Value { return value.ObjectVal(attrs) }

func TestPathSet(t *testing.T) {
	null := value.NullVal(pathType)
	set := func(v value.Value, path string, x value.Value) value.Value {
		t.Helper()
		p, _, err := value.ParsePath(path, pathType)
		if err != nil {
			t.Fatal(err)
		}
		out, err := p.Set(v, x)
		if err != nil {
			t.Fatalf("Set %s: %v", path, err)
		}
		if !pathType.Accepts(out.Type()) {
			t.Fatalf("Set %s left a %s, which %s doesn't accept", path, out.Type(), pathType)
		}
		// Get marks what it reads from inside a sensitive value, so
		// compare without marks.
		got, err := p.Get(out)
		if err != nil || !got.UnmarkDeep().Equal(x.UnmarkDeep()) {
			t.Fatalf("Set %s, then Get = %v, %v; want %v", path, got, err, x)
		}
		return out
	}

	// Null objects and maps along the way are filled in.
	v := set(null, "nested.labels.a.b", value.BoolVal(true))
	if got := v.Attr("name"); !got.IsNull() || !got.Type().Equal(value.String) {
		t.Errorf("other attributes: name = %v of type %s, want a null string", got, got.Type())
	}
	// Setting a key keeps the other keys.
	v = set(v, "tags.env", value.StringVal("dev"))
	v = set(v, "tags.team", value.UnknownVal(value.String))
	if tags := v.Attr("tags"); tags.Len() != 2 {
		t.Errorf("tags = %v, want two keys", tags)
	}
	// An unset dynamic attribute takes any type.
	v = set(v, "extra", value.NumberIntVal(3))

	// An existing list element can be replaced; a missing one can't.
	v = set(v, "ports", value.ListVal(value.Number, value.NumberIntVal(80), value.NumberIntVal(443)))
	v = set(v, "ports[1]", value.NumberIntVal(8443))
	if got := v.Attr("ports").Elements()[0]; !got.Equal(value.NumberIntVal(80)) {
		t.Errorf("ports[0] = %v, want 80", got)
	}

	// Sensitive marks along the way stay.
	secretTags := value.MapVal(value.String, map[string]value.Value{"a": value.StringVal("x")}).MarkSensitive()
	v = set(v, "tags", secretTags)
	v = set(v, "tags.b", value.StringVal("y"))
	if !v.Attr("tags").IsSensitive() {
		t.Error("setting a key dropped the map's sensitive mark")
	}

	for _, tc := range []struct {
		v    value.Value
		path string
		x    value.Value
		want string
	}{
		{null, "ports[0]", value.NumberIntVal(1), "has no index 0"},
		{v, "ports[2]", value.NumberIntVal(1), "has no index 2"},
		{v, "name", value.NumberIntVal(1), "is a string, which a number doesn't fit"},
		{value.UnknownVal(pathType), "name", value.StringVal("a"), "the value is unknown"},
		{obj(map[string]value.Value{"tags": value.UnknownVal(value.Map(value.String))}), "tags.a", value.StringVal("a"), "tags is unknown"},
	} {
		p, _, err := value.ParsePath(tc.path, pathType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Set(tc.v, tc.x); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Set %s = %v: %v, want an error containing %q", tc.path, tc.x, err, tc.want)
		}
	}
}
