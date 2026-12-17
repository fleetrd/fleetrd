package engine_test

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/internal/golden"
	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/value"
)

var testKey = bytes.Repeat([]byte{0x5a}, plan.MinKeySize)

// changedStack renames the role, which replaces it, creating the new role
// first, and sets its secret.
var changedStack = []string{`
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata:
  name: app
  annotations: {fleetrd.com/replacement-policy: CreateBeforeDelete}
spec: {name: app2, maxSecs: 3600, secret: s3cret}
`, `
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
`, `
apiVersion: s3.other.fleetrd.com/v1alpha1
kind: Bucket
metadata: {name: logs}
spec:
  name: logs
  bindings:
    - field: owner
      from: {apiVersion: iam.test.fleetrd.com/v1alpha1, kind: Role, name: app, field: arn}
`}

// documentFor plans changedStack, with its manifests in the given order,
// against the applied stack plus a removed policy and a retained bucket,
// after the role's sessions were shortened outside fleetrd.
func documentFor(t *testing.T, order []int, key []byte) *plan.Plan {
	t.Helper()
	e := newEnv(t)
	prior := e.applied(t)
	e.record(t, prior, "Policy.iam.test/old", map[string]any{"id": "id-4", "roleArn": "arn-1"}, roleAddr)
	e.record(t, prior, "Bucket.s3.other/kept", map[string]any{"id": "id-5", "name": "kept"})
	prior.Resources["Bucket.s3.other/kept"].Retain = true
	v, _ := e.iam.get("id-1")
	attrs := v.AttrsMap()
	attrs["maxSecs"] = value.NumberIntVal(60)
	e.iam.put(value.ObjectVal(attrs))

	var yaml strings.Builder
	for _, i := range order {
		yaml.WriteString("---" + changedStack[i])
	}
	p, err := revision(t, yaml.String()).Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := p.Document(key)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func hash(t *testing.T, doc *plan.Plan) string {
	t.Helper()
	h, err := doc.Hash()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// renderDocument writes a document out for a golden file.
func renderDocument(t *testing.T, doc *plan.Plan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "hash %s\nrevision %s\n", hash(t, doc), doc.Revision)
	show := func(v value.Value) string {
		if v.IsSensitive() {
			if v.IsKnown() {
				return "(sensitive " + v.Unmark().String() + ")"
			}
			return "(sensitive, unknown)"
		}
		return v.String()
	}
	for _, r := range doc.Resources {
		fmt.Fprintf(&b, "\n%s %s\n", r.Address, r.Action)
		line := func(label string, s any) {
			if fmt.Sprint(s) != "" && fmt.Sprint(s) != "[]" && fmt.Sprint(s) != "false" {
				fmt.Fprintf(&b, "  %s: %v\n", label, s)
			}
		}
		line("forget", r.Forget)
		line("create before delete", r.CreateBeforeDelete)
		line("drift", r.Drift)
		line("drift fields", r.DriftFields)
		line("observation", r.Observation)
		line("depends on", r.DependsOn)
		line("requires replace", r.RequiresReplace)
		line("write-only changed", r.WriteOnlyChanged)
		for _, f := range r.Fields {
			fmt.Fprintf(&b, "  %s: %s -> %s\n", f.Name, show(f.Before), show(f.After))
		}
	}
	return b.String()
}

func TestDocumentGolden(t *testing.T) {
	golden.Check(t, "document", renderDocument(t, documentFor(t, []int{0, 1, 2}, testKey)))
}

func TestDocumentIsDeterministic(t *testing.T) {
	want := documentFor(t, []int{0, 1, 2}, testKey)
	wantHash := hash(t, want)
	rng := rand.New(rand.NewPCG(1, 2))
	for range 5 {
		order := rng.Perm(len(changedStack))
		got := documentFor(t, order, testKey)
		if got.Revision != want.Revision {
			t.Errorf("manifests in order %v: revision digest %s, want %s", order, got.Revision, want.Revision)
		}
		if h := hash(t, got); h != wantHash {
			t.Errorf("manifests in order %v: hash %s, want %s", order, h, wantHash)
		}
	}

	other := documentFor(t, []int{0, 1, 2}, bytes.Repeat([]byte{0x33}, plan.MinKeySize))
	if other.Revision == want.Revision || hash(t, other) == wantHash {
		t.Error("another key gave the same digests")
	}
}

func TestDocumentHoldsNoSecrets(t *testing.T) {
	doc := documentFor(t, []int{0, 1, 2}, testKey)
	enc, err := doc.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"s3cret", "token-1"} {
		if bytes.Contains(enc, []byte(secret)) {
			t.Errorf("the plan document holds %q", secret)
		}
	}
	var decoded plan.Plan
	if err := decoded.UnmarshalBinary(enc); err != nil {
		t.Fatal(err)
	}
	if hash(t, &decoded) != hash(t, doc) {
		t.Error("a decoded document has another hash")
	}
}

func TestDocumentNeedsAPlannedRevision(t *testing.T) {
	if _, err := (&engine.Plan{}).Document(testKey); err == nil {
		t.Error("Document of an empty Plan succeeded")
	}
	e := newEnv(t)
	p, err := revision(t, role1).Plan(t.Context(), nil, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Document([]byte("short")); err == nil {
		t.Error("Document accepted a short key")
	}
}
