package engine_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/engine"
	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	"github.com/fleetrd/fleetrd/test/conformance"
)

// The engine is tested against a small in-memory cloud with two providers:
// iam serves roles and policies, and other serves buckets.

var schemas = map[string]*schema.Schema{
	"Role.iam.test": {Attributes: map[string]*schema.Attribute{
		"id":      {Type: value.String, Computed: true},
		"name":    {Type: value.String, Required: true, CreateOnly: true},
		"arn":     {Type: value.String, Computed: true},
		"token":   {Type: value.String, Computed: true, Sensitive: true},
		"secret":  {Type: value.String, Optional: true, WriteOnly: true},
		"maxSecs": {Type: value.Number, Optional: true},
	}},
	"Policy.iam.test": {Attributes: map[string]*schema.Attribute{
		"id":      {Type: value.String, Computed: true},
		"roleArn": {Type: value.String, Required: true},
		"tags":    {Type: value.Map(value.String), Optional: true},
		"extra":   {Type: value.Dynamic, Optional: true},
	}},
	"Bucket.s3.other": {Version: 2, Attributes: map[string]*schema.Attribute{
		"id":    {Type: value.String, Computed: true},
		"name":  {Type: value.String, Required: true},
		"owner": {Type: value.String, Optional: true},
	}},
}

// bucketV1 is the bucket's type at schema version 1, before owner.
var bucketV1 = value.Object(map[string]value.Type{"id": value.String, "name": value.String})

// cloud is one provider's objects, by id.
type cloud struct {
	mu      sync.Mutex
	objects map[string]value.Value
	next    int
	journal *journal

	// fail makes calls fail: "read <id>" reading an object, "plan <name>"
	// planning one whose name attribute is name, a journal entry such as
	// "create Role app" creating one, and "update <id>" and "delete <id>"
	// changing one.
	fail map[string]error

	// onRead, if set, runs at the start of every read.
	onRead func()

	// tamper, if set, changes the state that creates and updates return.
	tamper func(typeName string, v value.Value) value.Value

	// modify, if set, changes plans.
	modify func(typeName string, req providersdk.ModifyPlanRequest, p *plan.ResourcePlan)
}

// journal lists the changes the providers make, in order, such as
// "create Role app" or "update Policy".
type journal struct {
	mu      sync.Mutex
	entries []string

	// onEntry, if set, runs as each change starts.
	onEntry func(entry string)
}

func (j *journal) add(entry string) {
	j.mu.Lock()
	j.entries = append(j.entries, entry)
	f := j.onEntry
	j.mu.Unlock()
	if f != nil {
		f(entry)
	}
}

// take returns the entries so far, and starts a new list.
func (j *journal) take() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.entries
	j.entries = nil
	return out
}

func (c *cloud) failure(key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fail[key]
}

func (c *cloud) get(id string) (value.Value, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.objects[id]
	return v, ok
}

func (c *cloud) put(v value.Value) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.objects[v.Attr("id").AsString()] = v
}

func (c *cloud) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.objects, id)
}

// kind serves one resource type from a cloud.
type kind struct {
	c    *cloud
	s    *schema.Schema
	name string
}

// entry describes a change to v for the journal.
func (k *kind) entry(op string, v value.Value) string {
	kindName, _, _ := strings.Cut(k.name, ".")
	if _, named := k.s.Attributes["name"]; named && !v.IsNull() {
		return fmt.Sprintf("%s %s %s", op, kindName, v.Attr("name").UnmarkDeep().AsString())
	}
	return op + " " + kindName
}

func (k *kind) tampered(v value.Value) value.Value {
	if k.c.tamper == nil {
		return v
	}
	return k.c.tamper(k.name, v)
}

func (k *kind) Schema() *schema.Schema { return k.s }

func (k *kind) Read(_ context.Context, _ struct{}, req providersdk.ReadRequest) (providersdk.ReadResponse, error) {
	id := req.State.Attr("id").AsString()
	if k.c.onRead != nil {
		k.c.onRead()
	}
	if err := k.c.failure("read " + id); err != nil {
		return providersdk.ReadResponse{}, err
	}
	v, ok := k.c.get(id)
	if !ok {
		return providersdk.ReadResponse{State: value.NullVal(k.s.Type())}, nil
	}
	return providersdk.ReadResponse{State: v}, nil
}

// stored returns the state to store for config, taking computed values
// from prior, or making them up for a new object.
func (k *kind) stored(config, prior value.Value) value.Value {
	attrs := config.UnmarkDeep().AttrsMap()
	k.c.mu.Lock()
	k.c.next++
	n := k.c.next
	k.c.mu.Unlock()
	for name, a := range k.s.Attributes {
		switch {
		case a.WriteOnly:
			attrs[name] = value.NullVal(a.Type)
		case a.Computed && !a.Optional && prior.IsNull():
			attrs[name] = value.StringVal(fmt.Sprintf("%s-%d", name, n))
		case a.Computed && !a.Optional:
			attrs[name] = prior.Attr(name).Unmark()
		}
	}
	return value.ObjectVal(attrs)
}

func (k *kind) Create(_ context.Context, _ struct{}, req providersdk.CreateRequest) (providersdk.CreateResponse, error) {
	entry := k.entry("create", req.Config)
	if err := k.c.failure(entry); err != nil {
		return providersdk.CreateResponse{}, err
	}
	k.c.journal.add(entry)
	v := k.tampered(k.stored(req.Config, value.NullVal(k.s.Type())))
	k.c.put(v)
	return providersdk.CreateResponse{State: v}, nil
}

func (k *kind) Update(_ context.Context, _ struct{}, req providersdk.UpdateRequest) (providersdk.UpdateResponse, error) {
	if err := k.c.failure("update " + req.Prior.Attr("id").AsString()); err != nil {
		return providersdk.UpdateResponse{}, err
	}
	k.c.journal.add(k.entry("update", req.Prior))
	v := k.tampered(k.stored(req.Config, req.Prior))
	k.c.put(v)
	return providersdk.UpdateResponse{State: v}, nil
}

func (k *kind) Delete(_ context.Context, _ struct{}, req providersdk.DeleteRequest) error {
	id := req.State.Attr("id").AsString()
	if err := k.c.failure("delete " + id); err != nil {
		return err
	}
	k.c.journal.add(k.entry("delete", req.State))
	k.c.remove(id)
	return nil
}

func (k *kind) ModifyPlan(_ context.Context, _ struct{}, req providersdk.ModifyPlanRequest, p *plan.ResourcePlan) error {
	if k.c.modify != nil {
		k.c.modify(k.name, req, p)
	}
	if _, named := k.s.Attributes["name"]; !named || req.Desired.IsNull() {
		return nil
	}
	if name := req.Desired.Attr("name"); name.IsKnown() && !name.IsNull() {
		return k.c.failure("plan " + name.AsString())
	}
	return nil
}

func (k *kind) UpgradeState(_ context.Context, version int64, raw []byte) (value.Value, error) {
	if k.s != schemas["Bucket.s3.other"] || version != 1 {
		return value.Value{}, fmt.Errorf("can't upgrade from version %d", version)
	}
	old, err := value.Unmarshal(raw, bucketV1)
	if err != nil {
		return value.Value{}, err
	}
	attrs := old.AttrsMap()
	attrs["owner"] = value.NullVal(value.String)
	return value.ObjectVal(attrs), nil
}

// testEnv is the two providers, configured, and the options that reach
// them.
type testEnv struct {
	iam, other *cloud
	journal    *journal
	opts       engine.Options
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	j := &journal{}
	// Objects created during a test are numbered from 101, after the ones
	// tests record.
	e := &testEnv{
		iam:     &cloud{objects: map[string]value.Value{}, fail: map[string]error{}, next: 100, journal: j},
		other:   &cloud{objects: map[string]value.Value{}, fail: map[string]error{}, next: 100, journal: j},
		journal: j,
	}
	providers := map[string]*engine.Provider{}
	for name, c := range map[string]*cloud{"iam": e.iam, "other": e.other} {
		resources := map[string]providersdk.Resource[struct{}]{}
		for typeName, s := range schemas {
			if providerOf(typeName) == name {
				resources[typeName] = &kind{c: c, s: s, name: typeName}
			}
		}
		srv, err := providersdk.NewServer(&providersdk.Provider[struct{}]{Resources: resources})
		if err != nil {
			t.Fatal(err)
		}
		client := conformance.ServeInProcess(t, srv)
		if _, err := client.Configure(t.Context(), "default", value.NullVal(value.Object(nil))); err != nil {
			t.Fatal(err)
		}
		providers[name] = &engine.Provider{Name: name, Client: client, ConfigID: "default"}
	}
	e.opts = engine.Options{Provider: func(typeName string) (*engine.Provider, error) {
		return providers[providerOf(typeName)], nil
	}}
	return e
}

// providerOf names the provider that serves a type.
func providerOf(typeName string) string {
	if strings.HasSuffix(typeName, ".iam.test") {
		return "iam"
	}
	return "other"
}

func (e *testEnv) cloudOf(typeName string) *cloud {
	if providerOf(typeName) == "iam" {
		return e.iam
	}
	return e.other
}

// record puts an object in the cloud and records it in st, as if fleetrd
// had applied it.
func (e *testEnv) record(t *testing.T, st *engine.State, addr string, attrs map[string]any, dependsOn ...string) value.Value {
	t.Helper()
	typeName, _, _ := strings.Cut(addr, "/")
	s := schemas[typeName]
	v, err := value.FromNative(attrs, s.Type())
	if err != nil {
		t.Fatal(err)
	}
	e.cloudOf(typeName).put(v)
	rs, err := engine.NewResourceState(typeName, s, v, nil, dependsOn)
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources == nil {
		st.Resources = map[string]*engine.ResourceState{}
	}
	st.Resources[addr] = rs
	return v
}

func errorsContain(t *testing.T, err error, want ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; want %q", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("missing error %q", w)
		}
	}
	if t.Failed() {
		t.Logf("errors:\n%v", err)
	}
}
