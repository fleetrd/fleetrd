// Package plan computes what will happen to infrastructure. This file holds
// the generic planner, which providers run (through the provider SDK) to
// turn a resource's schema rules into an action and a planned state without
// any resource-specific code.
package plan

import (
	"errors"
	"fmt"

	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// Action is what applying a plan does to one resource.
type Action uint8

// The actions, in the order a plan summary lists them.
const (
	ActionNoop Action = iota + 1
	ActionCreate
	ActionUpdate
	ActionReplace
	ActionDelete
)

func (a Action) String() string {
	switch a {
	case ActionNoop:
		return "no-op"
	case ActionCreate:
		return "create"
	case ActionUpdate:
		return "update"
	case ActionReplace:
		return "replace"
	case ActionDelete:
		return "delete"
	}
	return fmt.Sprintf("Action(%d)", uint8(a))
}

// ResourceInput is what the generic planner needs to plan one resource.
type ResourceInput struct {
	Schema *schema.Schema

	// Observed is the resource's live state from the provider's Read, or
	// null if it doesn't exist. Plans are computed against live state, so
	// drift since the last run is part of the plan.
	Observed value.Value

	// Desired is the resource's configuration, or null if it should be
	// deleted. It may contain unknown values that come from other
	// resources not yet created.
	Desired value.Value

	// WriteOnly holds digests of the write-only values last applied.
	WriteOnly WriteOnlyDigests
}

// ResourcePlan is the planner's result for one resource.
type ResourcePlan struct {
	Action Action

	// Planned is the state the resource should have after apply, with
	// unknown values for anything only the provider can decide. It is null
	// when the resource is deleted. Write-only attributes are always null.
	Planned value.Value

	// RequiresReplace lists the changed attributes that force replacement.
	RequiresReplace []value.Path

	// WriteOnlyChanged lists the write-only attributes whose values will be
	// sent to the provider. Their values never appear in Planned.
	WriteOnlyChanged []string
}

// PlanResource plans one resource from its schema rules:
//
//   - A resource that doesn't exist is created, and one with no
//     configuration is deleted.
//   - Required and optional attributes take their configured values, after
//     defaults.
//   - Computed attributes keep their live values, or are unknown when the
//     resource is created or replaced and the configuration doesn't set them.
//   - A change to a create-only attribute replaces the resource.
//   - Values that the attribute's normalizer finds equivalent to the live
//     value are not changes.
//   - Write-only attributes change when the digest of their configured value
//     differs from the digest recorded at the last apply.
func PlanResource(in ResourceInput) (*ResourcePlan, error) {
	s := in.Schema
	if s == nil {
		return nil, errors.New("plan: no schema")
	}
	ty := s.Type()
	for name, v := range map[string]value.Value{"observed state": in.Observed, "configuration": in.Desired} {
		if !v.IsValid() || !ty.Accepts(v.Type()) {
			return nil, fmt.Errorf("plan: %s of type %s doesn't fit the schema type %s", name, v.Type(), ty)
		}
	}
	if !in.Observed.IsNull() && !in.Observed.IsWhollyKnown() {
		return nil, errors.New("plan: observed state must be wholly known")
	}

	if in.Desired.IsNull() {
		if in.Observed.IsNull() {
			return &ResourcePlan{Action: ActionNoop, Planned: value.NullVal(ty)}, nil
		}
		return &ResourcePlan{Action: ActionDelete, Planned: value.NullVal(ty)}, nil
	}
	if err := s.ValidateConfig(in.Desired); err != nil {
		return nil, err
	}
	cfg := s.ApplyDefaults(in.Desired)

	if in.Observed.IsNull() {
		return planCreate(s, cfg, ActionCreate, nil), nil
	}

	obs := in.Observed
	attrs := make(map[string]value.Value, len(s.Attributes))
	var replace []value.Path
	var writeOnly []string
	changed := false
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		c, o := cfg.Attr(name), obs.Attr(name)
		path := value.Path{}.Attr(name)
		switch {
		case a.WriteOnly:
			attrs[name] = value.NullVal(a.Type)
			if in.WriteOnly.Changed(name, c) {
				changed = true
				writeOnly = append(writeOnly, name)
				if a.CreateOnly {
					replace = append(replace, path)
				}
			}
		case a.Computed && (!a.Optional || c.IsNull()):
			// Set by the provider, or optional and left to the provider.
			attrs[name] = o
		default:
			p := c
			if a.Normalizer.Equivalent(o, c) {
				p = o
			}
			attrs[name] = p
			if !p.IsWhollyKnown() || !p.UnmarkDeep().Equal(o.UnmarkDeep()) {
				changed = true
				if a.CreateOnly {
					replace = append(replace, path)
				}
			}
		}
	}

	if len(replace) > 0 {
		return planCreate(s, cfg, ActionReplace, replace), nil
	}
	action := ActionNoop
	if changed {
		action = ActionUpdate
	}
	return &ResourcePlan{
		Action:           action,
		Planned:          s.MarkSensitive(value.ObjectVal(attrs)),
		WriteOnlyChanged: writeOnly,
	}, nil
}

// planCreate plans a new resource: the configuration, with unknown values
// for whatever the provider computes.
func planCreate(s *schema.Schema, cfg value.Value, action Action, replace []value.Path) *ResourcePlan {
	attrs := make(map[string]value.Value, len(s.Attributes))
	var writeOnly []string
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		c := cfg.Attr(name)
		switch {
		case a.WriteOnly:
			attrs[name] = value.NullVal(a.Type)
			if !c.IsNull() {
				writeOnly = append(writeOnly, name)
			}
		case a.Computed && c.IsNull():
			attrs[name] = value.UnknownVal(a.Type)
		default:
			attrs[name] = c
		}
	}
	return &ResourcePlan{
		Action:           action,
		Planned:          s.MarkSensitive(value.ObjectVal(attrs)),
		RequiresReplace:  replace,
		WriteOnlyChanged: writeOnly,
	}
}
