package engine_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// stack is a roleAddr, a policy bound to the role's ARN and name, and a bucket
// owned by the role.
const stack = `---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: app}
spec: {name: %s, maxSecs: 3600}
---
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
---
apiVersion: s3.other.fleetrd.com/v1alpha1
kind: Bucket
metadata: {name: logs}
spec:
  name: logs
  bindings:
    - field: owner
      from: {apiVersion: iam.test.fleetrd.com/v1alpha1, kind: Role, name: app, field: arn}
`

const (
	roleAddr   = "Role.iam.test/app"
	policyAddr = "Policy.iam.test/read"
	bucketAddr = "Bucket.s3.other/logs"
)

func revision(t *testing.T, yaml string) *engine.Revision {
	t.Helper()
	rev, err := engine.NewRevision(manifests(t, yaml), schemaOf)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

// applied records the stack as fleetrd would have applied it.
func (e *testEnv) applied(t *testing.T) *engine.State {
	st := &engine.State{}
	e.record(t, st, roleAddr, map[string]any{"id": "id-1", "name": "app", "arn": "arn-1", "token": "token-1", "maxSecs": 3600})
	e.record(t, st, policyAddr, map[string]any{"id": "id-2", "roleArn": "arn-1", "tags": map[string]any{"team": "core", "roleName": "app"}}, roleAddr)
	e.record(t, st, bucketAddr, map[string]any{"id": "id-3", "name": "logs", "owner": "arn-1"}, roleAddr)
	return st
}

// summary describes a plan in one line per resource.
func summary(p *engine.Plan) []string {
	var out []string
	for _, c := range p.Changes {
		line := fmt.Sprintf("%s %s", c.Address, c.Action)
		if c.Forget {
			line += " forget"
		}
		if c.Drift {
			line += " drift"
		}
		out = append(out, line)
	}
	return out
}

func attr(t *testing.T, v value.Value, path string) value.Value {
	t.Helper()
	p, _, err := value.ParsePath(path, v.Type())
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Get(v)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func wantString(t *testing.T, c *engine.Change, path, want string) {
	t.Helper()
	got := attr(t, c.Planned, path)
	if !got.IsKnown() || got.IsNull() || got.AsString() != want {
		t.Errorf("%s: planned %s = %v, want %q", c.Address, path, got, want)
	}
}

func wantUnknown(t *testing.T, c *engine.Change, path string) {
	t.Helper()
	if got := attr(t, c.Planned, path); got.IsKnown() {
		t.Errorf("%s: planned %s = %v, want unknown", c.Address, path, got)
	}
}

func checkSummary(t *testing.T, p *engine.Plan, want ...string) {
	t.Helper()
	if got := summary(p); !slices.Equal(got, want) {
		t.Errorf("plan:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestPlanNewStack(t *testing.T) {
	e := newEnv(t)
	p, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), nil, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p,
		bucketAddr+" create",
		policyAddr+" create",
		roleAddr+" create",
	)
	// The role's name is in its configuration, so it is known now; its ARN
	// is known only once it exists.
	pol := p.Change(policyAddr)
	wantString(t, pol, `tags["roleName"]`, "app")
	wantString(t, pol, `tags["team"]`, "core")
	wantUnknown(t, pol, "roleArn")
	wantUnknown(t, p.Change(bucketAddr), "owner")
	if !slices.Equal(pol.DependsOn, []string{roleAddr}) {
		t.Errorf("policy depends on %v", pol.DependsOn)
	}
	if !pol.Prior.IsNull() || !pol.Observed.IsNull() {
		t.Errorf("a new resource has prior %v and observed %v", pol.Prior, pol.Observed)
	}
}

func TestPlanUpToDate(t *testing.T) {
	e := newEnv(t)
	rev := revision(t, fmt.Sprintf(stack, "app"))
	prior := e.applied(t)
	p, err := rev.Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p,
		bucketAddr+" no-op",
		policyAddr+" no-op",
		roleAddr+" no-op",
	)
	wantString(t, p.Change(policyAddr), "roleArn", "arn-1")
	wantString(t, p.Change(bucketAddr), "owner", "arn-1")

	// Planning again gives the same plan.
	again, err := rev.Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range p.Changes {
		d := again.Changes[i]
		if c.Address != d.Address || c.Action != d.Action || !c.Planned.Equal(d.Planned) {
			t.Errorf("planning again changed %s", c.Address)
		}
	}
}

func TestPlanReplacementReachesDependents(t *testing.T) {
	e := newEnv(t)
	p, err := revision(t, fmt.Sprintf(stack, "app2")).Plan(t.Context(), e.applied(t), e.opts)
	if err != nil {
		t.Fatal(err)
	}
	// A new role has a new ARN, unknown until it exists, so everything
	// bound to the ARN changes too.
	checkSummary(t, p,
		bucketAddr+" update",
		policyAddr+" update",
		roleAddr+" replace",
	)
	pol := p.Change(policyAddr)
	wantUnknown(t, pol, "roleArn")
	wantString(t, pol, `tags["roleName"]`, "app2")
	wantUnknown(t, p.Change(bucketAddr), "owner")
}

func TestPlanDrift(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	// Outside fleetrd, someone shortens the role's sessions and deletes
	// the bucket.
	v, _ := e.iam.get("id-1")
	attrs := v.AttrsMap()
	attrs["maxSecs"] = value.NumberIntVal(60)
	e.iam.put(value.ObjectVal(attrs))
	e.other.remove("id-3")

	p, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p,
		bucketAddr+" create drift",
		policyAddr+" no-op",
		roleAddr+" update drift",
	)
	r := p.Change(roleAddr)
	if got := attr(t, r.Observed, "maxSecs"); !got.Equal(value.NumberIntVal(60)) {
		t.Errorf("observed maxSecs = %v", got)
	}
	if got := attr(t, r.Prior, "maxSecs"); !got.Equal(value.NumberIntVal(3600)) {
		t.Errorf("prior maxSecs = %v", got)
	}
}

func TestPlanRemovedResources(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	prior.Resources[bucketAddr].Retain = true
	e.record(t, prior, "Policy.iam.test/gone", map[string]any{"id": "id-9", "roleArn": "arn-1"}, roleAddr)
	e.iam.remove("id-9")

	p, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p,
		bucketAddr+" no-op",
		"Policy.iam.test/gone no-op forget drift",
		policyAddr+" no-op",
		roleAddr+" no-op",
	)

	// Now the policy and the bucket are gone from the revision: the policy
	// is deleted, and the retained bucket is only forgotten.
	p, err = revision(t, role1).Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	checkSummary(t, p,
		bucketAddr+" no-op forget",
		"Policy.iam.test/gone no-op forget drift",
		policyAddr+" delete",
		roleAddr+" no-op",
	)
	pol := p.Change(policyAddr)
	if !slices.Equal(pol.DependsOn, []string{roleAddr}) {
		t.Errorf("a removed policy depends on %v, want its recorded dependencies", pol.DependsOn)
	}
	if !pol.Planned.IsNull() {
		t.Errorf("a deleted policy plans as %v", pol.Planned)
	}
}

// role1 is the stack's role alone.
const role1 = `apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Role
metadata: {name: app}
spec: {name: app, maxSecs: 3600}
`

func TestPlanUpgradesState(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	old := value.ObjectVal(map[string]value.Value{"id": value.StringVal("id-3"), "name": value.StringVal("logs")})
	raw, err := value.Marshal(old, bucketV1)
	if err != nil {
		t.Fatal(err)
	}
	prior.Resources[bucketAddr].SchemaVersion, prior.Resources[bucketAddr].Raw = 1, raw

	p, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	b := p.Change(bucketAddr)
	if got := attr(t, b.Prior, "owner"); !got.IsNull() {
		t.Errorf("upgraded owner = %v, want null", got)
	}
	if b.Action != plan.ActionNoop {
		t.Errorf("bucket plans %s", b.Action)
	}

	prior.Resources[bucketAddr].SchemaVersion = 7
	_, err = revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	errorsContain(t, err, bucketAddr+": upgrading recorded state from schema version 7")
}

func TestPlanFailures(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	e.record(t, prior, "Policy.iam.test/old", map[string]any{"id": "id-8", "roleArn": "arn-1"})
	e.iam.fail["read id-1"] = errors.New("role service unavailable")
	e.iam.fail["read id-8"] = errors.New("policy service unavailable")

	_, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	errorsContain(t, err,
		"stack.yaml:1: "+roleAddr+": refreshing: ",
		"role service unavailable",
		"stack.yaml:6: "+policyAddr+": skipped because "+roleAddr+" failed",
		"stack.yaml:17: "+bucketAddr+": skipped because "+roleAddr+" failed",
		"Policy.iam.test/old (removed from the revision): refreshing: ",
		"policy service unavailable",
	)

	e = newEnv(t)
	e.other.fail["plan logs"] = errors.New("bucket names are taken")
	_, err = revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), nil, e.opts)
	errorsContain(t, err, "stack.yaml:17: "+bucketAddr+": ", "bucket names are taken")
	if strings.Contains(err.Error(), policyAddr) {
		t.Errorf("a bucket failure affected the policy: %v", err)
	}
}

func TestPlanLimitsCallsPerProvider(t *testing.T) {
	e := newEnv(t)
	prior := &engine.State{}
	for i := range 8 {
		e.record(t, prior, fmt.Sprintf("Role.iam.test/r%d", i), map[string]any{"id": fmt.Sprintf("role-%d", i), "name": "r", "arn": "a", "token": "t"})
		e.record(t, prior, fmt.Sprintf("Bucket.s3.other/b%d", i), map[string]any{"id": fmt.Sprintf("bucket-%d", i), "name": "b"})
	}

	// Reads wait until six are in flight, three per provider if the limit
	// is per provider, so a shared limit would show as fewer.
	const limit = 3
	var (
		mu       sync.Mutex
		inFlight = map[*cloud]int{}
		most     = map[*cloud]int{}
		total    int
		mostAll  int
		open     = make(chan struct{})
		opened   bool
	)
	gate := func(c *cloud) func() {
		return func() {
			mu.Lock()
			inFlight[c]++
			total++
			most[c] = max(most[c], inFlight[c])
			mostAll = max(mostAll, total)
			if total == 2*limit && !opened {
				opened = true
				close(open)
			}
			mu.Unlock()
			select {
			case <-open:
			case <-time.After(2 * time.Second):
			}
			mu.Lock()
			inFlight[c]--
			total--
			mu.Unlock()
		}
	}
	e.iam.onRead, e.other.onRead = gate(e.iam), gate(e.other)
	e.opts.Parallelism = limit

	p, err := revision(t, "").Plan(t.Context(), prior, e.opts)
	if err != nil {
		t.Fatal(err)
	}
	if most[e.iam] != limit || most[e.other] != limit || mostAll != 2*limit {
		t.Errorf("most reads at once: iam %d, other %d, together %d; want %d, %d, %d",
			most[e.iam], most[e.other], mostAll, limit, limit, 2*limit)
	}
	if len(p.Changes) != 16 {
		t.Fatalf("%d changes, want 16", len(p.Changes))
	}
	for _, c := range p.Changes {
		if c.Action != plan.ActionDelete {
			t.Errorf("%s plans %s, want delete", c.Address, c.Action)
		}
	}
}

func TestPlanRecordProblems(t *testing.T) {
	e := newEnv(t)
	prior := e.applied(t)
	prior.Resources["Widget.iam.test/w"] = &engine.ResourceState{Type: "Widget.iam.test", Raw: prior.Resources[roleAddr].Raw}
	prior.Resources[bucketAddr].Raw = []byte{0xc1}

	p, err := revision(t, fmt.Sprintf(stack, "app")).Plan(t.Context(), prior, e.opts)
	if p != nil {
		t.Errorf("Plan returned a plan and an error")
	}
	errorsContain(t, err,
		"Widget.iam.test/w (removed from the revision): provider iam no longer serves Widget.iam.test",
		bucketAddr+": recorded state: ",
	)

	s := schemas["Role.iam.test"]
	for _, v := range []value.Value{value.NullVal(s.Type()), value.UnknownVal(s.Type())} {
		if _, err := engine.NewResourceState("Role.iam.test", s, v, nil, nil); err == nil {
			t.Errorf("NewResourceState accepted %v", v)
		}
	}
	if p, err := revision(t, role1).Plan(t.Context(), nil, e.opts); err != nil || p.Change("Role.iam.test/nope") != nil {
		t.Errorf("Change of a resource not in the plan = %v, %v", p.Change("Role.iam.test/nope"), err)
	}
}

func TestPlanBindingToAMissingKey(t *testing.T) {
	e := newEnv(t)
	yaml := `---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: a}
spec: {roleArn: x, tags: {team: core}}
---
apiVersion: iam.test.fleetrd.com/v1alpha1
kind: Policy
metadata: {name: b}
spec:
  bindings:
    - field: roleArn
      from: {kind: Policy, name: a, field: tags.owner}
`
	_, err := revision(t, yaml).Plan(t.Context(), nil, e.opts)
	errorsContain(t, err, `stack.yaml:6: Policy.iam.test/b: binding roleArn from Policy.iam.test/a tags["owner"]: `, `has no key "owner"`)
}
