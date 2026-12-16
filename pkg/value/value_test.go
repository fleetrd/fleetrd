package value

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

func TestTypeJSONRoundTrip(t *testing.T) {
	types := []Type{
		String, Number, Bool, Dynamic,
		List(String),
		Set(Number),
		Map(List(Bool)),
		Object(nil),
		Object(map[string]Type{"name": String, "tags": Map(String), "any": Dynamic}),
		List(Object(map[string]Type{"port": Number, "cidrs": Set(String)})),
	}
	for _, ty := range types {
		t.Run(ty.String(), func(t *testing.T) {
			b, err := json.Marshal(ty)
			if err != nil {
				t.Fatal(err)
			}
			var got Type
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatalf("unmarshal %s: %v", b, err)
			}
			if !got.Equal(ty) {
				t.Errorf("round trip of %s gave %s", ty, got)
			}
		})
	}
}

func TestTypeJSONCanonical(t *testing.T) {
	ty := Object(map[string]Type{"b": String, "a": List(Number)})
	b, err := json.Marshal(ty)
	if err != nil {
		t.Fatal(err)
	}
	if want := `["object",{"a":["list","number"],"b":"string"}]`; string(b) != want {
		t.Errorf("got %s, want %s", b, want)
	}
}

func TestParseTypeJSONErrors(t *testing.T) {
	for _, in := range []string{
		``, `"str"`, `["list"]`, `["tuple","string"]`, `["object",[]]`, `["object",null]`, `42`,
		strings.Repeat(`["list",`, 70) + `"string"` + strings.Repeat(`]`, 70),
	} {
		if _, err := ParseTypeJSON([]byte(in)); err == nil {
			t.Errorf("ParseTypeJSON(%.40s) succeeded", in)
		}
	}
}

func TestAccepts(t *testing.T) {
	tests := []struct {
		want, got Type
		ok        bool
	}{
		{String, String, true},
		{String, Number, false},
		{Dynamic, List(String), true},
		{List(Dynamic), List(Number), true},
		{List(String), List(Dynamic), false},
		{Object(map[string]Type{"a": Dynamic}), Object(map[string]Type{"a": Bool}), true},
		{Object(map[string]Type{"a": Dynamic}), Object(map[string]Type{"b": Bool}), false},
		{Map(String), Object(map[string]Type{"a": String}), false},
	}
	for _, tt := range tests {
		if got := tt.want.Accepts(tt.got); got != tt.ok {
			t.Errorf("%s.Accepts(%s) = %v, want %v", tt.want, tt.got, got, tt.ok)
		}
	}
}

func TestNumbers(t *testing.T) {
	tests := []struct{ in, canonical string }{
		{"0", "0"},
		{"-0", "0"},
		{"42", "42"},
		{"-17", "-17"},
		{"0.5", "0.5"},
		{"0.10", "0.1"},
		{"-0.001", "-0.001"},
		{"1e3", "1000"},
		{"1.5E-3", "0.0015"},
		{"123456789012345678901234567890", "123456789012345678901234567890"},
		{"0.0000000000000000000000000001", "0.0000000000000000000000000001"},
	}
	for _, tt := range tests {
		v, err := ParseNumberVal(tt.in)
		if err != nil {
			t.Errorf("ParseNumberVal(%q): %v", tt.in, err)
			continue
		}
		if got := v.NumberString(); got != tt.canonical {
			t.Errorf("ParseNumberVal(%q) = %s, want %s", tt.in, got, tt.canonical)
		}
	}
	for _, in := range []string{"", "01", "1.", ".5", "+1", "1/3", "0x10", "NaN", "Inf", "1e1025", "1e99999999999999999999", "1_000", "10000000000E000001020", "1e-1023"} {
		if _, err := ParseNumberVal(in); err == nil {
			t.Errorf("ParseNumberVal(%q) succeeded", in)
		}
	}
	if got := NumberFloatVal(0.1).NumberString(); got != "0.1" {
		t.Errorf("NumberFloatVal(0.1) = %s", got)
	}
	if !NumberFloatVal(3).Equal(NumberIntVal(3)) {
		t.Error("NumberFloatVal(3) != NumberIntVal(3)")
	}
	if i, ok := MustParseNumberVal("9223372036854775807").AsInt64(); !ok || i != 1<<63-1 {
		t.Errorf("AsInt64 of max int64 = %d, %v", i, ok)
	}
	if _, ok := MustParseNumberVal("9223372036854775808").AsInt64(); ok {
		t.Error("AsInt64 of max int64 + 1 succeeded")
	}
	if _, err := numberFromRat(big.NewRat(1, 3)); err == nil {
		t.Error("numberFromRat(1/3) succeeded")
	}
}

func TestSetVal(t *testing.T) {
	s := SetVal(String, StringVal("b"), StringVal("a"), StringVal("b"))
	if got := s.String(); got != `set["a", "b"]` {
		t.Errorf("got %s", got)
	}
	// Unknown elements are never merged: each may turn out to be different.
	u := SetVal(String, UnknownVal(String), UnknownVal(String), StringVal("a"))
	if u.Len() != 3 {
		t.Errorf("set with two unknowns has %d elements, want 3", u.Len())
	}
	// Marks move from elements to the set.
	m := SetVal(String, StringVal("a").MarkSensitive(), StringVal("a"))
	if !m.IsSensitive() || m.Len() != 1 || m.Elements()[0].IsSensitive() {
		t.Errorf("sensitive element wasn't hoisted: sensitive=%v len=%d", m.IsSensitive(), m.Len())
	}
	if !SetVal(Number, NumberIntVal(2), NumberIntVal(1)).Equal(SetVal(Number, NumberIntVal(1), NumberIntVal(2))) {
		t.Error("set equality depends on order")
	}
}

func TestEqualAndMarks(t *testing.T) {
	obj := ObjectVal(map[string]Value{
		"name":     StringVal("x"),
		"password": StringVal("hunter2").MarkSensitive(),
		"tags":     MapVal(String, map[string]Value{"env": StringVal("dev")}),
	})
	if !obj.ContainsSensitive() || obj.IsSensitive() {
		t.Error("marks on attributes")
	}
	plain := obj.UnmarkDeep()
	if plain.ContainsSensitive() {
		t.Error("UnmarkDeep left a mark")
	}
	if obj.Equal(plain) {
		t.Error("Equal ignores marks")
	}
	if !obj.ContainsSensitive() {
		t.Error("UnmarkDeep changed its receiver")
	}
	if got := obj.String(); strings.Contains(got, "hunter2") {
		t.Errorf("String leaks a sensitive value: %s", got)
	}
	if !UnknownVal(String).Equal(UnknownVal(String)) || UnknownVal(String).Equal(NullVal(String)) {
		t.Error("Equal on unknown and null values")
	}
}

func TestConstructorPanics(t *testing.T) {
	for name, f := range map[string]func(){
		"list element type": func() { ListVal(String, NumberIntVal(1)) },
		"invalid utf8":      func() { StringVal("\xff") },
		"NaN":               func() { NumberFloatVal(nanFloat()) },
		"invalid type":      func() { NullVal(Type{}) },
		"AsString on null":  func() { NullVal(String).AsString() },
		"missing attribute": func() { ObjectVal(nil).Attr("x") },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("didn't panic")
				}
			}()
			f()
		})
	}
}

func nanFloat() float64 {
	zero := 0.0
	return zero / zero
}

func TestPath(t *testing.T) {
	v := ObjectVal(map[string]Value{
		"rules": ListVal(Object(map[string]Type{"port": Number}),
			ObjectVal(map[string]Value{"port": NumberIntVal(443)})),
		"tags":   MapVal(String, map[string]Value{"env": StringVal("dev")}),
		"secret": MapVal(String, map[string]Value{"k": StringVal("v")}).MarkSensitive(),
		"later":  UnknownVal(Object(map[string]Type{"arn": String})),
	})
	tests := []struct {
		path Path
		str  string
		want Value
	}{
		{Path{}.Attr("rules").Index(0).Attr("port"), "rules[0].port", NumberIntVal(443)},
		{Path{}.Attr("tags").Key("env"), `tags["env"]`, StringVal("dev")},
		{Path{}.Attr("secret").Key("k"), `secret["k"]`, StringVal("v").MarkSensitive()},
		{Path{}.Attr("later").Attr("arn"), "later.arn", UnknownVal(String)},
	}
	for _, tt := range tests {
		if got := tt.path.String(); got != tt.str {
			t.Errorf("String() = %s, want %s", got, tt.str)
		}
		got, err := tt.path.Get(v)
		if err != nil {
			t.Errorf("Get(%s): %v", tt.str, err)
			continue
		}
		if !got.Equal(tt.want) {
			t.Errorf("Get(%s) = %v, want %v", tt.str, got, tt.want)
		}
	}
	for _, p := range []Path{
		Path{}.Attr("nope"),
		Path{}.Attr("rules").Index(1),
		Path{}.Attr("tags").Key("nope"),
		Path{}.Attr("tags").Index(0),
	} {
		if _, err := p.Get(v); err == nil {
			t.Errorf("Get(%s) succeeded", p)
		}
	}
	if got := (Path{}.Attr("a b")).String(); got != `["a b"]` {
		t.Errorf("non-identifier attribute formats as %s", got)
	}
}

func TestFromNative(t *testing.T) {
	ty := Object(map[string]Type{
		"name":  String,
		"size":  Number,
		"tags":  Map(String),
		"ports": Set(Number),
		"extra": Dynamic,
	})
	var data map[string]any
	in := `{"name":"x","size":0.1,"tags":{"a":"b"},"ports":[443,80,443],"extra":{"list":[1,"two",true]}}`
	dec := json.NewDecoder(strings.NewReader(in))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		t.Fatal(err)
	}
	v, err := FromNative(data, ty)
	if err != nil {
		t.Fatal(err)
	}
	want := `{extra: {list: [1, "two", true]}, name: "x", ports: set[80, 443], size: 0.1, tags: map{"a": "b"}}`
	if got := v.String(); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if _, err := FromNative(map[string]any{"name": "x"}, ty); err != nil {
		t.Errorf("missing optional attributes: %v", err)
	}
	for _, bad := range []map[string]any{
		{"nope": 1},
		{"size": "1"},
		{"tags": map[string]any{"a": 1}},
		{"ports": []any{1.5, "x"}},
	} {
		if _, err := FromNative(bad, ty); err == nil {
			t.Errorf("FromNative(%v) succeeded", bad)
		}
	}
	_, err = FromNative(map[string]any{"tags": map[string]any{"a": 1}}, ty)
	if want := `tags["a"]: expected a string, got a number`; err == nil || err.Error() != want {
		t.Errorf("error = %v, want %s", err, want)
	}
}
