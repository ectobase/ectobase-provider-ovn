# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0

GO ?= go
TEST_TIMEOUT ?= 30m

.PHONY: all
all: build

.PHONY: build
build: ## Build every package
	$(GO) build ./...

.PHONY: generate
generate: ## Write the generated code of the API types (after every change of them)
	hack/update-codegen.sh

.PHONY: generated
generated: tidy generate vendor-hash ## Bring every generated file up to date (CI checks it)

.PHONY: ci
ci: ## Run a group of CI, GROUP=NAME, or list the groups
	hack/ci.sh $(if $(GROUP),run $(GROUP),list)

.PHONY: fmt
fmt: ## Format the sources
	golangci-lint fmt ./...

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run ./...

.PHONY: tidy
tidy: ## Tidy go.mod (never prompts for git credentials)
	GOWORK=off GIT_TERMINAL_PROMPT=0 $(GO) mod tidy

# hack/ci.sh asks for them. No test needs an API server yet.
.PHONY: envtest-assets
envtest-assets:
	@:

.PHONY: test
test: ## Run every test
	$(GO) test -timeout $(TEST_TIMEOUT) ./... $(testargs)

.PHONY: models
models: ## Check the quick models of models/tla (seconds)
	models/tla/check.sh quick

.PHONY: models-all
models-all: ## Check every model of models/tla, and that each mutation breaks one (minutes)
	models/tla/check.sh

# The package whose vendor directory nix/vendor-hash pins.
VENDOR_PACKAGE := ectobase-provider-ovn

.PHONY: vendor-hash
vendor-hash: ## Set nix/vendor-hash to the Go modules of go.mod and go.sum (after every change of them)
	hack/update-vendor-hash.sh $(VENDOR_PACKAGE)

# The sibling checkouts make dev-workspace puts into ../go.work.
WORKSPACE_MODULES ?= ectobase ectobase/eri ectobase-provider-ovn

.PHONY: dev-workspace
dev-workspace: ## Write ../go.work using the sibling checkouts, for local multi-repo work (untracked; GOWORK=off ignores it)
	hack/dev-workspace.sh $(WORKSPACE_MODULES)

.PHONY: bump-core
bump-core: ## Require core's ERI module at REV, a pushed core commit: go.mod, go.sum, flake.nix, flake.lock and nix/vendor-hash
	@test -n "$(REV)" || { echo "usage: make bump-core REV=<core commit>"; exit 2; }
	hack/bump-core.sh $(REV) $(VENDOR_PACKAGE)
