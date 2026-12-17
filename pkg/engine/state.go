package engine

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// State is what fleetrd recorded about a Stack's resources when they were
// last applied.
type State struct {
	// Resources holds each resource's record by address.
	Resources map[string]*ResourceState
}

// ResourceState is the record of one resource.
type ResourceState struct {
	Type string

	// SchemaVersion is the version of the type's schema the state was
	// written under, and Raw the state encoded against that version's
	// type. A provider whose schema has moved on upgrades it before use.
	SchemaVersion int64
	Raw           []byte

	// Private is the provider's private data for the resource.
	Private []byte

	// DependsOn lists the resources it took values from when it was
	// applied, so that it can be deleted in order once its manifest is
	// gone.
	DependsOn []string

	// Retain keeps the object in place when its manifest is removed:
	// fleetrd forgets it rather than deleting it. It is the Retain of the
	// revision's resource as last applied.
	Retain bool
}

// NewResourceState records state, as a provider returned it for a
// resource of type typeName, whose schema is s.
func NewResourceState(typeName string, s *schema.Schema, state value.Value, private []byte, dependsOn []string) (*ResourceState, error) {
	if state.IsNull() || !state.IsWhollyKnown() {
		return nil, fmt.Errorf("engine: recorded state of a %s must be known and not null", typeName)
	}
	raw, err := value.Marshal(state, s.Type())
	if err != nil {
		return nil, fmt.Errorf("engine: recording a %s: %w", typeName, err)
	}
	deps := slices.Clone(dependsOn)
	slices.Sort(deps)
	return &ResourceState{
		Type:          typeName,
		SchemaVersion: s.Version,
		Raw:           raw,
		Private:       slices.Clone(private),
		DependsOn:     slices.Compact(deps),
	}, nil
}

// decode returns the recorded state under the provider's current schema s,
// asking the provider to upgrade it if it was written under an older one.
func (rs *ResourceState) decode(ctx context.Context, p *Provider, s *schema.Schema) (value.Value, error) {
	if rs.SchemaVersion == s.Version {
		v, err := value.Unmarshal(rs.Raw, s.Type())
		if err != nil {
			return value.Value{}, fmt.Errorf("recorded state: %w", err)
		}
		return v, nil
	}
	res, err := p.Client.UpgradeState(ctx, rs.Type, rs.SchemaVersion, rs.Raw)
	if err != nil {
		return value.Value{}, fmt.Errorf("upgrading recorded state from schema version %d: %w", rs.SchemaVersion, err)
	}
	if res.State.IsNull() {
		return value.Value{}, fmt.Errorf("upgrading recorded state from schema version %d returned no state", rs.SchemaVersion)
	}
	return res.State, nil
}

// DeposedSuffix ends the address of a record kept for an old object that
// a create-before-delete replacement has replaced but not yet deleted,
// such as Role.iam.aws/app#deposed. If the run stops before deleting it,
// the next plan does. Resource names can't contain '#', so the address
// can't belong to a resource.
const DeposedSuffix = "#deposed"

func (rs *ResourceState) clone() *ResourceState {
	if rs == nil {
		return nil
	}
	out := *rs
	out.Raw = slices.Clone(rs.Raw)
	out.Private = slices.Clone(rs.Private)
	out.DependsOn = slices.Clone(rs.DependsOn)
	return &out
}

func (rs *ResourceState) equal(o *ResourceState) bool {
	if rs == nil || o == nil {
		return rs == o
	}
	return rs.Type == o.Type && rs.SchemaVersion == o.SchemaVersion &&
		bytes.Equal(rs.Raw, o.Raw) && bytes.Equal(rs.Private, o.Private) &&
		slices.Equal(rs.DependsOn, o.DependsOn) && rs.Retain == o.Retain
}

// Store keeps a Stack's recorded state. Apply records each change in it as
// soon as the change is made, so a run that stops part way still leaves a
// record of everything it did.
type Store interface {
	// Load returns the recorded state, which the caller may change.
	Load(ctx context.Context) (*State, error)

	// Record changes several records at once: each address in records
	// gets its new record, or loses its record if the new one is nil.
	Record(ctx context.Context, records map[string]*ResourceState) error
}

// MemoryStore is a Store that keeps state in memory.
type MemoryStore struct {
	mu        sync.Mutex
	resources map[string]*ResourceState
}

// NewMemoryStore returns a store that starts with a copy of st, which may
// be nil.
func NewMemoryStore(st *State) *MemoryStore {
	m := &MemoryStore{resources: map[string]*ResourceState{}}
	if st != nil {
		for addr, rs := range st.Resources {
			m.resources[addr] = rs.clone()
		}
	}
	return m
}

// Load returns a copy of the recorded state.
func (m *MemoryStore) Load(context.Context) (*State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &State{Resources: make(map[string]*ResourceState, len(m.resources))}
	for addr, rs := range m.resources {
		st.Resources[addr] = rs.clone()
	}
	return st, nil
}

// Record changes the records, all at once.
func (m *MemoryStore) Record(_ context.Context, records map[string]*ResourceState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for addr, rs := range records {
		if rs == nil {
			delete(m.resources, addr)
		} else {
			m.resources[addr] = rs.clone()
		}
	}
	return nil
}
