package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fleetrd/fleetrd/pkg/diff"
	"github.com/fleetrd/fleetrd/pkg/providerhost"
	"github.com/fleetrd/fleetrd/pkg/render"
	"github.com/fleetrd/fleetrd/pkg/schema"
	"github.com/fleetrd/fleetrd/pkg/value"
)

type planOptions struct {
	local     bool
	providers []string
	noColor   bool
}

func newPlanCmd() *cobra.Command {
	var opts planOptions
	cmd := &cobra.Command{
		Use:   "plan <file-or-directory>",
		Short: "Show what applying manifests would change",
		Long: `Plan reads resource manifests and shows what applying them would change.

With --local, fleetrd starts each provider plugin itself and plans without a
cluster. Nothing is recorded, so every resource plans as a create. Planning
against a cluster, with approvals and history, isn't built yet.

Provider plugins are found by name: a manifest in group mock.fleetrd.com
uses the provider "mock", run from fleetrd-provider-mock next to the fleetrd
binary or on PATH. Use --provider mock=/path/to/binary to choose another.`,
		Example: `  fleetrd plan --local examples/mock
  fleetrd plan --local --provider mock=./bin/fleetrd-provider-mock thing.yaml`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !opts.local {
				return errors.New("planning against a cluster isn't built yet; pass --local to plan without one")
			}
			changes, err := planLocal(cmd.Context(), args[0], opts, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			color := !opts.noColor && useColor(cmd.OutOrStdout())
			return diff.Render(cmd.OutOrStdout(), changes, diff.Options{Color: color})
		},
	}
	cmd.Flags().BoolVar(&opts.local, "local", false, "plan without a cluster, running provider plugins locally")
	cmd.Flags().StringArrayVar(&opts.providers, "provider", nil, "provider plugin to use, as `name=path`; repeatable")
	cmd.Flags().BoolVar(&opts.noColor, "no-color", false, "don't color the output")
	return cmd
}

// planLocal plans every manifest at path against providers run as local
// subprocesses. With no recorded state, every resource is new.
func planLocal(ctx context.Context, path string, opts planOptions, stderr io.Writer) ([]diff.Change, error) {
	manifests, err := render.Load(path)
	if err != nil {
		return nil, err
	}
	overrides, err := parseProviderFlags(opts.providers)
	if err != nil {
		return nil, err
	}
	byProvider := map[string][]render.Manifest{}
	for _, m := range manifests {
		typeName, _ := m.TypeName() // Load validated it
		name := providerName(typeName)
		byProvider[name] = append(byProvider[name], m)
	}

	var changes []diff.Change
	for _, name := range slices.Sorted(maps.Keys(byProvider)) {
		bin, err := findProvider(name, overrides)
		if err != nil {
			return nil, err
		}
		c, err := planWithProvider(ctx, name, bin, byProvider[name], stderr)
		if err != nil {
			return nil, err
		}
		changes = append(changes, c...)
	}
	slices.SortFunc(changes, func(a, b diff.Change) int { return strings.Compare(a.Address, b.Address) })
	return changes, nil
}

func planWithProvider(ctx context.Context, name, bin string, manifests []render.Manifest, stderr io.Writer) ([]diff.Change, error) {
	client, err := providerhost.Start(ctx, bin, providerhost.StartOptions{Stderr: stderr})
	if err != nil {
		return nil, err
	}
	defer client.Close()

	schemas, err := client.Schemas(ctx)
	if err != nil {
		return nil, err
	}
	const configID = "local"
	warnings, err := client.Configure(ctx, configID, value.NullVal(configType(schemas)))
	if err != nil {
		return nil, fmt.Errorf("configuring provider %s: %w", name, err)
	}
	report(stderr, "provider "+name, warnings)

	var changes []diff.Change
	for _, m := range manifests {
		typeName, _ := m.TypeName()
		s, ok := schemas.Resources[typeName]
		if !ok {
			return nil, fmt.Errorf("%s: provider %s has no resource type %s; it serves %s",
				m.Source, name, typeName, strings.Join(slices.Sorted(maps.Keys(schemas.Resources)), ", "))
		}
		desired, err := s.DecodeConfig(m.Spec)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: spec.%w", m.Source, m.Address(), err)
		}
		warnings, err := client.ValidateConfig(ctx, typeName, desired)
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", m.Source, m.Address(), err)
		}
		report(stderr, m.Address(), warnings)

		null := value.NullVal(s.Type())
		p, err := client.Plan(ctx, providerhost.PlanRequest{
			ConfigID: configID, TypeName: typeName, Prior: null, Observed: null, Desired: desired,
		})
		if err != nil {
			return nil, fmt.Errorf("%s: planning %s: %w", m.Source, m.Address(), err)
		}
		report(stderr, m.Address(), p.Warnings)
		changes = append(changes, diff.Change{
			Address:          m.Address(),
			Action:           p.Action,
			Before:           null,
			After:            p.Planned,
			RequiresReplace:  p.RequiresReplace,
			WriteOnlyChanged: p.WriteOnlyChanged,
		})
	}
	return changes, nil
}

func configType(s *schema.Provider) value.Type {
	if s.Config == nil {
		return value.Object(nil)
	}
	return s.Config.Type()
}

func report(w io.Writer, subject string, warnings []providerhost.Diagnostic) {
	for _, d := range warnings {
		fmt.Fprintf(w, "Warning: %s: %s\n", subject, d.Error())
	}
}

// providerName is the provider that serves a type: the last label of its
// group, so Thing.mock is served by mock and Bucket.s3.aws by aws. Provider
// objects will make this explicit once they exist.
func providerName(typeName string) string {
	return typeName[strings.LastIndex(typeName, ".")+1:]
}

func parseProviderFlags(flags []string) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range flags {
		name, path, ok := strings.Cut(f, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("--provider %q: want name=path", f)
		}
		out[name] = path
	}
	return out, nil
}

// findProvider locates a provider plugin: the --provider flag first, then
// fleetrd-provider-<name> next to the running fleetrd binary, then PATH.
func findProvider(name string, overrides map[string]string) (string, error) {
	if p, ok := overrides[name]; ok {
		return p, nil
	}
	bin := "fleetrd-provider-" + name
	if self, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(self), bin)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("provider plugin %s not found next to fleetrd or on PATH; build it, or pass --provider %s=/path/to/binary", bin, name)
}
