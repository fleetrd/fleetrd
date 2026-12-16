# fleetrd

fleetrd is an open-source infrastructure engine and CLI, written in Go, that runs on Kubernetes. It plans changes against live infrastructure through provider plugins, holds each plan for approval, runs only approved plans, and keeps a tamper-evident audit trail.

**Status: pre-alpha.** `fleetrd plan --local` plans resources through a real provider plugin over gRPC and prints the diff. There is no cluster integration, state, approval or apply yet, and anything can change before the first release.

## Try it

You need Go 1.27 or later.

```console
$ make demo
./bin/fleetrd plan --local examples/mock
fleetrd will make these changes:

  + Thing.mock/example will be created
      + id       = (known after apply)
      + name     = "example-thing"
      + password = (write-only value)
      ...
```

`examples/mock/thing.yaml` is a resource for the mock provider, an in-memory cloud used to build and test fleetrd without a cloud account.

## How it fits together

- **`pkg/value`**: the value model: types, unknown and sensitive values, and the canonical MessagePack encoding.
- **`pkg/schema`**: attribute rules: required, optional, computed, create-only, write-only, sensitive, defaults and normalizers.
- **`pkg/plan`**: the generic planner, which turns schema rules into create, update, replace and delete actions.
- **`proto/fleetrd/provider/v1`**: the provider protocol, a gRPC service.
- **`pkg/providersdk`**: the kit for writing providers in Go. Authors implement Read, Create, Update and Delete; the SDK plans and serves.
- **`pkg/providerhost`**: runs provider plugins and checks what they return.
- **`pkg/diff`**: renders plans for review.
- **`providers/mock`**: the mock provider, a separate Go module.
- **`cmd/fleetrd`**: the CLI.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for building, testing, the DCO sign-off and how design changes are proposed.

## License

Apache-2.0. See [LICENSE](LICENSE).
