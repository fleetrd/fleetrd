// Package wire converts between fleetrd's Go types and the provider
// protocol's protobuf messages. The provider SDK and the provider host both
// use it, so the two sides can't drift apart.
package wire

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fleetrd/fleetrd/pkg/plan"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
	pb "github.com/fleetrd/fleetrd/proto/fleetrd/provider/v1"
)

// EncodeValue encodes v for a field documented as type ty.
func EncodeValue(v value.Value, ty value.Type) (*pb.DynamicValue, error) {
	b, err := value.Marshal(v, ty)
	if err != nil {
		return nil, err
	}
	return &pb.DynamicValue{Msgpack: b}, nil
}

// DecodeValue decodes a field documented as type ty. An unset field is
// null.
func DecodeValue(dv *pb.DynamicValue, ty value.Type) (value.Value, error) {
	if dv == nil || len(dv.GetMsgpack()) == 0 {
		return value.NullVal(ty), nil
	}
	return value.Unmarshal(dv.GetMsgpack(), ty)
}

// EncodePath converts a value path to its protobuf form.
func EncodePath(p value.Path) *pb.AttributePath {
	out := &pb.AttributePath{}
	for _, s := range p {
		step := &pb.AttributePath_Step{}
		if name, ok := s.AttrName(); ok {
			step.Selector = &pb.AttributePath_Step_Attribute{Attribute: name}
		} else if key, ok := s.MapKey(); ok {
			step.Selector = &pb.AttributePath_Step_Key{Key: key}
		} else if i, ok := s.ListIndex(); ok {
			step.Selector = &pb.AttributePath_Step_Index{Index: int64(i)}
		}
		out.Steps = append(out.Steps, step)
	}
	return out
}

// DecodePath converts a protobuf path to a value path.
func DecodePath(p *pb.AttributePath) (value.Path, error) {
	var out value.Path
	for _, s := range p.GetSteps() {
		switch sel := s.GetSelector().(type) {
		case *pb.AttributePath_Step_Attribute:
			out = out.Attr(sel.Attribute)
		case *pb.AttributePath_Step_Key:
			out = out.Key(sel.Key)
		case *pb.AttributePath_Step_Index:
			if sel.Index < 0 || int64(int(sel.Index)) != sel.Index {
				return nil, fmt.Errorf("wire: list index %d out of range", sel.Index)
			}
			out = out.Index(int(sel.Index))
		default:
			return nil, errors.New("wire: path step with no selector")
		}
	}
	return out, nil
}

// EncodeSchema converts a schema to its protobuf form. Attributes are
// sorted by name.
func EncodeSchema(s *schema.Schema) (*pb.Schema, error) {
	if s == nil {
		return nil, nil
	}
	out := &pb.Schema{Version: s.Version, Description: s.Description}
	for _, name := range s.AttributeNames() {
		a := s.Attributes[name]
		ty, err := a.Type.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("wire: attribute %q: %w", name, err)
		}
		pa := &pb.Attribute{
			Name:        name,
			Type:        string(ty),
			Description: a.Description,
			Required:    a.Required,
			Optional:    a.Optional,
			Computed:    a.Computed,
			CreateOnly:  a.CreateOnly,
			WriteOnly:   a.WriteOnly,
			Sensitive:   a.Sensitive,
		}
		if a.Default.IsValid() {
			if pa.DefaultValue, err = EncodeValue(a.Default, a.Type); err != nil {
				return nil, fmt.Errorf("wire: attribute %q default: %w", name, err)
			}
		}
		if a.Normalizer != nil {
			pa.Normalizer = a.Normalizer.Name
		}
		out.Attributes = append(out.Attributes, pa)
	}
	return out, nil
}

// DecodeSchema converts a protobuf schema and validates it. Normalizers
// fleetrd doesn't know keep their name but compare values exactly, since
// only the provider can apply them.
func DecodeSchema(ps *pb.Schema) (*schema.Schema, error) {
	if ps == nil {
		return nil, nil
	}
	s := &schema.Schema{Version: ps.GetVersion(), Description: ps.GetDescription(), Attributes: map[string]*schema.Attribute{}}
	for _, pa := range ps.GetAttributes() {
		name := pa.GetName()
		if _, dup := s.Attributes[name]; dup {
			return nil, fmt.Errorf("wire: duplicate attribute %q", name)
		}
		ty, err := value.ParseTypeJSON([]byte(pa.GetType()))
		if err != nil {
			return nil, fmt.Errorf("wire: attribute %q: %w", name, err)
		}
		a := &schema.Attribute{
			Type:        ty,
			Description: pa.GetDescription(),
			Required:    pa.GetRequired(),
			Optional:    pa.GetOptional(),
			Computed:    pa.GetComputed(),
			CreateOnly:  pa.GetCreateOnly(),
			WriteOnly:   pa.GetWriteOnly(),
			Sensitive:   pa.GetSensitive(),
		}
		if pa.GetDefaultValue() != nil {
			if a.Default, err = DecodeValue(pa.GetDefaultValue(), ty); err != nil {
				return nil, fmt.Errorf("wire: attribute %q default: %w", name, err)
			}
		}
		if n := pa.GetNormalizer(); n != "" {
			a.Normalizer = schema.BuiltinNormalizers[n]
			if a.Normalizer == nil {
				a.Normalizer = &schema.Normalizer{Name: n, Normalize: unknownNormalizer(n)}
			}
		}
		s.Attributes[name] = a
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

func unknownNormalizer(name string) func(value.Value) (value.Value, error) {
	return func(value.Value) (value.Value, error) {
		return value.Value{}, fmt.Errorf("normalizer %q is only known to the provider", name)
	}
}

var actions = map[plan.Action]pb.Action{
	plan.ActionNoop:    pb.Action_ACTION_NOOP,
	plan.ActionCreate:  pb.Action_ACTION_CREATE,
	plan.ActionUpdate:  pb.Action_ACTION_UPDATE,
	plan.ActionReplace: pb.Action_ACTION_REPLACE,
	plan.ActionDelete:  pb.Action_ACTION_DELETE,
}

// EncodeAction converts a plan action to its protobuf form.
func EncodeAction(a plan.Action) pb.Action { return actions[a] }

// DecodeAction converts a protobuf action.
func DecodeAction(a pb.Action) (plan.Action, error) {
	for k, v := range actions {
		if v == a {
			return k, nil
		}
	}
	return 0, fmt.Errorf("wire: invalid action %v", a)
}

// Severity is how serious a diagnostic is.
type Severity uint8

// The severities.
const (
	SeverityError Severity = iota + 1
	SeverityWarning
)

// Diagnostic is a problem a provider reports, decoded.
type Diagnostic struct {
	Severity Severity
	Summary  string
	Detail   string
	Path     value.Path
}

func (d Diagnostic) Error() string {
	var b strings.Builder
	if len(d.Path) > 0 {
		b.WriteString(d.Path.String())
		b.WriteString(": ")
	}
	b.WriteString(d.Summary)
	if d.Detail != "" {
		b.WriteString(": ")
		b.WriteString(d.Detail)
	}
	return b.String()
}

// ErrorDiagnostics turns an error into error diagnostics, one for each
// error joined into it. A value.PathError becomes a diagnostic about that
// attribute.
func ErrorDiagnostics(err error) []*pb.Diagnostic {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []*pb.Diagnostic
		for _, e := range joined.Unwrap() {
			out = append(out, ErrorDiagnostics(e)...)
		}
		return out
	}
	d := &pb.Diagnostic{Severity: pb.Severity_SEVERITY_ERROR, Summary: err.Error()}
	var pe *value.PathError
	if errors.As(err, &pe) {
		d.Summary = pe.Err.Error()
		d.Attribute = EncodePath(pe.Path)
	}
	return []*pb.Diagnostic{d}
}

// DecodeDiagnostics splits protobuf diagnostics into warnings and an error
// that joins every error diagnostic, or nil if there are none.
func DecodeDiagnostics(ds []*pb.Diagnostic) (warnings []Diagnostic, err error) {
	var errs []error
	for _, pd := range ds {
		path, perr := DecodePath(pd.GetAttribute())
		if perr != nil {
			path = nil
		}
		d := Diagnostic{Summary: pd.GetSummary(), Detail: pd.GetDetail(), Path: path}
		switch pd.GetSeverity() {
		case pb.Severity_SEVERITY_WARNING:
			d.Severity = SeverityWarning
			warnings = append(warnings, d)
		default:
			// Treat unspecified severities as errors: failing loudly is
			// safer than ignoring a problem.
			d.Severity = SeverityError
			errs = append(errs, d)
		}
	}
	return slices.Clip(warnings), errors.Join(errs...)
}

// Environment variables through which fleetrd tells a provider plugin it
// starts how to serve: the unix socket to listen on, and the protocol
// version to speak.
const (
	EnvSocket       = "FLEETRD_PROVIDER_SOCKET"
	EnvProtocol     = "FLEETRD_PROVIDER_PROTOCOL"
	ProtocolVersion = "1"
)
