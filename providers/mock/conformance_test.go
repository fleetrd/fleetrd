package mock_test

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/providersdk"
	"github.com/fleetrd/fleetrd/pkg/value"
	"github.com/fleetrd/fleetrd/providers/mock"
	"github.com/fleetrd/fleetrd/test/conformance"
)

// The mock's resources, as the conformance suite exercises them. Create
// sets every kind of attribute: required and create-only (name), defaulted
// (size, left unset), optional (tags), optional and computed (zone, left
// to the mock), write-only and sensitive (password) and normalized
// (policy).
func suite(c *providerhost.Client) conformance.Provider {
	return conformance.Provider{
		Client:         c,
		ReadOnlyConfig: map[string]any{"readOnly": true},
		Resources: []conformance.Resource{{
			Type: mock.ThingType,
			Create: map[string]any{
				"name":     "alpha",
				"tags":     map[string]any{"team": "core"},
				"password": "hunter2",
				"policy":   `{"allow": ["read"], "deny": []}`,
			},
			Update: map[string]any{
				"name":     "alpha",
				"size":     3,
				"zone":     "zone-b",
				"password": "correct horse",
				// The same document, written differently: not a change.
				"policy": `{"deny":[],"allow":["read"]}`,
			},
			Replace: map[string]any{
				"name":     "beta",
				"size":     3,
				"password": "correct horse",
			},
			ImportID: func(state value.Value) string { return state.Attr("id").AsString() },
		}},
	}
}

func TestConformance(t *testing.T) {
	p, err := mock.New(mock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := providersdk.NewServer(p)
	if err != nil {
		t.Fatal(err)
	}
	conformance.Run(t, suite(conformance.ServeInProcess(t, srv)))
}

// TestConformanceBinary runs the suite against the provider binary that
// fleetrd starts, over its unix socket.
func TestConformanceBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the provider binary")
	}
	bin := filepath.Join(t.TempDir(), "fleetrd-provider-mock")
	build := exec.Command("go", "build", "-o", bin, "./cmd/fleetrd-provider-mock")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the provider: %v\n%s", err, out)
	}
	var stderr bytes.Buffer
	c, err := providerhost.Start(context.Background(), bin, providerhost.StartOptions{Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("stopping the provider: %v", err)
		}
		if s := strings.TrimSpace(stderr.String()); s != "" {
			t.Logf("provider output:\n%s", s)
		}
	})
	conformance.Run(t, suite(c))
}
