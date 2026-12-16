package plan

import (
	"crypto/hmac"
	"crypto/sha256"

	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

// WriteOnlyDigests records salted SHA-256 digests of the write-only values
// a resource was last applied with, so that a changed password can be
// detected without storing it. Providers keep the digests, and a salt
// unique to the resource, in their private data.
type WriteOnlyDigests struct {
	Salt    []byte
	Digests map[string][]byte // by attribute name
}

// Changed reports whether v differs from the value last applied for the
// write-only attribute name. Clearing a value is a change, and an unknown
// value is assumed to be one.
func (w WriteOnlyDigests) Changed(name string, v value.Value) bool {
	prev, had := w.Digests[name]
	switch {
	case v.IsNull():
		return had
	case !v.IsWhollyKnown() || !had:
		return true
	}
	return !hmac.Equal(prev, w.digest(v))
}

func (w WriteOnlyDigests) digest(v value.Value) []byte {
	v = v.UnmarkDeep()
	enc, err := value.Marshal(v, v.Type())
	if err != nil {
		panic(err) // a value always encodes as its own type
	}
	h := sha256.New()
	h.Write(w.Salt)
	h.Write(enc)
	return h.Sum(nil)
}

// RecordWriteOnly returns the digests of the write-only values in cfg, the
// configuration a resource was just applied with.
func RecordWriteOnly(s *schema.Schema, cfg value.Value, salt []byte) WriteOnlyDigests {
	w := WriteOnlyDigests{Salt: salt, Digests: map[string][]byte{}}
	if cfg.IsNull() || !cfg.IsKnown() {
		return w
	}
	for name, a := range s.Attributes {
		if !a.WriteOnly {
			continue
		}
		if v := cfg.Attr(name); !v.IsNull() && v.IsWhollyKnown() {
			w.Digests[name] = w.digest(v)
		}
	}
	return w
}
