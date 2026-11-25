NAME     := company-policy
GOLANGCI ?= $(shell command -v golangci-lint 2>/dev/null || echo $(HOME)/go/bin/golangci-lint)

.PHONY: build test lint dev clean

build: ## Build the plugin binary referenced by vigie-plugin.yaml
	CGO_ENABLED=0 go build -trimpath -o bin/$(NAME) .

test: ## Unit tests against the fake host (no cluster needed)
	go test -race ./...

lint:
	$(GOLANGCI) run ./...

dev: build ## Install into a local Vigie in development mode (hot reload)
	vigie plugin install . --dev

clean:
	rm -rf bin
