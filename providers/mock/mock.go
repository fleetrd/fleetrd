// Package mock is an in-memory cloud for building and testing fleetrd
// without real infrastructure. The engine, controllers and CLI are built
// against it before any AWS code exists.
//
// Resource types are configurable: tests pass schemas with whatever mix of
// required, create-only, computed and write-only attributes they need. The
// only rule is that every type has a computed string attribute named id,
// which the mock assigns. Computed attributes the configuration leaves
// unset get generated values. Latency, failures and read-only credentials
// can be set through the provider configuration.
package mock

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// ThingType is the type name of the default resource type.
const ThingType = "Thing.mock"

// ThingSchema returns the schema of the default resource type, which uses
// every attribute rule.
func ThingSchema() *schema.Schema {
	return &schema.Schema{
		Version:     1,
		Description: "A mock resource that exercises every attribute rule.",
		Attributes: map[string]*schema.Attribute{
			"id":       {Type: value.String, Computed: true, Description: "Assigned by the mock cloud."},
			"name":     {Type: value.String, Required: true, CreateOnly: true, Description: "Changing it replaces the thing."},
			"size":     {Type: value.Number, Optional: true, Default: value.NumberIntVal(1)},
			"tags":     {Type: value.Map(value.String), Optional: true},
			"zone":     {Type: value.String, Optional: true, Computed: true, Description: "Chosen by the mock cloud if not set."},
			"password": {Type: value.String, Optional: true, WriteOnly: true, Sensitive: true},
			"policy":   {Type: value.String, Optional: true, Normalizer: schema.JSON, Description: "A JSON document."},
		},
	}
}

func configSchema() *schema.Schema {
	return &schema.Schema{
		Attributes: map[string]*schema.Attribute{
			"latency": {Type: value.String, Optional: true, Description: "Delay added to every call, as a Go duration such as 200ms."},
			"failOn": {Type: value.Set(value.String), Optional: true,
				Description: "Operations that fail, as <operation>:<type>, such as create:Thing.mock. Operations are plan, read, create, update, delete and import."},
			"readOnly": {Type: value.Bool, Optional: true,
				Description: "Acts like read-only cloud credentials: create, update and delete fail."},
		},
	}
}

// Options configures New.
type Options struct {
	// Types maps type names to schemas. Nil serves ThingType only.
	Types map[string]*schema.Schema

	// Cloud holds the mock's objects. Nil makes a new, empty cloud. Tests
	// pass their own to inspect it or to change objects behind fleetrd's
	// back.
	Cloud *Cloud
}

// New returns the mock provider.
func New(opts Options) (*providersdk.Provider[*Client], error) {
	types := opts.Types
	if types == nil {
		types = map[string]*schema.Schema{ThingType: ThingSchema()}
	}
	cloud := opts.Cloud
	if cloud == nil {
		cloud = NewCloud()
	}
	p := &providersdk.Provider[*Client]{
		ConfigSchema: configSchema(),
		Configure: func(_ context.Context, cfg value.Value) (*Client, error) {
			return newClient(cloud, cfg)
		},
		Resources: map[string]providersdk.Resource[*Client]{},
	}
	for name, s := range types {
		id, ok := s.Attributes["id"]
		if !ok || !id.Computed || id.Optional || !id.Type.Equal(value.String) {
			return nil, fmt.Errorf("mock: %s needs a computed string attribute named id", name)
		}
		p.Resources[name] = &resource{typeName: name, schema: s}
	}
	return p, nil
}

// Cloud is the mock's in-memory store. It is safe for concurrent use.
type Cloud struct {
	mu      sync.Mutex
	objects map[string]map[string]value.Value // type name, then ID
	nextID  int
}

// NewCloud returns an empty cloud.
func NewCloud() *Cloud {
	return &Cloud{objects: map[string]map[string]value.Value{}}
}

// Get returns an object as the cloud stores it, write-only values
// included, so tests can check what was sent.
func (c *Cloud) Get(typeName, id string) (value.Value, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.objects[typeName][id]
	return v, ok
}

// Put stores an object, as if changed outside fleetrd.
func (c *Cloud) Put(typeName, id string, v value.Value) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.objects[typeName] == nil {
		c.objects[typeName] = map[string]value.Value{}
	}
	c.objects[typeName][id] = v
}

// Remove deletes an object, as if deleted outside fleetrd.
func (c *Cloud) Remove(typeName, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.objects[typeName], id)
}

func (c *Cloud) newID() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	return c.nextID
}

// Client is what the mock's resources receive for one configuration.
type Client struct {
	cloud    *Cloud
	latency  time.Duration
	failOn   map[string]bool
	readOnly bool
}

func newClient(cloud *Cloud, cfg value.Value) (*Client, error) {
	c := &Client{cloud: cloud, failOn: map[string]bool{}}
	if l := cfg.Attr("latency"); !l.IsNull() {
		d, err := time.ParseDuration(l.AsString())
		if err != nil || d < 0 {
			return nil, &value.PathError{Path: value.Path{}.Attr("latency"), Err: fmt.Errorf("not a duration: %q", l.AsString())}
		}
		c.latency = d
	}
	if f := cfg.Attr("failOn"); !f.IsNull() {
		for _, op := range f.Elements() {
			c.failOn[op.AsString()] = true
		}
	}
	if ro := cfg.Attr("readOnly"); !ro.IsNull() {
		c.readOnly = ro.AsBool()
	}
	return c, nil
}

// writes are the operations read-only credentials can't perform.
var writes = map[string]bool{"create": true, "update": true, "delete": true}

// call applies the configured latency, failures and credentials to one
// operation.
func (c *Client) call(ctx context.Context, op, typeName string) error {
	if c.latency > 0 {
		t := time.NewTimer(c.latency)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	if c.failOn[op+":"+typeName] {
		return fmt.Errorf("mock: injected failure for %s of %s", op, typeName)
	}
	if c.readOnly && writes[op] {
		return fmt.Errorf("mock: read-only credentials can't %s %s", op, typeName)
	}
	return nil
}

type resource struct {
	typeName string
	schema   *schema.Schema
}

func (r *resource) Schema() *schema.Schema { return r.schema }

func (r *resource) Read(ctx context.Context, c *Client, req providersdk.ReadRequest) (providersdk.ReadResponse, error) {
	if err := c.call(ctx, "read", r.typeName); err != nil {
		return providersdk.ReadResponse{}, err
	}
	v, ok := c.cloud.Get(r.typeName, req.State.Attr("id").AsString())
	if !ok {
		return providersdk.ReadResponse{State: value.NullVal(r.schema.Type())}, nil
	}
	return providersdk.ReadResponse{State: v}, nil
}

func (r *resource) Create(ctx context.Context, c *Client, req providersdk.CreateRequest) (providersdk.CreateResponse, error) {
	if err := c.call(ctx, "create", r.typeName); err != nil {
		return providersdk.CreateResponse{}, err
	}
	n := c.cloud.newID()
	kind, _, _ := strings.Cut(r.typeName, ".")
	attrs := req.Config.UnmarkDeep().AttrsMap()
	for name, a := range r.schema.Attributes {
		if a.Computed && attrs[name].IsNull() {
			attrs[name] = generate(name, a.Type, n)
		}
	}
	attrs["id"] = value.StringVal(fmt.Sprintf("%s-%d", strings.ToLower(kind), n))
	v := value.ObjectVal(attrs)
	c.cloud.Put(r.typeName, attrs["id"].AsString(), v)
	return providersdk.CreateResponse{State: v}, nil
}

func (r *resource) Update(ctx context.Context, c *Client, req providersdk.UpdateRequest) (providersdk.UpdateResponse, error) {
	if err := c.call(ctx, "update", r.typeName); err != nil {
		return providersdk.UpdateResponse{}, err
	}
	id := req.Prior.Attr("id").AsString()
	stored, ok := c.cloud.Get(r.typeName, id)
	if !ok {
		return providersdk.UpdateResponse{}, fmt.Errorf("mock: %s %s no longer exists", r.typeName, id)
	}
	attrs := req.Config.UnmarkDeep().AttrsMap()
	for name, a := range r.schema.Attributes {
		switch {
		case a.Computed && attrs[name].IsNull():
			attrs[name] = stored.Attr(name)
		case a.WriteOnly && !slices.Contains(req.WriteOnlyChanged, name):
			attrs[name] = stored.Attr(name)
		}
	}
	v := value.ObjectVal(attrs)
	c.cloud.Put(r.typeName, id, v)
	return providersdk.UpdateResponse{State: v}, nil
}

func (r *resource) Delete(ctx context.Context, c *Client, req providersdk.DeleteRequest) error {
	if err := c.call(ctx, "delete", r.typeName); err != nil {
		return err
	}
	c.cloud.Remove(r.typeName, req.State.Attr("id").AsString())
	return nil
}

func (r *resource) Import(ctx context.Context, c *Client, id string) (providersdk.ImportResponse, error) {
	if err := c.call(ctx, "import", r.typeName); err != nil {
		return providersdk.ImportResponse{}, err
	}
	v, ok := c.cloud.Get(r.typeName, id)
	if !ok {
		return providersdk.ImportResponse{State: value.NullVal(r.schema.Type())}, nil
	}
	return providersdk.ImportResponse{State: v}, nil
}

// ModifyPlan leaves the generic plan alone, but lets tests inject latency
// and failures into planning.
func (r *resource) ModifyPlan(ctx context.Context, c *Client, _ providersdk.ModifyPlanRequest, _ *plan.ResourcePlan) error {
	return c.call(ctx, "plan", r.typeName)
}

// generate makes a value for a computed attribute the configuration left
// unset.
func generate(name string, ty value.Type, n int) value.Value {
	switch ty.Kind() {
	case value.KindString:
		return value.StringVal(fmt.Sprintf("%s-%d", strings.ToLower(name), n))
	case value.KindNumber:
		return value.NumberIntVal(int64(n))
	case value.KindBool:
		return value.BoolVal(false)
	case value.KindList:
		return value.ListVal(ty.Elem())
	case value.KindSet:
		return value.SetVal(ty.Elem())
	case value.KindMap:
		return value.MapVal(ty.Elem(), nil)
	}
	return value.NullVal(ty)
}
