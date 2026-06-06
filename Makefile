BIN        := bin/vigie
PKG        := github.com/theo-mrn/vigie
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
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

.PHONY: all build install uninstall run test test-race cover bench lint vuln fmt tidy e2e integration kind-up kind-down kind-seed kind-wait release-check release-snapshot actionlint clean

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
	go test ./...

test-race: ## Unit tests with the race detector
	go test -race ./...

cover: ## Coverage report
	go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1

bench: ## Benchmarks (render, filter, table)
	go test -run '^$$' -bench . -benchmem ./internal/...

lint: ## golangci-lint (includes the depguard layer rules)
	$(GOLANGCI) run ./...

vuln: ## govulncheck
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

fmt:
	gofmt -s -w .
	$(GOLANGCI) fmt ./...

tidy:
	go mod tidy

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
