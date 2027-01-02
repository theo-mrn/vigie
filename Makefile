BIN        := bin/vigie
PKG        := github.com/theo-mrn/vigie
VERSION    ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)
COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE       ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS    := -s -w -X $(PKG)/internal/version.Version=$(VERSION) \
              -X $(PKG)/internal/version.Commit=$(COMMIT) \
              -X $(PKG)/internal/version.Date=$(DATE)
KIND_NAME  ?= vigie-dev
# install puts the binary in $(PREFIX)/bin (~/.local/bin is on most PATHs).
PREFIX     ?= $(HOME)/.local
GOLANGCI   ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)
GORELEASER_VERSION ?= v2.20.5
GORELEASER ?= $(shell command -v goreleaser 2>/dev/null || echo go run github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION))
ACTIONLINT ?= go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

# Every module of go.work: "./..." stops at the SDK's go.mod.
PKGS       := ./... ./pkg/sdk/...

.PHONY: all build install uninstall run test test-race cover bench lint vuln fmt tidy e2e smoke integration kind-up kind-down kind-seed kind-wait release-check release-snapshot check-sdk-tag actionlint clean

all: lint test build

build: ## Build the vigie binary
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/vigie

install: build ## Install vigie in $(PREFIX)/bin (default ~/.local/bin)
	install -d $(PREFIX)/bin
	install -m 0755 $(BIN) $(PREFIX)/bin/vigie
	@case ":$$PATH:" in *":$(PREFIX)/bin:"*) ;; *) echo "note: $(PREFIX)/bin is not in your PATH";; esac

uninstall: ## Remove vigie from $(PREFIX)/bin
	rm -f $(PREFIX)/bin/vigie

run: build ## Build and run against the current context
	./$(BIN) $(ARGS)

test: ## Unit tests
	go test $(PKGS)

test-race: ## Unit tests with the race detector
	go test -race $(PKGS)

cover: ## Coverage report
	go test -coverprofile=coverage.out $(PKGS) && go tool cover -func=coverage.out | tail -1

bench: ## Benchmarks (render, filter, table)
	go test -run '^$$' -bench . -benchmem ./internal/...

lint: ## golangci-lint (includes the depguard layer rules)
	$(GOLANGCI) run $(PKGS)

vuln: ## govulncheck
	go run golang.org/x/vuln/cmd/govulncheck@latest $(PKGS)

fmt:
	gofmt -s -w .
	$(GOLANGCI) fmt $(PKGS)

tidy: ## Needs the tag of the required SDK version to be published
	cd pkg/sdk && go mod tidy
	go mod tidy

check-sdk-tag: ## Fail unless the SDK required by go.mod is tagged and unchanged since
	@v=$$(sed -n 's|^.*github.com/theo-mrn/vigie/pkg/sdk \(v[^ ]*\).*$$|\1|p' go.mod); \
	git rev-parse -q --verify "refs/tags/pkg/sdk/$$v^{commit}" >/dev/null || \
		{ echo "go.mod requires the SDK $$v: tag pkg/sdk/$$v is missing" >&2; exit 1; }; \
	git diff --quiet "pkg/sdk/$$v" HEAD -- pkg/sdk || \
		{ echo "pkg/sdk changed since pkg/sdk/$$v: tag a new SDK version and require it in go.mod" >&2; exit 1; }

kind-up: ## Create a local kind cluster with sample workloads
	kind get clusters | grep -qx $(KIND_NAME) || kind create cluster --name $(KIND_NAME) --wait 120s
	$(MAKE) kind-seed

kind-seed: ## (Re)apply the sample workloads
	kubectl --context kind-$(KIND_NAME) apply -f testdata/e2e/seed.yaml

kind-wait: ## Wait until the sample workloads are ready
	for r in deploy/api deploy/risky statefulset/db; do \
		kubectl --context kind-$(KIND_NAME) -n payments rollout status $$r --timeout=180s || exit 1; \
	done

kind-down: ## Delete the local kind cluster
	kind delete cluster --name $(KIND_NAME)

e2e: build ## End-to-end tests against the kind cluster
	VIGIE_E2E_CONTEXT=kind-$(KIND_NAME) go test -tags e2e -count=1 ./test/e2e/...

# SMOKE_CONTEXT may be any cluster: Vigie runs with --readonly and only
# navigates. The plugins installed here are part of what is opened.
SMOKE_CONTEXT ?= kind-$(KIND_NAME)
SMOKE_OUT     ?= bin/smoke
# Directory with the sources of those plugins: their columns and views are
# then checked as well.
SMOKE_PLUGINS ?=

smoke: build ## Open every screen of the real binary, look for errors, measure memory and CPU
	mkdir -p $(SMOKE_OUT)
	go run ./test/smoke -context $(SMOKE_CONTEXT) -plugins "$(SMOKE_PLUGINS)" -out $(SMOKE_OUT)/wide -max-mb 150
	go run ./test/smoke -context $(SMOKE_CONTEXT) -plugins "$(SMOKE_PLUGINS)" -out $(SMOKE_OUT)/small -size 100x30 -tabs 4

integration: ## Integration tests of the engine against the kind cluster
	go test -tags integration -count=1 ./internal/...

release-check: ## Validate .goreleaser.yml
	$(GORELEASER) check

release-snapshot: ## Local GoReleaser snapshot (nothing signed or published)
	$(GORELEASER) release --snapshot --clean --skip=sign,docker

actionlint: ## Lint the GitHub workflows
	$(ACTIONLINT)

clean:
	rm -rf bin dist coverage.out
