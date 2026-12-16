package value

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"testing"
)

// FuzzRoundTrip builds a type and a value from the fuzzer's bytes and checks
// that encoding then decoding gives back the same value, and that encoding
// is a fixed point.
func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{4, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{7, 3, 0, 1, 2, 3, 0, 9, 9, 9, 1, 2, 3})
	f.Add([]byte{3, 6, 2, 5, 0, 200, 100, 50, 7, 1, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		g := &gen{b: data}
		ty := g.genType(0)
		v := g.genValue(ty, 0)
		b, err := Marshal(v, ty)
		if err != nil {
			t.Fatalf("Marshal(%v, %s): %v", v, ty, err)
		}
		got, err := Unmarshal(b, ty)
		if err != nil {
			t.Fatalf("Unmarshal(%x, %s): %v", b, ty, err)
		}
		if !got.Equal(v) {
			t.Fatalf("round trip of %v as %s gave %v", v, ty, got)
		}
		b2, err := Marshal(got, ty)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, b2) {
			t.Fatalf("encoding isn't stable: %x then %x", b, b2)
		}
	})
}

var fuzzTypes = []Type{
	String, Number, Bool, Dynamic,
	List(Dynamic),
	Set(String),
	Map(Number),
	Object(map[string]Type{"a": String, "b": List(Number), "c": Dynamic}),
	List(Object(map[string]Type{"x": Set(Dynamic)})),
}

// FuzzUnmarshal feeds arbitrary bytes to the decoder. It must never panic,
// and anything it accepts must re-encode canonically: decoding the
// canonical bytes gives the same value, and encoding that again gives the
// same bytes.
func FuzzUnmarshal(f *testing.F) {
	for i, s := range []string{"c0", "c70000", "d501a178", "92a822737472696e6722a178", "82a16101a16202", "93c3c2c0"} {
		b, err := hex.DecodeString(s)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(byte(i), b)
	}
	f.Fuzz(func(t *testing.T, which byte, data []byte) {
		ty := fuzzTypes[int(which)%len(fuzzTypes)]
		v, err := Unmarshal(data, ty)
		if err != nil {
			return
		}
		b, err := Marshal(v, ty)
		if err != nil {
			t.Fatalf("decoded %v but can't encode it: %v", v, err)
		}
		v2, err := Unmarshal(b, ty)
		if err != nil {
			t.Fatalf("can't decode canonical bytes %x: %v", b, err)
		}
		if !v2.Equal(v) {
			t.Fatalf("canonical bytes decode to %v, not %v", v2, v)
		}
		b2, err := Marshal(v2, ty)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, b2) {
			t.Fatalf("encoding isn't stable: %x then %x", b, b2)
		}
	})
}

// gen turns fuzzer bytes into types and values. Running out of bytes yields
// zeros, so every input produces something.
type gen struct {
	b []byte
	i int
}

func (g *gen) next() byte {
	if g.i >= len(g.b) {
		return 0
	}
	c := g.b[g.i]
	g.i++
	return c
}

var attrNames = []string{"a", "b", "c", "name", "émoji"}

func (g *gen) genType(depth int) Type {
	n := 4
	if depth < 3 {
		n = 8
	}
	switch g.next() % byte(n) {
	case 0:
		return String
	case 1:
		return Number
	case 2:
		return Bool
	case 3:
		return Dynamic
	case 4:
		return List(g.genType(depth + 1))
	case 5:
		return Set(g.genType(depth + 1))
	case 6:
		return Map(g.genType(depth + 1))
	default:
		attrs := map[string]Type{}
		for range g.next() % 4 {
			attrs[attrNames[int(g.next())%len(attrNames)]] = g.genType(depth + 1)
		}
		return Object(attrs)
	}
}

// genValue returns a value that fits ty exactly: null and unknown values
// get type ty, and only dynamic positions hold other concrete types, which
// is what Unmarshal reproduces.
func (g *gen) genValue(ty Type, depth int) Value {
	v := g.genUnmarked(ty, depth)
	if g.next()%8 == 1 {
		v = v.MarkSensitive()
	}
	return v
}

func (g *gen) genUnmarked(ty Type, depth int) Value {
	switch g.next() % 10 {
	case 0:
		return NullVal(ty)
	case 1:
		return UnknownVal(ty)
	}
	if ty.kind == KindDynamic {
		ct := g.genType(depth)
		if ct.kind == KindDynamic {
			ct = String
		}
		return g.genUnmarked(ct, depth)
	}
	switch ty.kind {
	case KindString:
		var s []rune
		alphabet := []rune("ab é☃\"\x00")
		for range g.next() % 6 {
			s = append(s, alphabet[int(g.next())%len(alphabet)])
		}
		return StringVal(string(s))
	case KindNumber:
		switch g.next() % 4 {
		case 0:
			var n int64
			for range 8 {
				n = n<<8 | int64(g.next())
			}
			return NumberIntVal(n)
		case 1:
			return MustParseNumberVal(fmt.Sprintf("%d.%03d", int8(g.next()), g.next()))
		case 2:
			return MustParseNumberVal(fmt.Sprintf("%de%d", g.next(), int8(g.next())))
		default:
			return MustParseNumberVal(fmt.Sprintf("%d%d%d%d", int(g.next())+1, g.next(), g.next(), g.next()))
		}
	case KindBool:
		return BoolVal(g.next()%2 == 0)
	case KindList, KindSet:
		var elems []Value
		if depth < 4 {
			for range g.next() % 4 {
				elems = append(elems, g.genValue(*ty.elem, depth+1))
			}
		}
		if ty.kind == KindSet {
			return SetVal(*ty.elem, elems...)
		}
		return ListVal(*ty.elem, elems...)
	case KindMap:
		m := map[string]Value{}
		if depth < 4 {
			for range g.next() % 4 {
				m[attrNames[int(g.next())%len(attrNames)]] = g.genValue(*ty.elem, depth+1)
			}
		}
		return MapVal(*ty.elem, m)
	case KindObject:
		m := map[string]Value{}
		for _, name := range ty.names {
			m[name] = g.genValue(ty.attrs[name], depth+1)
		}
		return ObjectVal(m)
	}
	panic("unreachable")
}
