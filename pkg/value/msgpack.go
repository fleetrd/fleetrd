package value

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/vmihailenco/msgpack/v5"
	"github.com/vmihailenco/msgpack/v5/msgpcode"
)

// MessagePack extension types used by the encoding.
const (
	extUnknown   int8 = 0
	extSensitive int8 = 1
)

// Marshal encodes v as MessagePack for a position of type ty, which must
// accept v's type. The encoding is canonical: equal values always encode to
// the same bytes. See the package documentation for the format.
func Marshal(v Value, ty Type) ([]byte, error) {
	if !v.IsValid() {
		return nil, errors.New("value: cannot marshal invalid value")
	}
	if !ty.Accepts(v.ty) {
		return nil, fmt.Errorf("value: cannot marshal %s as %s", v.ty, ty)
	}
	var buf bytes.Buffer
	enc := msgpack.NewEncoder(&buf)
	if err := encode(enc, v, ty); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mustMarshal(v Value, ty Type) []byte {
	b, err := Marshal(v, ty)
	if err != nil {
		panic(err)
	}
	return b
}

func encode(enc *msgpack.Encoder, v Value, ty Type) error {
	if v.sensitive {
		inner, err := Marshal(v.Unmark(), ty)
		if err != nil {
			return err
		}
		if err := enc.EncodeExtHeader(extSensitive, len(inner)); err != nil {
			return err
		}
		_, err = enc.Writer().Write(inner)
		return err
	}
	if ty.kind == KindDynamic && v.ty.kind != KindDynamic {
		typeJSON, err := v.ty.MarshalJSON()
		if err != nil {
			return err
		}
		if err := enc.EncodeArrayLen(2); err != nil {
			return err
		}
		if err := enc.EncodeString(string(typeJSON)); err != nil {
			return err
		}
		return encode(enc, v, v.ty)
	}
	switch v.state {
	case stateUnknown:
		return enc.EncodeExtHeader(extUnknown, 0)
	case stateNull:
		return enc.EncodeNil()
	}
	switch ty.kind {
	case KindString:
		return enc.EncodeString(v.v.(string))
	case KindNumber:
		r := v.v.(*big.Rat)
		if r.IsInt() && r.Num().IsInt64() {
			return enc.EncodeInt(r.Num().Int64())
		}
		return enc.EncodeString(formatDecimal(r))
	case KindBool:
		return enc.EncodeBool(v.v.(bool))
	case KindList, KindSet:
		elems := v.v.([]Value)
		if err := enc.EncodeArrayLen(len(elems)); err != nil {
			return err
		}
		for _, e := range elems {
			if err := encode(enc, e, *ty.elem); err != nil {
				return err
			}
		}
		return nil
	case KindMap, KindObject:
		m := v.v.(map[string]Value)
		if err := enc.EncodeMapLen(len(m)); err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			if err := enc.EncodeString(k); err != nil {
				return err
			}
			et := ty.elem
			if ty.kind == KindObject {
				at := ty.attrs[k]
				et = &at
			}
			if err := encode(enc, m[k], *et); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("value: cannot marshal known value of type %s", v.ty)
}

// Unmarshal decodes a value of type ty from data, which must hold exactly
// one encoded value. Null and unknown values decode with type ty, except at
// dynamic positions, where the encoding carries the type.
func Unmarshal(data []byte, ty Type) (Value, error) {
	if !ty.IsValid() {
		return Value{}, errors.New("value: cannot unmarshal into invalid type")
	}
	r := bytes.NewReader(data)
	d := &decoder{data: data, r: r, dec: msgpack.NewDecoder(r)}
	v, err := d.decode(ty, nil)
	if err != nil {
		return Value{}, err
	}
	if r.Len() != 0 {
		return Value{}, fmt.Errorf("value: %d unexpected bytes after value", r.Len())
	}
	return v, nil
}

type decoder struct {
	data []byte
	r    *bytes.Reader // read directly by dec, which doesn't buffer a bytes.Reader
	dec  *msgpack.Decoder
}

// DecodeError reports where in a value decoding failed.
type DecodeError struct {
	Path Path
	Err  error
}

func (e *DecodeError) Error() string {
	if len(e.Path) == 0 {
		return "value: " + e.Err.Error()
	}
	return fmt.Sprintf("value: at %s: %v", e.Path, e.Err)
}

func (e *DecodeError) Unwrap() error { return e.Err }

func errAt(path Path, format string, args ...any) error {
	return &DecodeError{Path: slices.Clone(path), Err: fmt.Errorf(format, args...)}
}

// maxValueDepth bounds how deeply values may nest. Dynamic values carry
// their own types, so without a bound hostile input could nest them
// arbitrarily deep.
const maxValueDepth = 256

func (d *decoder) decode(ty Type, path Path) (Value, error) {
	if len(path) > maxValueDepth {
		return Value{}, errAt(path, "value nested deeper than %d levels", maxValueDepth)
	}
	c, err := d.dec.PeekCode()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if msgpcode.IsExt(c) {
		return d.decodeExt(ty, path)
	}
	if c == msgpcode.Nil {
		if err := d.dec.DecodeNil(); err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		return NullVal(ty), nil
	}
	if ty.kind == KindDynamic {
		return d.decodeDynamic(path)
	}
	switch ty.kind {
	case KindString:
		if !msgpcode.IsString(c) {
			return Value{}, errAt(path, "expected a string, found code 0x%02x", c)
		}
		s, err := d.dec.DecodeString()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		if !utf8.ValidString(s) {
			return Value{}, errAt(path, "string is not valid UTF-8")
		}
		return Value{ty: String, v: s}, nil
	case KindNumber:
		return d.decodeNumber(c, path)
	case KindBool:
		if c != msgpcode.True && c != msgpcode.False {
			return Value{}, errAt(path, "expected a bool, found code 0x%02x", c)
		}
		b, err := d.dec.DecodeBool()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		return BoolVal(b), nil
	case KindList, KindSet:
		return d.decodeSeq(ty, path)
	case KindMap, KindObject:
		return d.decodeMap(ty, path)
	}
	return Value{}, errAt(path, "cannot decode type %s", ty)
}

func (d *decoder) decodeExt(ty Type, path Path) (Value, error) {
	id, n, err := d.dec.DecodeExtHeader()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	switch id {
	case extUnknown:
		if n != 0 {
			return Value{}, errAt(path, "unknown value has a %d-byte payload", n)
		}
		return UnknownVal(ty), nil
	case extSensitive:
		before := d.r.Len()
		if n > before {
			return Value{}, errAt(path, "sensitive value is truncated")
		}
		// A second sensitive mark directly inside the first would make the
		// encoding non-canonical. Checking before recursing also stops a
		// long chain of marks from driving the decoder into deep recursion.
		if id, ok := d.peekExtID(); ok && id == extSensitive {
			return Value{}, errAt(path, "value is marked sensitive twice")
		}
		inner, err := d.decode(ty, path)
		if err != nil {
			return Value{}, err
		}
		if before-d.r.Len() != n {
			return Value{}, errAt(path, "sensitive value length doesn't match its contents")
		}
		return inner.MarkSensitive(), nil
	}
	return Value{}, errAt(path, "unsupported extension type %d", id)
}

func (d *decoder) decodeDynamic(path Path) (Value, error) {
	n, err := d.dec.DecodeArrayLen()
	if err != nil {
		return Value{}, errAt(path, "dynamic value: %w", err)
	}
	if n != 2 {
		return Value{}, errAt(path, "dynamic value must be a [type, value] pair")
	}
	c, err := d.dec.PeekCode()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if !msgpcode.IsString(c) {
		return Value{}, errAt(path, "dynamic value's type must be a string")
	}
	typeJSON, err := d.dec.DecodeString()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	ty, err := ParseTypeJSON([]byte(typeJSON))
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if ty.kind == KindDynamic {
		return Value{}, errAt(path, "dynamic value must have a concrete type")
	}
	// The sensitive mark goes outside the [type, value] pair, never inside.
	if id, ok := d.peekExtID(); ok && id == extSensitive {
		return Value{}, errAt(path, "sensitive mark inside a dynamic value")
	}
	return d.decode(ty, path)
}

// peekExtID returns the extension type of the ext header at the decoder's
// position without consuming it, and false if the next value isn't an ext.
func (d *decoder) peekExtID() (int8, bool) {
	rest := d.data[len(d.data)-d.r.Len():]
	if len(rest) == 0 {
		return 0, false
	}
	var at int
	switch c := rest[0]; {
	case msgpcode.IsFixedExt(c):
		at = 1
	case c == msgpcode.Ext8:
		at = 2
	case c == msgpcode.Ext16:
		at = 3
	case c == msgpcode.Ext32:
		at = 5
	default:
		return 0, false
	}
	if at >= len(rest) {
		return 0, false
	}
	return int8(rest[at]), true
}

func (d *decoder) decodeNumber(c byte, path Path) (Value, error) {
	switch {
	case c == msgpcode.Uint64:
		u, err := d.dec.DecodeUint64()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		return Value{ty: Number, v: new(big.Rat).SetInt(new(big.Int).SetUint64(u))}, nil
	case msgpcode.IsFixedNum(c) || c == msgpcode.Uint8 || c == msgpcode.Uint16 || c == msgpcode.Uint32 ||
		c == msgpcode.Int8 || c == msgpcode.Int16 || c == msgpcode.Int32 || c == msgpcode.Int64:
		i, err := d.dec.DecodeInt64()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		return NumberIntVal(i), nil
	case c == msgpcode.Float || c == msgpcode.Double:
		f, err := d.dec.DecodeFloat64()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		r, err := parseDecimal(strconv.FormatFloat(f, 'g', -1, 64))
		if err != nil {
			return Value{}, errAt(path, "number %v is not finite", f)
		}
		return Value{ty: Number, v: r}, nil
	case msgpcode.IsString(c):
		s, err := d.dec.DecodeString()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		r, err := parseDecimal(s)
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		return Value{ty: Number, v: r}, nil
	}
	return Value{}, errAt(path, "expected a number, found code 0x%02x", c)
}

func (d *decoder) decodeSeq(ty Type, path Path) (Value, error) {
	c, err := d.dec.PeekCode()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if !msgpcode.IsFixedArray(c) && c != msgpcode.Array16 && c != msgpcode.Array32 {
		return Value{}, errAt(path, "expected an array, found code 0x%02x", c)
	}
	n, err := d.dec.DecodeArrayLen()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if n > d.r.Len() {
		// Every element takes at least one byte.
		return Value{}, errAt(path, "array of %d elements is truncated", n)
	}
	elems := make([]Value, 0, n)
	for i := range n {
		e, err := d.decode(*ty.elem, path.Index(i))
		if err != nil {
			return Value{}, err
		}
		elems = append(elems, e)
	}
	if ty.kind == KindSet {
		return SetVal(*ty.elem, elems...), nil
	}
	return Value{ty: ty, v: elems}, nil
}

func (d *decoder) decodeMap(ty Type, path Path) (Value, error) {
	c, err := d.dec.PeekCode()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if !msgpcode.IsFixedMap(c) && c != msgpcode.Map16 && c != msgpcode.Map32 {
		return Value{}, errAt(path, "expected a map, found code 0x%02x", c)
	}
	n, err := d.dec.DecodeMapLen()
	if err != nil {
		return Value{}, errAt(path, "%w", err)
	}
	if n > d.r.Len() {
		return Value{}, errAt(path, "map of %d entries is truncated", n)
	}
	m := make(map[string]Value, n)
	for range n {
		c, err := d.dec.PeekCode()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		if !msgpcode.IsString(c) {
			return Value{}, errAt(path, "map key must be a string")
		}
		k, err := d.dec.DecodeString()
		if err != nil {
			return Value{}, errAt(path, "%w", err)
		}
		if !utf8.ValidString(k) {
			return Value{}, errAt(path, "map key is not valid UTF-8")
		}
		if _, dup := m[k]; dup {
			return Value{}, errAt(path, "duplicate key %q", k)
		}
		et := ty.elem
		elemPath := path.Key(k)
		if ty.kind == KindObject {
			at, ok := ty.attrs[k]
			if !ok {
				return Value{}, errAt(path, "unexpected attribute %q", k)
			}
			et = &at
			elemPath = path.Attr(k)
		}
		e, err := d.decode(*et, elemPath)
		if err != nil {
			return Value{}, err
		}
		m[k] = e
	}
	if ty.kind == KindMap {
		return Value{ty: ty, v: m}, nil
	}
	for _, name := range ty.names {
		if _, ok := m[name]; !ok {
			return Value{}, errAt(path, "missing attribute %q", name)
		}
	}
	return ObjectVal(m), nil
}
