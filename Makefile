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

# The Kubernetes whose kube-apiserver and etcd the tests start.
ENVTEST_K8S_VERSION ?= 1.33.0

.PHONY: envtest-assets
envtest-assets: ## Fetch kube-apiserver and etcd for the tests into bin/k8s, and print where they are
	@$(GO) tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(CURDIR)/bin -p path

.PHONY: test
test: ## Run every test
	KUBEBUILDER_ASSETS="$$($(MAKE) -s envtest-assets)" $(GO) test -timeout $(TEST_TIMEOUT) ./... $(testargs)

# The VM of nix/lab: hosts as network namespaces, each with an OVN and an Open vSwitch of its own.
HOSTS ?= 2

.PHONY: dev
dev: ## Start a VM with HOSTS=2 hosts and our programs, and let it run (4 GB of memory, no disk; needs /dev/kvm, no root)
	@HOSTS=$(HOSTS) nix/lab/dev.sh start

.PHONY: dev-load
dev-load: ## Build our programs again and restart them in the VM of make dev, or only PROG=NAME
	@nix/lab/dev.sh load $(PROG)

.PHONY: dev-sh
dev-sh: override export CMD := $(value CMD)
dev-sh: ## A shell in the VM of make dev, or CMD='on h1 ovn-nbctl show'
	@nix/lab/dev.sh sh

.PHONY: dev-stop
dev-stop: ## End the VM of make dev. Nothing of it is left
	@nix/lab/dev.sh stop

# The images (flake outputs image-<name>): ghcr.io/ectobase/<name>:<revision>.
IMAGES := ectobase-ovn-apiserver ectobase-ovn-controller ectobase-ovn-node ectobase-ovn-openvswitch ectobase-ovn-ovn

.PHONY: images
images: ## Build every image with Nix and load it into Docker
	@set -e; for i in $(IMAGES); do docker load -i "$$(nix build --no-link --print-out-paths .#image-$$i)"; done

.PHONY: test-images
test-images: images ## Run each image with --help. Nothing of them gets into the kernel
	@set -e; for i in $(IMAGES); do \
		ref="ghcr.io/ectobase/$$i:$$(nix eval --raw .#image-$$i.imageTag)"; \
		out="$$(docker run --rm "$$ref" --help 2>&1)" || { echo "$$ref --help failed: $$out"; exit 1; }; \
		test -n "$$out" || { echo "$$ref --help printed nothing"; exit 1; }; \
		echo "ok $$ref"; \
	done

CHART := deploy/helm/ectobase-provider-ovn

.PHONY: test-chart
test-chart: ## Lint, render and validate the chart (kubeconform, Kubernetes 1.33), and compare its golden file
	SKIP_DEFAULTS=1 hack/test-chart.sh $(CHART) ectobase-ovn-system cell

.PHONY: chart-golden
chart-golden: ## Rewrite the golden file of the chart from its render
	SKIP_DEFAULTS=1 UPDATE_GOLDEN=1 hack/test-chart.sh $(CHART) ectobase-ovn-system cell

.PHONY: test-ovn
test-ovn: ## Run test/ovn in such a VM, and throw it away. RUN=TestPing for one, KEEP=1 keeps the log (4 GB of memory, no disk; needs /dev/kvm, no root)
	@RUN='$(RUN)' KEEP='$(KEEP)' nix/lab/dev.sh test

.PHONY: test-install
test-install: ## Install core and the provider from their charts in the Kubernetes of a VM, and throw it away (5 minutes, 6 GB of memory; needs /dev/kvm, no root)
	@nix/lab/dev.sh install

.PHONY: test-hosts
test-hosts: ## VMs of customers on two hosts, each a VM with a kernel of its own: moves, security groups, restarts, a load balancer, and three ways to lose a host. RUN="moves power" for some of it (33 minutes, 9 GB of memory; needs /dev/kvm with nested virtualization, no root)
	@RUN='$(RUN)' nix/lab/dev.sh hosts

.PHONY: test-forwarders
test-forwarders: ## VPCs with public addresses of their own: two hosts, three forwarders and a router, each a VM with a kernel of its own. RUN="away cut" for some of it (30 minutes, 10 GB of memory; needs /dev/kvm with nested virtualization, no root)
	@RUN='$(RUN)' nix/lab/dev.sh forwarders

.PHONY: test-sim
test-sim: ## Run test/sim: core's simulator with our programs, and with agents without a kernel. RUN=TestScenarios SCENARIO='host-loss cell-loss' for some of it (40 minutes, 8 GB of memory; needs Nix, no root, no VM)
	sim="$$(nix build --no-link --print-out-paths .#sim)" && ECTOBASE_SIM_BINARY="$$sim/ectoctl-sim" ECTOBASE_SIM_KUBERNETES_BINARIES="$$sim" SCENARIO='$(SCENARIO)' \
		$(GO) test -timeout 60m -count=1 -parallel 4 -v $(if $(RUN),-run '$(RUN)') ./test/sim $(testargs)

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
