# Common tasks. CI calls the same targets.
SHELL := /usr/bin/env bash
GO    ?= go
BIN   := bin

.PHONY: raise shared-cluster drills identity-drill region-drill zone-drill imported-rules help build test lint fmt tidy clean generate envtest dev-up dev-down e2e e2e-images upgrade minimal demo preview site site-serve

help: ## List targets
	@grep -hE '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

build: ## Build every binary into bin/
	$(GO) build -o $(BIN)/ ./cmd/...

test: ## Run Go tests with the race detector
	$(GO) test -race ./...

lint: ## Run golangci-lint
	golangci-lint run ./...

fmt: ## Format Go code
	$(GO) fmt ./...

CONTROLLER_GEN := $(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0
ENVTEST_K8S    := 1.37.0

generate: ## Regenerate deepcopy code, CRDs and controller RBAC from api/ and internal/functions
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) crd:crdVersions=v1 paths=./api/... output:crd:artifacts:config=deploy/crds
	@# Only shared clusters install these (deploy/environments).
	mkdir -p deploy/environments/crds
	mv deploy/crds/flyerbase.dev_projects.yaml deploy/crds/flyerbase.dev_environments.yaml deploy/environments/crds/
	$(CONTROLLER_GEN) rbac:roleName=flyerbase-functions paths=./internal/functions/... output:rbac:artifacts:config=deploy/functions/rbac
	$(CONTROLLER_GEN) rbac:roleName=flyerbase-environments paths=./internal/environments/... output:rbac:artifacts:config=deploy/environments/rbac

envtest: ## Download API server binaries for controller tests; prints the KUBEBUILDER_ASSETS path
	@$(GO) run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use $(ENVTEST_K8S) -p path

tidy: ## Tidy go.mod
	$(GO) mod tidy

clean: ## Remove build output
	rm -rf $(BIN)

dev-up: ## Create the local kind cluster with NATS, Knative and CloudNativePG (docs/dev.md)
	hack/dev-up.sh

dev-down: ## Delete the local kind cluster
	hack/dev-down.sh

e2e: ## Install the walking skeleton on the dev cluster and test it end to end (after dev-up)
	hack/e2e.sh

e2e-images: ## Build the images of e2e and demo, for SKIP_BUILD=1 (needs no cluster)
	hack/e2e-images.sh

minimal: ## Install the minimal chart profile (core data, auth, realtime) and check it serves (after dev-up)
	hack/minimal.sh

imported-rules: ## Enforce imported Firestore rules in the minimal profile and check them (after minimal)
	hack/imported-rules.sh

shared-cluster: ## Attack one project from another on a cluster that they share (after SHARED=1 make dev-up)
	hack/shared-cluster.sh

raise: ## Raise NATS and Postgres to our versions and change the database password while writing (after dev-up and upgrade with OLD_COMPONENTS=1)
	hack/raise.sh

drills: ## Run the operations drills (lost NATS node, lost pod, lost database, failed upgrade, every NATS volume lost) on the upgraded env (after upgrade)
	hack/drills.sh

identity-drill: ## Lose the identity provider's database, restore it from its backup, and sign in again (after upgrade)
	hack/identity-drill.sh

region-drill: ## Lose the env, NATS and the store, and build all of it again from its copy in another region (after upgrade)
	hack/region-drill.sh

zone-drill: ## Take a zone away while writing, and bring it back (after drills; the last thing to do with the cluster)
	hack/zone-drill.sh

upgrade: ## Install FROM (a git ref), write data, upgrade to this checkout and check it survived (after dev-up; FROM=origin/main)
	hack/upgrade.sh

preview: ## Preview the functions a change touches and replay the demo's events against them (after demo; BASE=origin/main PR=N)
	hack/preview.sh

demo: ## Run the flyer triage demo on the dev cluster: upload, extract, check, approve, publish (after dev-up)
	hack/demo.sh

# The website needs Hugo extended, Dart Sass, Go and Node (see website/README.md).
site: ## Build the website into website/public
	cd website && npm ci --silent && hugo --gc --minify

site-serve: ## Serve the website with live reload on http://localhost:1313
	cd website && npm ci --silent && hugo server
