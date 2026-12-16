package value

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

// TestMarshalCanonicalBytes pins the wire format. A change here
// breaks every provider and every stored plan hash, so it must be deliberate.
func TestMarshalCanonicalBytes(t *testing.T) {
	tests := []struct {
		name string
		v    Value
		ty   Type
		hex  string
	}{
		{"null", NullVal(String), String, "c0"},
		{"unknown", UnknownVal(String), String, "c70000"},
		{"string", StringVal("hi"), String, "a26869"},
		{"small int", NumberIntVal(7), Number, "07"},
		{"negative int", NumberIntVal(-200), Number, "d1ff38"},
		{"decimal", MustParseNumberVal("0.5"), Number, "a3302e35"},
		{"bool", BoolVal(true), Bool, "c3"},
		{"sensitive", StringVal("x").MarkSensitive(), String, "d501a178"},
		{"sensitive unknown", UnknownVal(String).MarkSensitive(), String, "c70301c70000"},
		{"dynamic string", StringVal("x"), Dynamic, "92a822737472696e6722a178"},
		{"dynamic unknown", UnknownVal(Dynamic), Dynamic, "c70000"},
		{"sorted map", MapVal(Number, map[string]Value{"b": NumberIntVal(2), "a": NumberIntVal(1)}), Map(Number), "82a16101a16202"},
		{"sorted set", SetVal(String, StringVal("b"), StringVal("a")), Set(String), "92a161a162"},
		{
			"object with null attribute",
			ObjectVal(map[string]Value{"n": NullVal(Number), "s": StringVal("v")}),
			Object(map[string]Type{"n": Number, "s": String}),
			"82a16ec0a173a176",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := Marshal(tt.v, tt.ty)
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(b); got != tt.hex {
				t.Errorf("Marshal = %s, want %s", got, tt.hex)
			}
			v, err := Unmarshal(b, tt.ty)
			if err != nil {
				t.Fatal(err)
			}
			if !v.Equal(tt.v) {
				t.Errorf("Unmarshal = %v, want %v", v, tt.v)
			}
		})
	}
}

func TestMarshalRejectsWrongType(t *testing.T) {
	if _, err := Marshal(StringVal("x"), Number); err == nil {
		t.Error("Marshal of a string as a number succeeded")
	}
}

// TestUnmarshalInterop checks encodings that other MessagePack libraries
// produce: floats, wide integers and unsorted keys.
func TestUnmarshalInterop(t *testing.T) {
	enc := func(x any) []byte {
		b, err := msgpack.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tests := []struct {
		name string
		data []byte
		ty   Type
		want Value
	}{
		{"float64", enc(0.25), Number, MustParseNumberVal("0.25")},
		{"float64 shortest", enc(0.1), Number, MustParseNumberVal("0.1")},
		{"uint64", enc(uint64(1 << 63)), Number, MustParseNumberVal("9223372036854775808")},
		{"int64 wide form", enc(int64(5)), Number, NumberIntVal(5)},
		{"decimal string", enc("1e2"), Number, NumberIntVal(100)},
		{"unsorted keys", mustHex(t, "82a162a178a161a179"), Map(String),
			MapVal(String, map[string]Value{"a": StringVal("y"), "b": StringVal("x")})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := Unmarshal(tt.data, tt.ty)
			if err != nil {
				t.Fatal(err)
			}
			if !v.Equal(tt.want) {
				t.Errorf("got %v, want %v", v, tt.want)
			}
		})
	}
}

func TestUnmarshalErrors(t *testing.T) {
	obj := Object(map[string]Type{"a": String})
	tests := []struct {
		name string
		hex  string
		ty   Type
		want string
	}{
		{"trailing bytes", "c0c0", String, "unexpected bytes"},
		{"wrong kind", "07", String, "expected a string"},
		{"invalid utf8", "a1ff", String, "UTF-8"},
		{"marked twice", "d601d501a178", String, "sensitive twice"},
		{"sensitive inside dynamic", "92a8" + hex.EncodeToString([]byte(`"string"`)) + "d501a178", Dynamic, "inside a dynamic"},
		{"unknown with payload", "d40000", String, "payload"},
		{"unsupported ext", "d40500", String, "extension type 5"},
		{"dynamic without type", "a178", Dynamic, "dynamic value"},
		{"dynamic as dynamic", "92a9" + hex.EncodeToString([]byte(`"dynamic"`)) + "c0", Dynamic, "concrete type"},
		{"missing attribute", "80", obj, `missing attribute "a"`},
		{"unexpected attribute", "81a162a178", obj, `unexpected attribute "b"`},
		{"duplicate key", "82a161a178a161a179", Map(String), "duplicate key"},
		{"non-string key", "8101a178", Map(String), "key must be a string"},
		{"truncated array", "dc0100", List(String), "truncated"},
		{"bad decimal", "a3312f33", Number, "invalid number"},
		{"error path", "81a161a1ff", obj, "at a: string is not valid UTF-8"},
		{"empty input", "", String, "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Unmarshal(mustHex(t, tt.hex), tt.ty)
			if err == nil {
				t.Fatal("Unmarshal succeeded")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q doesn't mention %q", err, tt.want)
			}
		})
	}
}

func TestUnmarshalDepthLimit(t *testing.T) {
	// list(dynamic) values, each holding the next one: nesting that only
	// the depth limit stops.
	inner := "c0"
	typeJSON := []byte(`["list","dynamic"]`)
	prefix := "92" + hex.EncodeToString([]byte{0xa0 | byte(len(typeJSON))}) + hex.EncodeToString(typeJSON)
	for range maxValueDepth + 10 {
		inner = prefix + "91" + inner
	}
	_, err := Unmarshal(mustHex(t, inner), Dynamic)
	if err == nil || !strings.Contains(err.Error(), "nested deeper") {
		t.Errorf("error = %v", err)
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
