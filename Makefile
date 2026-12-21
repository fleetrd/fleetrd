# Development tasks. Tools are pinned in tools/go.mod and run with `go tool`,
# so nothing needs installing globally.

GO       ?= go
TOOL     := GOWORK=off $(GO) tool -modfile=$(CURDIR)/tools/go.mod
FUZZTIME ?= 30s

# Each Go module, and the package patterns that cover all of them from the
# workspace root.
MODULES  := . providers/mock
PACKAGES := ./... ./providers/mock/...

.PHONY: all build test test-race lint generate fuzz golden demo tidy clean

all: build test lint

build:
	$(GO) build -o bin/fleetrd ./cmd/fleetrd
	$(GO) build -o bin/fleetrd-provider-mock ./providers/mock/cmd/fleetrd-provider-mock

test:
	$(GO) test $(PACKAGES)

test-race:
	$(GO) test -race $(PACKAGES)

lint:
	@for m in $(MODULES); do \
		echo "golangci-lint: $$m"; \
		(cd $$m && $(TOOL) golangci-lint run --config=$(CURDIR)/.golangci.yml ./...) || exit 1; \
	done
	$(TOOL) buf lint
	$(TOOL) buf format --diff --exit-code

generate:
	$(TOOL) buf generate

fuzz:
	$(GO) test ./pkg/value -run='^$$' -fuzz='^FuzzRoundTrip$$' -fuzztime=$(FUZZTIME)
	$(GO) test ./pkg/value -run='^$$' -fuzz='^FuzzUnmarshal$$' -fuzztime=$(FUZZTIME)
	$(GO) test ./pkg/value -run='^$$' -fuzz='^FuzzParsePath$$' -fuzztime=$(FUZZTIME)

# Rewrites golden files from current output. Review the diff before
# committing: a changed golden file is a bug until shown otherwise.
golden:
	UPDATE_GOLDEN=1 $(GO) test ./pkg/plan/... ./pkg/engine/... ./pkg/diff/... ./test/e2e/...
	@git status --short -- '*.golden'

demo: build
	./bin/fleetrd plan --local examples/mock

tidy:
	@for m in $(MODULES) tools; do (cd $$m && GOWORK=off $(GO) mod tidy) || exit 1; done
	$(GO) work sync

clean:
	rm -rf bin
