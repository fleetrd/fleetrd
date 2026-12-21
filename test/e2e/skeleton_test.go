// Package e2e runs the real fleetrd binaries end to end: fleetrd plan
// --local against the mock provider, and the engine taking a Stack through
// its life against the mock provider plugin.
package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fleetrd/fleetrd/internal/golden"
)

// binaries builds fleetrd and the mock provider into one directory, as
// `make build` does, and returns that directory.
func binaries(t *testing.T) string {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(here), "..", "..")
	dir := t.TempDir()
	for out, pkg := range map[string]string{
		"fleetrd":               "./cmd/fleetrd",
		"fleetrd-provider-mock": "./providers/mock/cmd/fleetrd-provider-mock",
	} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, out), pkg)
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building %s: %v\n%s", pkg, err, b)
		}
	}
	return dir
}

func run(t *testing.T, bin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(filepath.Join(bin, "fleetrd"), args...)
	cmd.Env = append(os.Environ(), "PATH=/nonexistent")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

func TestPlanLocal(t *testing.T) {
	if testing.Short() {
		t.Skip("builds binaries")
	}
	bin := binaries(t)
	_, here, _, _ := runtime.Caller(0)
	example := filepath.Join(filepath.Dir(here), "..", "..", "examples", "mock")

	t.Run("example", func(t *testing.T) {
		out, errOut, err := run(t, bin, "plan", "--local", example)
		if err != nil {
			t.Fatalf("%v\n%s", err, errOut)
		}
		golden.Check(t, "plan-local-example", out)
	})

	manifest := func(spec string) string {
		dir := t.TempDir()
		doc := "apiVersion: mock.fleetrd.com/v1alpha1\nkind: Thing\nmetadata: {name: t}\nspec:\n" + spec
		if err := os.WriteFile(filepath.Join(dir, "t.yaml"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	failures := []struct {
		name string
		args []string
		want string
	}{
		{"needs --local", []string{"plan", example}, "pass --local"},
		{"missing required", []string{"plan", "--local", manifest("  size: 2\n")}, "spec.name: is required"},
		{"unknown attribute", []string{"plan", "--local", manifest("  name: a\n  colour: red\n")}, `unknown attribute "colour"`},
		{"computed attribute", []string{"plan", "--local", manifest("  name: a\n  id: x\n")}, "spec.id: is set by the provider"},
		{"wrong type", []string{"plan", "--local", manifest("  name: a\n  size: big\n")}, "spec.size: expected a number"},
		{"unknown provider", []string{"plan", "--local", "--provider", "mock=/nonexistent/provider", example}, "/nonexistent/provider"},
		{"bad provider flag", []string{"plan", "--local", "--provider", "mock", example}, "want name=path"},
		{"binding cycle", []string{"plan", "--local", manifest("  name: a\n  bindings:\n    - field: tags.self\n      from: {kind: Thing, name: t, field: id}\n")},
			"dependency cycle: Thing.mock/t depends on itself"},
		{"binding to nothing", []string{"plan", "--local", manifest("  name: a\n  bindings:\n    - field: tags.x\n      from: {kind: Thing, name: ghost, field: id}\n")},
			"spec.bindings[0]: from: there is no Thing.mock/ghost in this revision"},
	}
	for _, f := range failures {
		t.Run(f.name, func(t *testing.T) {
			_, errOut, err := run(t, bin, f.args...)
			if err == nil {
				t.Fatal("succeeded")
			}
			if !strings.Contains(errOut, f.want) {
				t.Errorf("stderr %q doesn't mention %q", errOut, f.want)
			}
		})
	}

	t.Run("version", func(t *testing.T) {
		out, _, err := run(t, bin, "version")
		if err != nil || !strings.HasPrefix(out, "fleetrd ") {
			t.Errorf("version: %q, %v", out, err)
		}
	})
}
