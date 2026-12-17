# Common tasks. CI calls the same targets.
SHELL := /usr/bin/env bash
GO    ?= go
BIN   := bin

.PHONY: help build test lint fmt tidy clean dev-up dev-down site site-serve

help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

build: ## Build every binary into bin/
	$(GO) build -o $(BIN)/ ./cmd/...

test: ## Run Go tests with the race detector
	$(GO) test -race ./...

lint: ## Run golangci-lint
	golangci-lint run ./...

fmt: ## Format Go code
	$(GO) fmt ./...

tidy: ## Tidy go.mod
	$(GO) mod tidy

clean: ## Remove build output
	rm -rf $(BIN)

dev-up: ## Create the local kind cluster with NATS, Knative and CloudNativePG (docs/dev.md)
	hack/dev-up.sh

dev-down: ## Delete the local kind cluster
	hack/dev-down.sh

# The website needs Hugo extended, Dart Sass, Go and Node (see website/README.md).
site: ## Build the website into website/public
	cd website && npm ci --silent && hugo --gc --minify

site-serve: ## Serve the website with live reload on http://localhost:1313
	cd website && npm ci --silent && hugo server
