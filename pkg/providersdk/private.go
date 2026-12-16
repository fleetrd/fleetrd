package providersdk

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/fleetrd/fleetrd/pkg/plan"
)

// envelope is the SDK's private data: the resource author's own private
// bytes, plus what the SDK needs to detect write-only changes. The engine
// stores it as opaque bytes, in a Secret that only the manager can read.
type envelope struct {
	Version int               `json:"v"`
	Salt    []byte            `json:"salt,omitempty"`
	Digests map[string][]byte `json:"writeOnly,omitempty"`
	Data    []byte            `json:"data,omitempty"`
}

const envelopeVersion = 1

func openEnvelope(b []byte) (envelope, error) {
	if len(b) == 0 {
		return envelope{Version: envelopeVersion}, nil
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return envelope{}, fmt.Errorf("providersdk: private data is corrupt: %w", err)
	}
	if e.Version != envelopeVersion {
		return envelope{}, fmt.Errorf("providersdk: private data has version %d, want %d", e.Version, envelopeVersion)
	}
	return e, nil
}

func (e envelope) seal() ([]byte, error) {
	if len(e.Salt) == 0 && len(e.Digests) == 0 && len(e.Data) == 0 {
		return nil, nil
	}
	e.Version = envelopeVersion
	return json.Marshal(e)
}

func (e envelope) writeOnly() plan.WriteOnlyDigests {
	return plan.WriteOnlyDigests{Salt: e.Salt, Digests: e.Digests}
}

// withSalt returns e with a salt, generating one if it has none. Each
// resource gets its own random salt, so equal secrets in two resources
// have different digests.
func (e envelope) withSalt() (envelope, error) {
	if len(e.Salt) > 0 {
		return e, nil
	}
	e.Salt = make([]byte, 16)
	if _, err := rand.Read(e.Salt); err != nil {
		return envelope{}, errors.New("providersdk: can't generate a salt")
	}
	return e, nil
}
