package schema

import (
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/value"
)

func testSchema() *Schema {
	return &Schema{
		Version: 1,
		Attributes: map[string]*Attribute{
			"id":       {Type: value.String, Computed: true},
			"name":     {Type: value.String, Required: true, CreateOnly: true},
			"size":     {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
			"zone":     {Type: value.String, Optional: true, Computed: true},
			"password": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
			"policy":   {Type: value.String, Optional: true, Normalizer: JSON},
		},
	}
}

func TestValidateSchema(t *testing.T) {
	if err := testSchema().Validate(); err != nil {
		t.Fatalf("valid schema: %v", err)
	}
	bad := map[string]*Attribute{
		"bothRequiredAndOptional": {Type: value.String, Required: true, Optional: true},
		"neither":                 {Type: value.String},
		"noType":                  {Optional: true},
		"computedWriteOnly":       {Type: value.String, Computed: true, WriteOnly: true},
		"computedCreateOnly":      {Type: value.String, Computed: true, CreateOnly: true},
		"defaultOnRequired":       {Type: value.String, Required: true, Default: value.StringVal("x")},
		"defaultWrongType":        {Type: value.String, Optional: true, Default: value.NumberIntVal(1)},
		"defaultUnknown":          {Type: value.String, Optional: true, Default: value.UnknownVal(value.String)},
		"Bad_Name":                {Type: value.String, Optional: true},
		"badNormalizer":           {Type: value.String, Optional: true, Normalizer: &Normalizer{}},
	}
	for name, a := range bad {
		s := &Schema{Attributes: map[string]*Attribute{name: a}}
		if err := s.Validate(); err == nil {
			t.Errorf("attribute %s passed validation", name)
		}
	}
}

func TestDecodeConfig(t *testing.T) {
	s := testSchema()
	cfg, err := s.DecodeConfig(map[string]any{"name": "a", "password": "p"})
	if err != nil {
		t.Fatal(err)
	}
	cfg = s.MarkSensitive(s.ApplyDefaults(cfg))
	if got := cfg.Attr("size"); !got.Equal(value.NumberIntVal(1)) {
		t.Errorf("default not applied: size = %v", got)
	}
	if !cfg.Attr("password").IsSensitive() {
		t.Error("password not marked sensitive")
	}
	if got := s.ClearWriteOnly(cfg).Attr("password"); !got.IsNull() {
		t.Errorf("write-only attribute not cleared: %v", got)
	}

	_, err = s.DecodeConfig(map[string]any{"id": "x"})
	if err == nil {
		t.Fatal("config without required attribute and with computed attribute passed")
	}
	for _, want := range []string{"name: is required", "id: is set by the provider"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't mention %q", err, want)
		}
	}
}

func TestNormalizers(t *testing.T) {
	a := value.StringVal(`{"b": [1, 2], "a": {"x": true}}`)
	b := value.StringVal(`{"a":{"x":true},"b":[1,2]}`)
	c := value.StringVal(`{"a":{"x":false},"b":[1,2]}`)
	if !JSON.Equivalent(a, b) {
		t.Error("reformatted JSON not equivalent")
	}
	if JSON.Equivalent(a, c) {
		t.Error("different JSON equivalent")
	}
	if JSON.Equivalent(value.StringVal("{"), value.StringVal("{ ")) {
		t.Error("invalid JSON compared as equivalent")
	}
	if !CaseInsensitive.Equivalent(value.StringVal("ABC"), value.StringVal("abc")) {
		t.Error("case-insensitive")
	}
	var none *Normalizer
	if none.Equivalent(value.StringVal("a"), value.StringVal("A")) || !none.Equivalent(value.StringVal("a"), value.StringVal("a")) {
		t.Error("nil normalizer must compare exactly")
	}
}

func TestTypeNames(t *testing.T) {
	for _, ok := range []string{"Thing.mock", "Bucket.s3.aws", "DBInstance.rds.aws"} {
		if err := ValidateTypeName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"thing.mock", "Thing", "Thing.Mock", "Thing.mock.", "Thing..mock", "Thing.-mock"} {
		if err := ValidateTypeName(bad); err == nil {
			t.Errorf("%s passed", bad)
		}
	}
	kind, group, err := SplitTypeName("Bucket.s3.aws")
	if err != nil || kind != "Bucket" || group != "s3.aws" {
		t.Errorf("SplitTypeName = %q, %q, %v", kind, group, err)
	}
}

func TestBindingsIsReserved(t *testing.T) {
	s := testSchema()
	s.Attributes[BindingsField] = &Attribute{Type: value.String, Optional: true}
	p := &Provider{Resources: map[string]*Schema{"Thing.mock": s}}
	if err := p.Validate(); err == nil || !strings.Contains(err.Error(), `Thing.mock: attribute "bindings" is reserved`) {
		t.Errorf("Validate = %v", err)
	}
	// A provider's own configuration has no bindings, so it may use the name.
	p = &Provider{Config: &Schema{Attributes: map[string]*Attribute{BindingsField: {Type: value.String, Optional: true}}}}
	if err := p.Validate(); err != nil {
		t.Errorf("config attribute named bindings: %v", err)
	}
}
