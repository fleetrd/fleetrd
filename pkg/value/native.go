package value

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"unicode/utf8"
)

// PathError reports a problem with the value at Path.
type PathError struct {
	Path Path
	Err  error
}

func (e *PathError) Error() string {
	if len(e.Path) == 0 {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s: %v", e.Path, e.Err)
}

func (e *PathError) Unwrap() error { return e.Err }

// FromNative converts data decoded from JSON or YAML into a value of type
// ty. It accepts nil, string, bool, the Go integer and float types,
// json.Number, *big.Rat with a finite decimal form, []any and
// map[string]any. Object attributes missing from a map become null, and
// keys that aren't attributes are an error.
//
// At dynamic positions the type follows the data: a string becomes a
// string, a number a number, a slice a list(dynamic) and a map an object.
func FromNative(x any, ty Type) (Value, error) {
	if !ty.IsValid() {
		return Value{}, fmt.Errorf("value: FromNative with invalid type")
	}
	return fromNative(x, ty, nil)
}

func nativeErr(path Path, format string, args ...any) error {
	return &PathError{Path: slices.Clone(path), Err: fmt.Errorf(format, args...)}
}

func fromNative(x any, ty Type, path Path) (Value, error) {
	if len(path) > maxValueDepth {
		return Value{}, nativeErr(path, "value nested deeper than %d levels", maxValueDepth)
	}
	if x == nil {
		return NullVal(ty), nil
	}
	if ty.kind == KindDynamic {
		ty = inferType(x)
		if !ty.IsValid() {
			return Value{}, nativeErr(path, "unsupported data of type %T", x)
		}
	}
	switch ty.kind {
	case KindString:
		s, ok := x.(string)
		if !ok {
			return Value{}, nativeErr(path, "expected a string, got %s", describe(x))
		}
		if !utf8.ValidString(s) {
			return Value{}, nativeErr(path, "string is not valid UTF-8")
		}
		return StringVal(s), nil
	case KindBool:
		b, ok := x.(bool)
		if !ok {
			return Value{}, nativeErr(path, "expected a bool, got %s", describe(x))
		}
		return BoolVal(b), nil
	case KindNumber:
		v, err := nativeNumber(x)
		if err != nil {
			return Value{}, &PathError{Path: slices.Clone(path), Err: err}
		}
		return v, nil
	case KindList, KindSet:
		xs, ok := x.([]any)
		if !ok {
			return Value{}, nativeErr(path, "expected a list, got %s", describe(x))
		}
		elems := make([]Value, len(xs))
		for i, e := range xs {
			v, err := fromNative(e, *ty.elem, path.Index(i))
			if err != nil {
				return Value{}, err
			}
			elems[i] = v
		}
		if ty.kind == KindSet {
			return SetVal(*ty.elem, elems...), nil
		}
		return ListVal(*ty.elem, elems...), nil
	case KindMap:
		m, ok := x.(map[string]any)
		if !ok {
			return Value{}, nativeErr(path, "expected a map, got %s", describe(x))
		}
		out := make(map[string]Value, len(m))
		for k, e := range m {
			v, err := fromNative(e, *ty.elem, path.Key(k))
			if err != nil {
				return Value{}, err
			}
			out[k] = v
		}
		return MapVal(*ty.elem, out), nil
	case KindObject:
		m, ok := x.(map[string]any)
		if !ok {
			return Value{}, nativeErr(path, "expected an object, got %s", describe(x))
		}
		for _, k := range sortedKeys(m) {
			if _, ok := ty.attrs[k]; !ok {
				return Value{}, nativeErr(path, "unknown attribute %q", k)
			}
		}
		out := make(map[string]Value, len(ty.attrs))
		for _, name := range ty.names {
			v, err := fromNative(m[name], ty.attrs[name], path.Attr(name))
			if err != nil {
				return Value{}, err
			}
			out[name] = v
		}
		return ObjectVal(out), nil
	}
	return Value{}, nativeErr(path, "cannot convert to %s", ty)
}

func inferType(x any) Type {
	switch x := x.(type) {
	case string:
		return String
	case bool:
		return Bool
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
		float32, float64, json.Number, *big.Rat:
		return Number
	case []any:
		return List(Dynamic)
	case map[string]any:
		attrs := make(map[string]Type, len(x))
		for k := range x {
			attrs[k] = Dynamic
		}
		return Object(attrs)
	}
	return Type{}
}

func nativeNumber(x any) (Value, error) {
	switch n := x.(type) {
	case int:
		return NumberIntVal(int64(n)), nil
	case int8:
		return NumberIntVal(int64(n)), nil
	case int16:
		return NumberIntVal(int64(n)), nil
	case int32:
		return NumberIntVal(int64(n)), nil
	case int64:
		return NumberIntVal(n), nil
	case uint, uint8, uint16, uint32, uint64:
		return ParseNumberVal(fmt.Sprint(n))
	case float32:
		return finiteFloat(strconv.FormatFloat(float64(n), 'g', -1, 32))
	case float64:
		return finiteFloat(strconv.FormatFloat(n, 'g', -1, 64))
	case json.Number:
		return ParseNumberVal(string(n))
	case *big.Rat:
		return numberFromRat(n)
	}
	return Value{}, fmt.Errorf("expected a number, got %s", describe(x))
}

func finiteFloat(s string) (Value, error) {
	v, err := ParseNumberVal(s)
	if err != nil {
		return Value{}, fmt.Errorf("number %s is not finite", s)
	}
	return v, nil
}

func describe(x any) string {
	switch x.(type) {
	case string:
		return "a string"
	case bool:
		return "a bool"
	case []any:
		return "a list"
	case map[string]any:
		return "a map"
	}
	if inferType(x).kind == KindNumber {
		return "a number"
	}
	return fmt.Sprintf("%T", x)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
