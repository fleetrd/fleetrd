# Contributing to fleetrd

Thanks for your interest in fleetrd. The project is pre-alpha: the engine, provider protocol and APIs are still taking shape, and anything can change before v0.1. This guide covers how to build and test fleetrd, and what a pull request needs.

## Prerequisites

- Go 1.27 or later. fleetrd tracks the latest stable Go release.
- make and git.
- Later, for end-to-end tests: docker and [kind](https://kind.sigs.k8s.io). The current tests don't need a cluster.

You don't need to install anything else globally. These dev tools are pinned in `tools/go.mod` and run through make with `go tool`:

| Tool | Version |
| --- | --- |
| buf | v1.74.0 |
| protoc-gen-go | v1.36.12 |
| protoc-gen-go-grpc | v1.6.2 |
| golangci-lint | v2.16.0 |

The first run of a make target that uses a tool builds it, and the build is cached after that.

## Repository layout

One repository holds the core Go module (`github.com/fleetrd/fleetrd`) and each provider as its own module under `providers/`, tied together with `go.work`. Until the core module is published, provider `go.mod` files carry `replace github.com/fleetrd/fleetrd => ../..`.

## Building and testing

| Command | What it does |
| --- | --- |
| `make build` | Builds the `fleetrd` CLI and the mock provider into `bin/` |
| `make test` | Runs every module's tests |
| `make test-race` | Runs the tests with the race detector |
| `make lint` | Runs golangci-lint on each module, plus buf lint and buf format checks on the protobuf |
| `make generate` | Regenerates Go code from the protobuf with buf |
| `make fuzz` | Runs each fuzz target briefly. Set `FUZZTIME` to change the duration (default `30s`), for example `make fuzz FUZZTIME=5m` |
| `make golden` | Regenerates golden files for plan and diff output |
| `make demo` | Builds fleetrd and runs `fleetrd plan --local examples/mock` |

### Generated code

Code generated from `proto/` is committed so that `go get` works without the toolchain. After changing a `.proto` file, run `make generate` and commit the result. CI runs `make generate` and fails if it changes anything. CI also runs buf's breaking-change check against the main branch, so changes to the provider protocol need to stay backward compatible or be agreed in an issue first.

### Golden files

Plan documents and rendered diffs are tested against golden files in `testdata/` directories. A plan is only as trustworthy as the tests behind it, so treat golden files as part of the review:

1. Make your change.
2. Run `make golden`.
3. Read the diff of every changed golden file before committing. An unexpected change in a golden file is a bug until shown otherwise.

## Developer Certificate of Origin

fleetrd uses the [Developer Certificate of Origin](https://developercertificate.org) (DCO) instead of a contributor license agreement. The DCO is a short statement that you wrote the contribution, or otherwise have the right to submit it, under the project's license (Apache-2.0). You agree to it by adding a `Signed-off-by` line to each commit:

```
Signed-off-by: Your Name <you@example.com>
```

`git commit -s` adds the line for you, using your git `user.name` and `user.email`. If you forgot to sign off, you can fix your branch:

- the last commit: `git commit --amend -s --no-edit`
- several commits: `git rebase --signoff main`

Then force-push the branch.

A CI job named `dco` checks that every commit in a pull request has a `Signed-off-by` line, and the PR can't merge until it passes.

## Discuss design changes first

Open an issue describing the change and why before writing code when it:

- touches a public API: the Kubernetes API, the provider protocol, the provider SDK, the plan JSON schema or the CLI's machine output;
- changes how state, plans, approvals or audit records are stored;
- changes the security model; or
- adds a dependency other packages will build on.

Agree on the approach with a maintainer in the issue before the implementation lands. Bug fixes and changes that fit the existing design don't need this.

## Pull requests

- **Keep them small.** One logical change per PR is easier to review and to revert. Split refactors from behavior changes.
- **Include tests.** New behavior needs tests. Bug fixes need a test that fails without the fix. Most tests run against the mock provider and don't need a cluster or cloud account.
- **Review golden files.** Explain any golden file changes in the PR description.
- **Pass CI.** Build, tests, lint, buf checks, generated-code check and `dco` must all be green.
- **Describe the why.** The PR description should say what changes and why, and link the issue it implements.

## Reporting security issues

Please don't report security vulnerabilities in public issues or pull requests. fleetrd holds the keys to production infrastructure, so we want to fix problems before they're public. Email security@fleetrd.com instead; [SECURITY.md](SECURITY.md) explains what to include.
