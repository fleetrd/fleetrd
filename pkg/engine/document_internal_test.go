package engine

import (
	"bytes"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// A provider that forgets to mark a sensitive value doesn't leak it: the
// document redacts whatever the schema calls sensitive.
func TestDocumentRedactsBySchema(t *testing.T) {
	s := &schema.Schema{Attributes: map[string]*schema.Attribute{
		"name":  {Type: value.String, Required: true},
		"token": {Type: value.String, Computed: true, Sensitive: true},
	}}
	unmarked := value.ObjectVal(map[string]value.Value{"name": value.StringVal("a"), "token": value.StringVal("hunter2")})
	p := &Plan{rev: &Revision{}, Changes: []*Change{{
		Address: "Thing.mock/a", Type: "Thing.mock", Action: plan.ActionDelete,
		Prior: unmarked, Observed: unmarked, Planned: value.NullVal(s.Type()), schema: s,
	}}}
	doc, err := p.Document(bytes.Repeat([]byte{1}, plan.MinKeySize))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := doc.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(enc, []byte("hunter2")) {
		t.Error("the document holds an unmarked secret")
	}
	if tok := doc.Resources[0].Fields[1]; tok.Name != "token" || !tok.Before.IsSensitive() || !strings.HasPrefix(tok.Before.Unmark().AsString(), "hmac-sha256:") {
		t.Errorf("token before = %v", tok.Before)
	}
}
