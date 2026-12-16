package wire

import (
	"errors"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

func TestSchemaRoundTrip(t *testing.T) {
	s := &schema.Schema{
		Version:     3,
		Description: "A thing.",
		Attributes: map[string]*schema.Attribute{
			"id":       {Type: value.String, Computed: true},
			"name":     {Type: value.String, Required: true, CreateOnly: true},
			"size":     {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
			"password": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
			"policy":   {Type: value.String, Optional: true, Normalizer: schema.JSON},
			"rules":    {Type: value.List(value.Object(map[string]value.Type{"port": value.Number})), Optional: true},
		},
	}
	ps, err := EncodeSchema(s)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Attributes[0].Name != "id" || ps.Attributes[len(ps.Attributes)-1].Name != "size" {
		t.Error("attributes aren't sorted")
	}
	got, err := DecodeSchema(ps)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != 3 || len(got.Attributes) != len(s.Attributes) {
		t.Fatalf("decoded %+v", got)
	}
	for name, a := range s.Attributes {
		b := got.Attributes[name]
		if !a.Type.Equal(b.Type) || a.Required != b.Required || a.Optional != b.Optional || a.Computed != b.Computed ||
			a.CreateOnly != b.CreateOnly || a.WriteOnly != b.WriteOnly || a.Sensitive != b.Sensitive ||
			a.Default.IsValid() != b.Default.IsValid() || (a.Default.IsValid() && !a.Default.Equal(b.Default)) ||
			(a.Normalizer == nil) != (b.Normalizer == nil) {
			t.Errorf("attribute %s changed in the round trip", name)
		}
	}
	if got.Attributes["policy"].Normalizer != schema.JSON {
		t.Error("built-in normalizer not restored")
	}
}

func TestDecodeSchemaRejects(t *testing.T) {
	for name, ps := range map[string]*pb.Schema{
		"duplicate": {Attributes: []*pb.Attribute{{Name: "a", Type: `"string"`, Optional: true}, {Name: "a", Type: `"string"`, Optional: true}}},
		"bad type":  {Attributes: []*pb.Attribute{{Name: "a", Type: `"str"`, Optional: true}}},
		"invalid":   {Attributes: []*pb.Attribute{{Name: "a", Type: `"string"`}}},
	} {
		if _, err := DecodeSchema(ps); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	s, err := DecodeSchema(&pb.Schema{Attributes: []*pb.Attribute{{Name: "a", Type: `"string"`, Optional: true, Normalizer: "custom"}}})
	if err != nil {
		t.Fatal(err)
	}
	if n := s.Attributes["a"].Normalizer; n == nil || n.Name != "custom" || n.Equivalent(value.StringVal("A"), value.StringVal("a")) {
		t.Error("unknown normalizer must keep its name and compare exactly")
	}
}

func TestPathRoundTrip(t *testing.T) {
	p := value.Path{}.Attr("rules").Index(2).Attr("tags").Key("env")
	got, err := DecodePath(EncodePath(p))
	if err != nil || !got.Equal(p) {
		t.Errorf("round trip of %s gave %s, %v", p, got, err)
	}
	if _, err := DecodePath(&pb.AttributePath{Steps: []*pb.AttributePath_Step{{}}}); err == nil {
		t.Error("empty step decoded")
	}
}

func TestActions(t *testing.T) {
	for _, a := range []plan.Action{plan.ActionNoop, plan.ActionCreate, plan.ActionUpdate, plan.ActionReplace, plan.ActionDelete} {
		got, err := DecodeAction(EncodeAction(a))
		if err != nil || got != a {
			t.Errorf("%s: %v, %v", a, got, err)
		}
	}
	if _, err := DecodeAction(pb.Action_ACTION_UNSPECIFIED); err == nil {
		t.Error("unspecified action decoded")
	}
}

func TestDiagnostics(t *testing.T) {
	err := errors.Join(
		&value.PathError{Path: value.Path{}.Attr("name"), Err: errors.New("is required")},
		errors.New("quota exceeded"),
	)
	ds := ErrorDiagnostics(err)
	if len(ds) != 2 || ds[0].GetAttribute() == nil || ds[1].GetAttribute() != nil {
		t.Fatalf("diagnostics = %v", ds)
	}
	ds = append(ds, &pb.Diagnostic{Severity: pb.Severity_SEVERITY_WARNING, Summary: "deprecated"})
	warnings, got := DecodeDiagnostics(ds)
	if len(warnings) != 1 || warnings[0].Summary != "deprecated" {
		t.Errorf("warnings = %v", warnings)
	}
	if got == nil || !strings.Contains(got.Error(), "name: is required") || !strings.Contains(got.Error(), "quota exceeded") {
		t.Errorf("error = %v", got)
	}
	if _, err := DecodeDiagnostics(nil); err != nil {
		t.Errorf("no diagnostics gave %v", err)
	}
}
