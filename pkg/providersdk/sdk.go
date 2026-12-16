// Package providersdk is the kit for writing fleetrd providers in Go.
//
// A provider author describes each resource type with a schema and
// implements Read, Create, Update and Delete. The SDK supplies the rest of
// the provider protocol: it plans with the generic planner from package
// plan, keeps track of write-only values, redacts sensitive attributes and
// serves everything over gRPC. Resources with unusual behavior can adjust
// the generic plan by implementing PlanModifier.
//
// A provider's main function is one line:
//
//	func main() { providersdk.Serve(myprovider.New()) }
package providersdk

import (
	"context"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Provider is a provider built with the SDK. C is the client type that
// Configure returns, such as a cloud API client; each resource call
// receives the client of the configuration the engine named.
type Provider[C any] struct {
	// ConfigSchema describes the provider's own configuration. Nil means it
	// takes none.
	ConfigSchema *schema.Schema

	// Configure builds a client from a provider configuration. Nil means
	// resources receive the zero C.
	Configure func(ctx context.Context, config value.Value) (C, error)

	// Resources maps type names, such as Bucket.s3.aws, to their
	// implementations.
	Resources map[string]Resource[C]
}

// Resource implements one resource type. Values passed in and returned are
// objects of the schema's type. Errors may be value.PathError values, or
// errors.Join of them, to point at the attributes they concern.
type Resource[C any] interface {
	Schema() *schema.Schema

	// Read returns the live state, or a null State if the resource no
	// longer exists. Write-only attributes can be left null: they are never
	// read back.
	Read(ctx context.Context, client C, req ReadRequest) (ReadResponse, error)

	// Create makes the resource. The returned state must match every known
	// value of req.Planned and fill in every unknown one.
	Create(ctx context.Context, client C, req CreateRequest) (CreateResponse, error)

	// Update changes the resource in place, with the same rule as Create
	// for the returned state.
	Update(ctx context.Context, client C, req UpdateRequest) (UpdateResponse, error)

	// Delete removes the resource. Deleting one that is already gone must
	// succeed.
	Delete(ctx context.Context, client C, req DeleteRequest) error
}

// ReadRequest asks for a resource's live state.
type ReadRequest struct {
	State   value.Value // the last recorded state
	Private []byte      // the provider's private data from the last call
}

// ReadResponse is a resource's live state.
type ReadResponse struct {
	State   value.Value
	Private []byte
}

// CreateRequest asks for a new resource.
type CreateRequest struct {
	Config  value.Value // wholly known, with defaults applied and write-only values included
	Planned value.Value // the planned state, with unknown computed values
}

// CreateResponse is the state of a new resource.
type CreateResponse struct {
	State   value.Value
	Private []byte
}

// UpdateRequest asks for an in-place change.
type UpdateRequest struct {
	Prior   value.Value // the state before the change
	Config  value.Value // wholly known, with defaults applied and write-only values included
	Planned value.Value
	Private []byte

	// WriteOnlyChanged lists the write-only attributes whose values in
	// Config differ from the ones last applied.
	WriteOnlyChanged []string
}

// UpdateResponse is a resource's state after an update.
type UpdateResponse struct {
	State   value.Value
	Private []byte
}

// DeleteRequest asks for a resource to be removed.
type DeleteRequest struct {
	State   value.Value
	Private []byte
}

// PlanModifier is implemented by resources that need to adjust the generic
// planner's result, for example to mark an attribute that changes on every
// update as unknown.
type PlanModifier[C any] interface {
	ModifyPlan(ctx context.Context, client C, req ModifyPlanRequest, p *plan.ResourcePlan) error
}

// ModifyPlanRequest gives a PlanModifier the planner's inputs.
type ModifyPlanRequest struct {
	Prior    value.Value
	Observed value.Value
	Desired  value.Value
	Private  []byte
}

// Importer is implemented by resources that can adopt existing objects.
type Importer[C any] interface {
	Import(ctx context.Context, client C, id string) (ImportResponse, error)
}

// ImportResponse is the state of an adopted object.
type ImportResponse struct {
	State   value.Value
	Private []byte
}

// ConfigValidator is implemented by resources with configuration rules
// beyond what the schema expresses.
type ConfigValidator interface {
	ValidateConfig(ctx context.Context, config value.Value) error
}

// StateUpgrader is implemented by resources whose schema version has
// increased. It converts state written under an older version, encoded
// against that version's type, to the current schema's type.
type StateUpgrader interface {
	UpgradeState(ctx context.Context, version int64, raw []byte) (value.Value, error)
}
