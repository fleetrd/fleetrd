# fleetrd

fleetrd is an open-source infrastructure engine and CLI, written in Go, that runs on Kubernetes. It plans changes against live infrastructure through provider plugins, holds each plan for approval, runs only approved plans, and keeps a tamper-evident audit trail.

**Status: pre-alpha.** `fleetrd plan --local` plans resources through a real provider plugin over gRPC and prints the diff. There is no cluster integration, state, approval or apply yet, and anything can change before the first release.

## Try it

You need Go 1.27 or later.

```console
$ make demo
./bin/fleetrd plan --local examples/mock
fleetrd will make these changes:

  + Thing.mock/child will be created
      + id   = (known after apply)
      + name = "child-thing"
      + size = 1
      + tags = {
          "env"    = "dev"
          "parent" = (known after apply)
        }
      ...
```

`examples/mock` holds two resources for the mock provider, an in-memory cloud used to build and test fleetrd without a cloud account. `child.yaml` takes its `parent` tag from the other thing's ID through a binding, so fleetrd plans that thing first and the tag is known only after apply.

## How it fits together

- **`pkg/value`**: the value model: types, unknown and sensitive values, and the canonical MessagePack encoding.
- **`pkg/schema`**: attribute rules: required, optional, computed, create-only, write-only, sensitive, defaults and normalizers.
- **`pkg/plan`**: the generic planner, which turns schema rules into create, update, replace and delete actions, and the plan document: the record of a plan that people review and approve, identified by a SHA-256 hash, with every secret replaced by a keyed digest.
- **`proto/fleetrd/provider/v1`**: the provider protocol, a gRPC service.
- **`pkg/providersdk`**: the kit for writing providers in Go. Authors implement Read, Create, Update and Delete; the SDK plans and serves.
- **`pkg/providerhost`**: runs provider plugins and checks what they return.
- **`test/conformance`**: the conformance suite, which checks that a provider follows the protocol's rules.
- **`pkg/render`**: reads resource manifests from YAML, including the bindings that set one resource's fields from another's, and the annotations that set what happens when a resource is removed or replaced.
- **`pkg/graph`**: orders resources by what they depend on, and walks them in parallel.
- **`pkg/engine`**: the engine. It checks a revision's manifests and bindings against provider schemas, builds the dependency graph, and plans: it refreshes recorded resources, resolves bindings and works out every change, including deletes for resources the revision no longer has. It then applies a plan: it stops if anything changed since the plan was made, makes the changes in dependency order, checks each result against the plan and records it as it lands.
- **`pkg/diff`**: renders plans for review.
- **`providers/mock`**: the mock provider, a separate Go module.
- **`cmd/fleetrd`**: the CLI.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for building, testing, the DCO sign-off and how design changes are proposed.

## License

Apache-2.0. See [LICENSE](LICENSE).
