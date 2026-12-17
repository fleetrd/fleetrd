package plan

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/value"
)

var testKey = bytes.Repeat([]byte("k"), MinKeySize)

func redactor(t *testing.T, key []byte) *Redactor {
	t.Helper()
	r, err := NewRedactor(key)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testDocument(t *testing.T) *Plan {
	r := redactor(t, testKey)
	secret := value.StringVal("hunter2").MarkSensitive()
	return &Plan{
		Revision: "hmac-sha256:00",
		Resources: []ResourceChange{
			{
				Address: "Thing.mock/b", Type: "Thing.mock", Action: ActionReplace, CreateBeforeDelete: true,
				Drift: true, DriftFields: []string{"size", "name"},
				Observation: "hmac-sha256:01", DependsOn: []string{"Thing.mock/a"},
				Fields: []FieldChange{
					{Name: "tags", Before: value.MapVal(value.String, map[string]value.Value{"a": value.StringVal("1")}), After: value.UnknownVal(value.Map(value.String))},
					{Name: "name", Before: value.StringVal("old"), After: value.StringVal("new")},
					{Name: "token", Before: r.Value("Thing.mock/b token", secret), After: value.UnknownVal(value.String).MarkSensitive()},
					{Name: "size", Before: value.NumberIntVal(3), After: value.NullVal(value.Number)},
				},
				RequiresReplace:  []string{"name"},
				WriteOnlyChanged: []string{"password"},
			},
			{Address: "Thing.mock/a", Type: "Thing.mock", Action: ActionNoop},
			{Address: "Thing.mock/gone", Type: "Thing.mock", Action: ActionNoop, Forget: true, Drift: true, Observation: "hmac-sha256:02"},
		},
	}
}

func TestDocumentRoundTrip(t *testing.T) {
	p := testDocument(t)
	enc, err := p.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	var got Plan
	if err := got.UnmarshalBinary(enc); err != nil {
		t.Fatal(err)
	}
	again, err := got.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, again) {
		t.Fatal("encoding the decoded plan gave different bytes")
	}
	b := got.Resources[1]
	if b.Address != "Thing.mock/b" || b.Action != ActionReplace || !b.Drift || !slices.Equal(b.DriftFields, []string{"name", "size"}) {
		t.Errorf("decoded %+v", b)
	}
	if f := b.Fields[3]; f.Name != "token" || !f.Before.IsSensitive() || f.After.IsKnown() {
		t.Errorf("decoded token change %v -> %v", f.Before, f.After)
	}
	if f := b.Fields[2]; f.Name != "tags" || f.After.IsKnown() || !f.After.Type().Equal(value.Map(value.String)) {
		t.Errorf("decoded tags change %v -> %v of type %s", f.Before, f.After, f.After.Type())
	}
}

func TestDocumentHashIgnoresOrder(t *testing.T) {
	p := testDocument(t)
	h1, err := p.Hash()
	if err != nil {
		t.Fatal(err)
	}
	q := testDocument(t)
	slices.Reverse(q.Resources) // b is now last
	slices.Reverse(q.Resources[2].Fields)
	slices.Reverse(q.Resources[2].DriftFields)
	h2, err := q.Hash()
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Errorf("reordering changed the hash: %s, %s", h1, h2)
	}
	if !strings.HasPrefix(h1, "sha256:") || len(h1) != len("sha256:")+64 {
		t.Errorf("hash %q", h1)
	}

	q.Resources[2].Fields[0].After = value.StringVal("newer")
	if h3, _ := q.Hash(); h3 == h1 {
		t.Error("changing a value didn't change the hash")
	}
}

func TestDocumentRefusesSecrets(t *testing.T) {
	p := testDocument(t)
	p.Resources[0].Fields[0].After = value.StringVal("hunter2").MarkSensitive()
	if _, err := p.MarshalBinary(); err == nil || !strings.Contains(err.Error(), "wasn't redacted") {
		t.Errorf("MarshalBinary = %v, want a refusal", err)
	}
	p = testDocument(t)
	p.Resources[0].Fields[0].After = value.ListVal(value.String, value.StringVal("hunter2").MarkSensitive())
	if _, err := p.MarshalBinary(); err == nil {
		t.Error("MarshalBinary encoded a secret inside a list")
	}
	p = testDocument(t)
	p.Resources[2].Address = "Thing.mock/a"
	if _, err := p.MarshalBinary(); err == nil || !strings.Contains(err.Error(), "appears twice") {
		t.Errorf("MarshalBinary = %v, want a refusal", err)
	}
}

func TestDocumentDecodeErrors(t *testing.T) {
	for name, enc := range map[string][]byte{
		"garbage": {0xc1},
		"null":    {0xc0},
	} {
		var p Plan
		if err := p.UnmarshalBinary(enc); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	for _, tc := range []struct{ field, val, want string }{
		{"formatVersion", "", "format version 2 isn't supported"},
		{"action", "explode", `unknown action "explode"`},
	} {
		doc := value.ObjectVal(map[string]value.Value{
			"formatVersion": value.NumberIntVal(1),
			"revision":      value.StringVal("r"),
			"resources": value.ListVal(resourceType, value.ObjectVal(map[string]value.Value{
				"address": value.StringVal("Thing.mock/a"), "type": value.StringVal("Thing.mock"),
				"action": value.StringVal("no-op"), "forget": value.BoolVal(false), "createFirst": value.BoolVal(false), "drift": value.BoolVal(false),
				"driftFields": value.NullVal(value.List(value.String)), "observation": value.StringVal(""),
				"dependsOn": value.NullVal(value.List(value.String)), "fields": value.NullVal(value.List(fieldType)),
				"requiresReplace": value.NullVal(value.List(value.String)), "writeOnlyChanged": value.NullVal(value.List(value.String)),
			})),
		})
		attrs := doc.AttrsMap()
		if tc.field == "formatVersion" {
			attrs["formatVersion"] = value.NumberIntVal(2)
		} else {
			r := attrs["resources"].Elements()[0].AttrsMap()
			r["action"] = value.StringVal(tc.val)
			attrs["resources"] = value.ListVal(resourceType, value.ObjectVal(r))
		}
		enc, err := value.Marshal(value.ObjectVal(attrs), documentType)
		if err != nil {
			t.Fatal(err)
		}
		var p Plan
		if err := p.UnmarshalBinary(enc); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("UnmarshalBinary = %v, want %q", err, tc.want)
		}
	}
}

func TestRedactor(t *testing.T) {
	if _, err := NewRedactor([]byte("short")); err == nil {
		t.Error("NewRedactor accepted a short key")
	}
	r := redactor(t, testKey)
	other := redactor(t, bytes.Repeat([]byte("o"), MinKeySize))
	secret := value.StringVal("hunter2")

	d := r.Digest("Thing.mock/a password", secret)
	switch {
	case d != r.Digest("Thing.mock/a password", secret.MarkSensitive()):
		t.Error("the sensitive mark changed the digest")
	case d == r.Digest("Thing.mock/b password", secret):
		t.Error("the same value elsewhere has the same digest")
	case d == other.Digest("Thing.mock/a password", secret):
		t.Error("another key gave the same digest")
	case d == r.Digest("Thing.mock/a password", value.StringVal("hunter3")):
		t.Error("another value gave the same digest")
	case strings.Contains(d, "hunter2"):
		t.Error("the digest holds the secret")
	}

	v := value.ObjectVal(map[string]value.Value{
		"name":    value.StringVal("a"),
		"pin":     value.NumberIntVal(1234).MarkSensitive(),
		"later":   value.UnknownVal(value.String).MarkSensitive(),
		"none":    value.NullVal(value.String).MarkSensitive(),
		"ports":   value.ListVal(value.Number, value.NumberIntVal(80), value.NumberIntVal(443).MarkSensitive()),
		"keys":    value.SetVal(value.String, value.StringVal("k1").MarkSensitive(), value.StringVal("k2")),
		"env":     value.MapVal(value.String, map[string]value.Value{"PASSWORD": secret.MarkSensitive(), "MODE": value.StringVal("prod")}),
		"private": value.ObjectVal(map[string]value.Value{"x": value.StringVal("y")}).MarkSensitive(),
	})
	got := r.Value("Thing.mock/a", v)
	if !redacted(got) {
		t.Errorf("Value left a secret in %v", got.UnmarkDeep())
	}
	enc, err := value.Marshal(got, value.Dynamic)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"hunter2", "k1", "\x04\xd2"} {
		if bytes.Contains(enc, []byte(s)) {
			t.Errorf("the redacted encoding holds %q", s)
		}
	}
	if pin := got.Attr("pin"); pin.Unmark().AsString() != r.Digest("Thing.mock/a pin", value.NumberIntVal(1234)) {
		t.Errorf("pin = %v, want its digest", pin.Unmark())
	}
	if p, _ := got.Attr("env").MapIndex("PASSWORD"); p.Unmark().AsString() != r.Digest(`Thing.mock/a env["PASSWORD"]`, secret) {
		t.Errorf("env.PASSWORD = %v, want its digest", p.Unmark())
	}
	for _, name := range []string{"name", "later", "none"} {
		if !got.Attr(name).Equal(v.Attr(name)) {
			t.Errorf("%s = %v, want it unchanged", name, got.Attr(name))
		}
	}
	if !redactor(t, testKey).Value("Thing.mock/a", v).Equal(got) {
		t.Error("redacting again gave a different value")
	}
}
