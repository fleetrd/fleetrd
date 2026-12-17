package engine_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/graph"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/value"
)

const deposedRole = roleAddr + engine.DeposedSuffix

// createFirst gives the stack's role the create-before-delete replacement
// policy.
func createFirst(yaml string) string {
	return strings.Replace(yaml, "metadata: {name: app}",
		"metadata: {name: app, annotations: {fleetrd.com/replacement-policy: CreateBeforeDelete}}", 1)
}

// planFrom plans yaml against what store records.
func (e *testEnv) planFrom(t *testing.T, store engine.Store, yaml string) *engine.Plan {
	t.Helper()
	st, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := revision(t, yaml).Plan(t.Context(), st, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// applyAll plans yaml against store and applies it, which must succeed.
func (e *testEnv) applyAll(t *testing.T, store engine.Store, yaml string) []*engine.Result {
	t.Helper()
	res, err := e.planFrom(t, store, yaml).Apply(t.Context(), store, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// checkNoChanges checks that planning yaml again changes nothing.
func (e *testEnv) checkNoChanges(t *testing.T, store engine.Store, yaml string) {
	t.Helper()
	p := e.planFrom(t, store, yaml)
	for _, c := range p.Changes {
		if c.Action != plan.ActionNoop || c.Forget || c.Drift {
			t.Errorf("planning again: %s", strings.Join(summary(p), "; "))
			return
		}
	}
}

func recorded(t *testing.T, store engine.Store) []string {
	t.Helper()
	st, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(st.Resources))
}

func record(t *testing.T, store engine.Store, addr string) *engine.ResourceState {
	t.Helper()
	st, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st.Resources[addr]
}

// checkJournal checks the changes the providers made. Each element of want
// is a set of entries that may come in any order, before the next set.
func (e *testEnv) checkJournal(t *testing.T, want ...[]string) {
	t.Helper()
	got := e.journal.take()
	var flat []string
	rest := got
	ok := true
	for _, set := range want {
		flat = append(flat, set...)
		if len(rest) < len(set) {
			ok = false
			break
		}
		head := slices.Clone(rest[:len(set)])
		slices.Sort(head)
		s := slices.Sorted(slices.Values(set))
		if !slices.Equal(head, s) {
			ok = false
		}
		rest = rest[len(set):]
	}
	if !ok || len(rest) > 0 {
		t.Errorf("changes made:\n  %s\nwant, each line in any order:\n  %s",
			strings.Join(got, "\n  "), strings.Join(flat, "\n  "))
	}
}

func one(entries ...string) []string { return entries }

func object(t *testing.T, c *cloud, attr, want string) value.Value {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.objects {
		if _, ok := v.Type().AttrType(attr); !ok {
			continue
		}
		if a := v.Attr(attr); !a.IsNull() && a.UnmarkDeep().AsString() == want {
			return v
		}
	}
	t.Fatalf("no object with %s %q", attr, want)
	return value.Value{}
}

func TestApplyNewStack(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(nil)
	yaml := fmt.Sprintf(stack, "app")
	res := e.applyAll(t, store, yaml)

	e.checkJournal(t, one("create Role app"), one("create Policy", "create Bucket logs"))
	for _, r := range res {
		if r.Action != plan.ActionCreate || r.Err != nil {
			t.Errorf("%s: %s, %v", r.Address, r.Action, r.Err)
		}
	}
	// The bindings took the role's ARN once it existed.
	role := object(t, e.iam, "name", "app")
	arn := role.Attr("arn").AsString()
	if got := object(t, e.other, "name", "logs").Attr("owner").AsString(); got != arn {
		t.Errorf("bucket owner %q, want the role's ARN %q", got, arn)
	}
	object(t, e.iam, "roleArn", arn)

	if got := recorded(t, store); !slices.Equal(got, []string{bucketAddr, policyAddr, roleAddr}) {
		t.Errorf("recorded %v", got)
	}
	if got := record(t, store, policyAddr).DependsOn; !slices.Equal(got, []string{roleAddr}) {
		t.Errorf("policy recorded as depending on %v", got)
	}
	e.checkNoChanges(t, store, yaml)
}

func TestApplyReplacement(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	yaml := fmt.Sprintf(stack, "app2")
	res := e.applyAll(t, store, yaml)

	// The old role goes first; what takes values from it follows the new
	// one.
	e.checkJournal(t, one("delete Role app"), one("create Role app2"), one("update Policy", "update Bucket logs"))
	if _, ok := e.iam.get("id-1"); ok {
		t.Error("the old role is still there")
	}
	arn := object(t, e.iam, "name", "app2").Attr("arn").AsString()
	pol := object(t, e.iam, "roleArn", arn)
	if got := attr(t, pol, `tags["roleName"]`).AsString(); got != "app2" {
		t.Errorf("policy tag roleName = %q", got)
	}
	for _, r := range res {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Address, r.Err)
		}
	}
	e.checkNoChanges(t, store, yaml)
}

func TestApplyCreateBeforeDelete(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	yaml := createFirst(fmt.Sprintf(stack, "app2"))

	// While the old role is deleted, the new one is recorded, and the old
	// one is kept on record in case the delete fails.
	var whileDeleting []string
	e.journal.onEntry = func(entry string) {
		if entry == "delete Role app" {
			whileDeleting = recorded(t, store)
		}
	}
	e.applyAll(t, store, yaml)

	e.checkJournal(t, one("create Role app2"), one("update Policy", "update Bucket logs"), one("delete Role app"))
	if want := []string{bucketAddr, policyAddr, roleAddr, deposedRole}; !slices.Equal(whileDeleting, want) {
		t.Errorf("recorded while deleting the old role: %v, want %v", whileDeleting, want)
	}
	if got := recorded(t, store); slices.Contains(got, deposedRole) {
		t.Errorf("recorded %v after the old role was deleted", got)
	}
	e.checkNoChanges(t, store, yaml)
}

func TestApplyCreateBeforeDeleteWhenTheDeleteFails(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	yaml := createFirst(fmt.Sprintf(stack, "app2"))
	e.iam.fail["delete id-1"] = errors.New("role in use")

	res, err := e.planFrom(t, store, yaml).Apply(t.Context(), store, e.opts)
	errorsContain(t, err, "stack.yaml:1: "+roleAddr+": deleting the old object: role in use")
	if r := res[slices.IndexFunc(res, func(r *engine.Result) bool { return r.Address == roleAddr })]; r.Err == nil {
		t.Error("the role's result has no error")
	}
	if got := recorded(t, store); !slices.Contains(got, deposedRole) {
		t.Fatalf("recorded %v; the old role should be on record", got)
	}

	// The next plan deletes the old role, and nothing else.
	e.journal.take()
	p := e.planFrom(t, store, yaml)
	checkSummary(t, p,
		bucketAddr+" no-op",
		policyAddr+" no-op",
		roleAddr+" no-op",
		deposedRole+" delete",
	)
	_, err = p.Apply(t.Context(), store, e.opts)
	errorsContain(t, err, roleAddr+" (the old object of an earlier replacement): ", "role in use")

	delete(e.iam.fail, "delete id-1")
	p = e.planFrom(t, store, yaml)
	if _, err := p.Apply(t.Context(), store, e.opts); err != nil {
		t.Fatal(err)
	}
	e.checkJournal(t, one("delete Role app"))
	e.checkNoChanges(t, store, yaml)
	if got := recorded(t, store); slices.Contains(got, deposedRole) {
		t.Errorf("recorded %v", got)
	}
}

func TestApplyCreateBeforeDeleteWhenTheCreateFails(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	store := engine.NewMemoryStore(prior)
	e.iam.fail["create Role app2"] = errors.New("quota exceeded")

	res, err := e.planFrom(t, store, createFirst(fmt.Sprintf(stack, "app2"))).Apply(t.Context(), store, e.opts)
	errorsContain(t, err,
		roleAddr+": quota exceeded",
		policyAddr+": skipped because "+roleAddr+" failed",
		bucketAddr+": skipped because "+roleAddr+" failed",
	)
	for _, r := range res {
		var skipped *graph.SkippedError
		if r.Address != roleAddr && !errors.As(r.Err, &skipped) {
			t.Errorf("%s: %v, want skipped", r.Address, r.Err)
		}
	}
	// Nothing changed: the old role is still the one on record.
	e.checkJournal(t)
	if got := record(t, store, roleAddr); !slices.Equal(got.Raw, prior.Resources[roleAddr].Raw) {
		t.Error("the role's record changed")
	}
	if got := recorded(t, store); slices.Contains(got, deposedRole) {
		t.Errorf("recorded %v", got)
	}
}

func TestApplyDeletesInReverseOrder(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	e.record(t, prior, "Bucket.s3.other/kept", map[string]any{"id": "id-5", "name": "kept"})
	prior.Resources["Bucket.s3.other/kept"].Retain = true
	e.record(t, prior, "Bucket.s3.other/gone", map[string]any{"id": "id-6", "name": "gone"})
	e.other.remove("id-6")
	store := engine.NewMemoryStore(prior)

	res := e.applyAll(t, store, "")
	// The role goes last: the policy and the bucket took values from it.
	e.checkJournal(t, one("delete Policy", "delete Bucket logs"), one("delete Role app"))
	for _, r := range res {
		forget := r.Address == "Bucket.s3.other/kept" || r.Address == "Bucket.s3.other/gone"
		if r.Forget != forget || r.Err != nil {
			t.Errorf("%s: forget %v, %v", r.Address, r.Forget, r.Err)
		}
	}
	if got := recorded(t, store); len(got) > 0 {
		t.Errorf("recorded %v", got)
	}
	if _, ok := e.other.get("id-5"); !ok {
		t.Error("the retained bucket was deleted")
	}
}

func TestApplyDeleteFailureKeepsWhatItDependsOn(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	e.iam.fail["delete id-2"] = errors.New("policy locked")
	_, err := e.planFrom(t, store, "").Apply(t.Context(), store, e.opts)
	errorsContain(t, err,
		policyAddr+" (removed from the revision): ", "policy locked",
		roleAddr+" (removed from the revision): skipped because "+policyAddr+" failed",
	)
	e.checkJournal(t, one("delete Bucket logs"))
	if got := recorded(t, store); !slices.Equal(got, []string{policyAddr, roleAddr}) {
		t.Errorf("recorded %v", got)
	}
}

func TestApplyRecordsTheDeletionPolicy(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	yaml := fmt.Sprintf(stack, "app")

	// Applying the annotation changes no object, only the record.
	retained := strings.Replace(yaml, "metadata: {name: logs}",
		"metadata: {name: logs, annotations: {fleetrd.com/deletion-policy: Retain}}", 1)
	res := e.applyAll(t, store, retained)
	e.checkJournal(t)
	for _, r := range res {
		if r.Action != plan.ActionNoop {
			t.Errorf("%s: %s", r.Address, r.Action)
		}
	}
	if !record(t, store, bucketAddr).Retain {
		t.Fatal("the bucket's deletion policy wasn't recorded")
	}

	// Then removing the manifest forgets the bucket.
	withoutBucket := yaml[:strings.LastIndex(yaml, "---")]
	e.applyAll(t, store, withoutBucket)
	e.checkJournal(t)
	if got := recorded(t, store); slices.Contains(got, bucketAddr) {
		t.Errorf("recorded %v", got)
	}
	if _, ok := e.other.get("id-3"); !ok {
		t.Error("the bucket was deleted")
	}
}

func TestApplyRefusesAnOutOfDatePlan(t *testing.T) {
	e := newEnv(t)
	yaml := fmt.Sprintf(stack, "app2")
	for name, tc := range map[string]struct {
		change func(e *testEnv, store engine.Store)
		want   []string
	}{
		"object changed": {
			func(e *testEnv, _ engine.Store) {
				v, _ := e.iam.get("id-1")
				attrs := v.AttrsMap()
				attrs["maxSecs"] = value.NumberIntVal(60)
				e.iam.put(value.ObjectVal(attrs))
			},
			[]string{"objects changed after the plan was made, so the plan is out of date; plan again", roleAddr + ": changed: maxSecs"},
		},
		"object deleted": {
			func(e *testEnv, _ engine.Store) { e.other.remove("id-3") },
			[]string{bucketAddr + ": deleted"},
		},
		"record changed": {
			func(e *testEnv, store engine.Store) {
				if err := store.Record(t.Context(), map[string]*engine.ResourceState{policyAddr: nil}); err != nil {
					t.Fatal(err)
				}
			},
			[]string{"the recorded state of " + policyAddr + " changed after the plan was made"},
		},
		"object can't be read": {
			func(e *testEnv, _ engine.Store) { e.other.fail["read id-3"] = errors.New("throttled") },
			[]string{bucketAddr + ": reading: ", "throttled"},
		},
		"object back": {
			func(e *testEnv, _ engine.Store) {
				e.other.put(value.ObjectVal(map[string]value.Value{
					"id": value.StringVal("id-6"), "name": value.StringVal("gone"), "owner": value.NullVal(value.String),
				}))
			},
			[]string{"Bucket.s3.other/gone: exists again, after it was found deleted"},
		},
		"record added": {
			func(e *testEnv, store engine.Store) {
				st := &engine.State{}
				e.record(t, st, "Bucket.s3.other/new", map[string]any{"id": "id-9", "name": "new"})
				if err := store.Record(t.Context(), st.Resources); err != nil {
					t.Fatal(err)
				}
			},
			[]string{"the recorded state of Bucket.s3.other/new changed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			prior := e.applied(t)
			e.record(t, prior, "Bucket.s3.other/gone", map[string]any{"id": "id-6", "name": "gone"})
			e.other.remove("id-6")
			store := engine.NewMemoryStore(prior)
			p := e.planFrom(t, store, yaml)
			tc.change(e, store)
			before, _ := store.Load(t.Context())
			_, err := p.Apply(t.Context(), store, e.opts)
			errorsContain(t, err, tc.want...)
			e.checkJournal(t)
			after, _ := store.Load(t.Context())
			if !slices.Equal(slices.Sorted(maps.Keys(before.Resources)), slices.Sorted(maps.Keys(after.Resources))) {
				t.Error("Apply changed the records")
			}
		})
	}

	t.Run("applied already", func(t *testing.T) {
		store := engine.NewMemoryStore(e.applied(t))
		p := e.planFrom(t, store, yaml)
		if _, err := p.Apply(t.Context(), store, e.opts); err != nil {
			t.Fatal(err)
		}
		_, err := p.Apply(t.Context(), store, e.opts)
		errorsContain(t, err, "plan again")
	})
}

func TestApplyChecksResults(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(nil)
	e.iam.tamper = func(typeName string, v value.Value) value.Value {
		if typeName != "Role.iam.test" {
			return v
		}
		attrs := v.AttrsMap()
		attrs["maxSecs"] = value.NumberIntVal(60)
		return value.ObjectVal(attrs)
	}
	_, err := e.planFrom(t, store, fmt.Sprintf(stack, "app")).Apply(t.Context(), store, e.opts)
	errorsContain(t, err,
		roleAddr+": the provider's result doesn't match the plan: maxSecs: planned 3600, got 60",
		policyAddr+": skipped because "+roleAddr+" failed",
	)
	// The role exists, so it is on record, as the provider left it.
	if got := recorded(t, store); !slices.Equal(got, []string{roleAddr}) {
		t.Errorf("recorded %v", got)
	}
}

func TestApplyPlansBoundValuesAgain(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(nil)
	p := e.planFrom(t, store, fmt.Sprintf(stack, "app"))

	// Once the role's ARN is known, the provider plans the policy's tags
	// differently from the plan being applied.
	e.iam.modify = func(typeName string, req providersdk.ModifyPlanRequest, rp *plan.ResourcePlan) {
		if typeName != "Policy.iam.test" || !req.Desired.Attr("roleArn").IsKnown() {
			return
		}
		attrs := rp.Planned.AttrsMap()
		attrs["tags"] = value.MapVal(value.String, map[string]value.Value{"team": value.StringVal("other")})
		rp.Planned = value.ObjectVal(attrs)
	}
	_, err := p.Apply(t.Context(), store, e.opts)
	errorsContain(t, err, policyAddr+": planned again with every value known, the provider's plan disagrees with the one being applied: tags: planned ")
	e.checkJournal(t, one("create Role app"), one("create Bucket logs"))
	if got := recorded(t, store); !slices.Equal(got, []string{bucketAddr, roleAddr}) {
		t.Errorf("recorded %v", got)
	}
}

func TestApplyUpdateThatTurnsOutUnchanged(t *testing.T) {
	e := newEnv(t)
	store := engine.NewMemoryStore(e.applied(t))
	// The new role gets the old one's ARN, so what took the ARN doesn't
	// change after all.
	e.iam.tamper = func(typeName string, v value.Value) value.Value {
		attrs := v.AttrsMap()
		if typeName == "Role.iam.test" {
			attrs["arn"] = value.StringVal("arn-1")
		}
		return value.ObjectVal(attrs)
	}
	yaml := createFirst(fmt.Sprintf(stack, "app"))
	yaml = strings.Replace(yaml, "spec: {name: app, maxSecs: 3600}", "spec: {name: app2, maxSecs: 3600}", 1)
	yaml = strings.Replace(yaml, "    - field: tags.roleName\n      from: {kind: Role, name: app, field: name}\n", "", 1)
	yaml = strings.Replace(yaml, "tags: {team: core}", "tags: {team: core, roleName: app}", 1)
	res := e.applyAll(t, store, yaml)

	e.checkJournal(t, one("create Role app2"), one("delete Role app"))
	for _, r := range res {
		want := plan.ActionNoop
		if r.Address == roleAddr {
			want = plan.ActionReplace
		}
		if r.Action != want || r.Err != nil {
			t.Errorf("%s: %s, %v; want %s", r.Address, r.Action, r.Err, want)
		}
	}
	e.checkNoChanges(t, store, yaml)
}

// Two roles, the second named after the first.
const roles = `---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: a%s}
spec: {name: %s}
---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: b, annotations: {fleetrd.com/replacement-policy: CreateBeforeDelete}}
spec:
  bindings:
    - field: name
      from: {kind: Role, name: a, field: name}
`

func TestApplyReplacementOrder(t *testing.T) {
	e := newEnv(t)
	prior := &engine.State{}
	e.record(t, prior, "Role.iam.test/a", map[string]any{"id": "id-1", "name": "x", "arn": "arn-1", "token": "t-1"})
	e.record(t, prior, "Role.iam.test/b", map[string]any{"id": "id-2", "name": "x", "arn": "arn-2", "token": "t-2"}, "Role.iam.test/a")
	store := engine.NewMemoryStore(prior)

	// b would be created before its old object is deleted, but a, which
	// it takes its name from, would be deleted before it is created.
	_, err := revision(t, fmt.Sprintf(roles, "", "y")).Plan(t.Context(), prior, e.opts)
	errorsContain(t, err, "the replacements can't be put in order: the create-before-delete replacement of Role.iam.test/b depends on the delete-before-create replacement of Role.iam.test/a; set fleetrd.com/replacement-policy: CreateBeforeDelete on Role.iam.test/a as well")

	yaml := fmt.Sprintf(roles, ", annotations: {fleetrd.com/replacement-policy: CreateBeforeDelete}", "y")
	e.applyAll(t, store, yaml)
	e.checkJournal(t, one("create Role y"), one("create Role y"), one("delete Role x"), one("delete Role x"))
	if _, ok := e.iam.get("id-1"); ok {
		t.Error("a's old object is still there")
	}
	e.checkNoChanges(t, store, yaml)
}

func TestApplyNeedsAPlannedRevision(t *testing.T) {
	_, err := (&engine.Plan{}).Apply(t.Context(), engine.NewMemoryStore(nil), engine.Options{})
	errorsContain(t, err, "Apply needs a plan made by Revision.Plan")
}

func TestMemoryStore(t *testing.T) {
	e := newEnv(t)
	st := e.applied(t)
	store := engine.NewMemoryStore(st)
	st.Resources[roleAddr].Raw[0] ^= 1
	got, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Equal(got.Resources[roleAddr].Raw, st.Resources[roleAddr].Raw) {
		t.Error("the store shares memory with the state it started from")
	}
	got.Resources[policyAddr].DependsOn[0] = "changed"
	if record(t, store, policyAddr).DependsOn[0] != roleAddr {
		t.Error("the store shares memory with what Load returned")
	}
	if err := store.Record(t.Context(), map[string]*engine.ResourceState{roleAddr: nil, "Bucket.s3.other/x": got.Resources[bucketAddr]}); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, store); !slices.Equal(got, []string{bucketAddr, "Bucket.s3.other/x", policyAddr}) {
		t.Errorf("recorded %v", got)
	}
}
