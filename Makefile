# Variables
BINARY_NAME=sandbox-manager
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GOLANGCI_LINT_VERSION ?= v2.13.2
## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

# Sandbox Gateway variables
GATEWAY_PLUGIN_NAME ?= sandbox-gateway
GATEWAY_SO_FILE ?= $(GATEWAY_PLUGIN_NAME).so


# Default target
# Image URL to use all building/pushing image targets
CONTROLLER_IMG ?= agent-sandbox-controller:latest
MANAGER_IMG ?= sandbox-manager:latest
RUNTIME_IMG ?= agent-runtime:latest
IDENTITY_PROVIDER_IMG ?= agent-identity-provider:latest
GATEWAY_IMG ?= $(GATEWAY_PLUGIN_NAME):latest
SANDBOX_CHECKPOINT_DAEMON_IMG ?= sandbox-checkpoint-daemon:latest
PLATFORMS ?= linux/amd64,linux/arm64

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=controller-role crd:generateEmbeddedObjectMeta=true webhook paths="./api/..." paths="./pkg/..." paths="./cmd/..." output:crd:artifacts:config=config/crd/bases output:webhook:artifacts:config=config/webhook

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."
	@hack/generate_client.sh

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: fmt-imports
fmt-imports: ## Format Go import ordering using gci.
	@bash hack/fmt-imports.sh

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

build: generate fmt vet manifests ## Build manager binary.
	go build -o bin/agent-sandbox-controller ./cmd/agent-sandbox-controller

.PHONY: build-okactl
build-okactl: ## Build okactl CLI binary.
	go build -o bin/okactl ./cmd/okactl

.PHONY: build-agent-identity-provider
build-agent-identity-provider: ## Build agent-identity-provider binary.
	go build -o bin/agent-identity-provider ./cmd/agent-identity-provider


# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= sandbox-operator-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

.PHONY: docker-build-controller
docker-build-controller: ## Build docker image for agent-sandbox-controller.
	docker build -f dockerfiles/agent-sandbox-controller.Dockerfile -t ${CONTROLLER_IMG} .

.PHONY: docker-buildx-controller
docker-buildx-controller: ## Build multi-platform docker image for agent-sandbox-controller.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/agent-sandbox-controller.Dockerfile -t ${CONTROLLER_IMG} .

.PHONY: docker-pushx-controller
docker-pushx-controller: ## Build and push multi-platform docker image for agent-sandbox-controller.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/agent-sandbox-controller.Dockerfile -t ${CONTROLLER_IMG} --push .

.PHONY: docker-build-manager
docker-build-manager: ## Build docker image for sandbox-manager.
	docker build -f dockerfiles/sandbox-manager.Dockerfile -t ${MANAGER_IMG} .

.PHONY: docker-buildx-manager
docker-buildx-manager: ## Build multi-platform docker image for sandbox-manager.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-manager.Dockerfile -t ${MANAGER_IMG} .

.PHONY: docker-pushx-manager
docker-pushx-manager: ## Build and push multi-platform docker image for sandbox-manager.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-manager.Dockerfile -t ${MANAGER_IMG} --push .

.PHONY: docker-build-identity-provider
docker-build-identity-provider: ## Build docker image for agent-identity-provider.
	docker build -f dockerfiles/agent-identity-provider.Dockerfile -t ${IDENTITY_PROVIDER_IMG} .

.PHONY: docker-buildx-identity-provider
docker-buildx-identity-provider: ## Build multi-platform docker image for agent-identity-provider.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/agent-identity-provider.Dockerfile -t ${IDENTITY_PROVIDER_IMG} .

.PHONY: docker-pushx-identity-provider
docker-pushx-identity-provider: ## Build and push multi-platform docker image for agent-identity-provider.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/agent-identity-provider.Dockerfile -t ${IDENTITY_PROVIDER_IMG} --push .

# RUNTIME_VERSION stamps the agent-runtime binary with the revision it was built
# from (nearest agent-runtime tag + commit + dirty marker), falling back to the
# bare commit when no such tag exists and to "dev" outside a git tree. The tag
# filter matters: this repo tags several components, so an unfiltered
# `git describe` would label agent-runtime with an unrelated component's tag.
# .dockerignore excludes .git from the build context, so the value must be
# resolved here and handed to the image build as the VERSION build-arg.
RUNTIME_VERSION ?= $(shell git describe --tags --always --dirty --match 'agent-runtime-v*' 2>/dev/null || echo "dev")

.PHONY: docker-build-runtime
docker-build-runtime: ## Build docker image for agent-runtime.
	docker build --build-arg VERSION=$(RUNTIME_VERSION) -f dockerfiles/agent-runtime.Dockerfile -t ${RUNTIME_IMG} .

.PHONY: docker-buildx-runtime
docker-buildx-runtime: ## Build multi-platform docker image for agent-runtime.
	docker buildx build --platform=$(PLATFORMS) --build-arg VERSION=$(RUNTIME_VERSION) -f dockerfiles/agent-runtime.Dockerfile -t ${RUNTIME_IMG} .

.PHONY: docker-pushx-runtime
docker-pushx-runtime: ## Build and push multi-platform docker image for agent-runtime.
	docker buildx build --platform=$(PLATFORMS) --build-arg VERSION=$(RUNTIME_VERSION) -f dockerfiles/agent-runtime.Dockerfile -t ${RUNTIME_IMG} --push .

.PHONY: build-sandbox-gateway
build-sandbox-gateway: $(LOCALBIN) ## Build sandbox-gateway plugin binary.
	CGO_ENABLED=1 go build -buildmode=c-shared -trimpath -ldflags="-s -w" -o $(GATEWAY_SO_FILE) ./cmd/sandbox-gateway/.
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(LOCALBIN)/sandbox-gateway-cert-init ./cmd/sandbox-gateway-cert-init/.

.PHONY: docker-build-sandbox-gateway
docker-build-sandbox-gateway: ## Build docker image for sandbox-gateway.
	docker build -f dockerfiles/sandbox-gateway.Dockerfile -t ${GATEWAY_IMG} .

.PHONY: docker-buildx-sandbox-gateway
docker-buildx-sandbox-gateway: ## Build multi-platform docker image for sandbox-gateway.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-gateway.Dockerfile -t ${GATEWAY_IMG} .

.PHONY: docker-pushx-sandbox-gateway
docker-pushx-sandbox-gateway: ## Build and push multi-platform docker image for sandbox-gateway.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-gateway.Dockerfile -t ${GATEWAY_IMG} --push .

.PHONY: docker-build-sandbox-checkpoint-daemon
docker-build-sandbox-checkpoint-daemon: ## Build docker image for the sandbox checkpoint daemon.
	docker build -f dockerfiles/sandbox-checkpoint-daemon.Dockerfile -t ${SANDBOX_CHECKPOINT_DAEMON_IMG} .

.PHONY: docker-buildx-sandbox-checkpoint-daemon
docker-buildx-sandbox-checkpoint-daemon: ## Build multi-platform docker image for the sandbox checkpoint daemon.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-checkpoint-daemon.Dockerfile -t ${SANDBOX_CHECKPOINT_DAEMON_IMG} .

.PHONY: docker-pushx-sandbox-checkpoint-daemon
docker-pushx-sandbox-checkpoint-daemon: ## Build and push multi-platform docker image for the sandbox checkpoint daemon.
	docker buildx build --platform=$(PLATFORMS) -f dockerfiles/sandbox-checkpoint-daemon.Dockerfile -t ${SANDBOX_CHECKPOINT_DAEMON_IMG} --push .

# VERSION is derived from the nearest git tag; falls back to "dev" in untagged repos.
STORAGE_CLI_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")

.PHONY: build-storage-cli
build-storage-cli: ## Build sandbox-runtime-storage (storage-cli) binary with version injected via ldflags.
	go build -trimpath -ldflags="-s -w -X main.version=$(STORAGE_CLI_VERSION)" \
		-o bin/sandbox-runtime-storage ./pkg/agent-runtime/storage-cli/

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install-crd
install-crd: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall-crd
uninstall-crd: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy-sandbox-manager
deploy-sandbox-manager: kustomize
	$(KUSTOMIZE) build config/sandbox-manager/ | kubectl apply -f -

.PHONY: deploy-agent-sandbox-controller
deploy-agent-sandbox-controller: kustomize
	$(KUSTOMIZE) build config/default/ | kubectl apply -f -

.PHONY: deploy-sandbox-gateway
deploy-sandbox-gateway: kustomize
	$(KUSTOMIZE) build config/sandbox-gateway/ | kubectl apply -f -

.PHONY: deploy-sandbox-gateway-runtime-mtls
deploy-sandbox-gateway-runtime-mtls: kustomize
	$(KUSTOMIZE) build config/sandbox-gateway-runtime-mtls/ | kubectl apply -f -

.PHONY: undeploy-sandbox-manager
undeploy-sandbox-manager: kustomize
	$(KUSTOMIZE) build config/sandbox-manager/ | kubectl delete -f -

.PHONY: undeploy-sandbox-gateway
undeploy-sandbox-gateway: kustomize
	$(KUSTOMIZE) build config/sandbox-gateway/ | kubectl delete -f -

.PHONY: undeploy-sandbox-gateway-runtime-mtls
undeploy-sandbox-gateway-runtime-mtls: kustomize
	$(KUSTOMIZE) build config/sandbox-gateway-runtime-mtls/ | kubectl delete -f -

.PHONY: undeploy-agent-sandbox-controller
undeploy-agent-sandbox-controller: kustomize
	$(KUSTOMIZE) build config/undeploy/ | kubectl delete -f -

.PHONY: undeploy-all
undeploy-all: undeploy-sandbox-manager undeploy-agent-sandbox-controller

##@ Dependencies

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
# controller-gen is declared as a tool directive in tools.mod (see the comment
# near the "deps" target for the tools.mod sync mechanism) and runs through
# the module toolchain instead of a go-install-tool download. GOWORK=off and
# -mod=readonly pin dependency resolution to tools.mod, bypassing any active
# Go workspace (incompatible with -modfile) and the main module's vendor tree
# (which lacks the tool-only dependencies); go tool cannot pass -mod, so the
# generator is invoked with go run.
CONTROLLER_GEN ?= GOWORK=off go run -mod=readonly -modfile=tools.mod sigs.k8s.io/controller-tools/cmd/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.6.0
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')

# Run tests
# -p 1 runs test binaries serially: pkg/proxy, pkg/sandbox-manager and
# pkg/servers/e2b bind the fixed route-refresh (7789) and ext-proc (9002)
# ports, and a bind failure is now a hard test failure. Drop it once those
# listeners take injectable ports.
# -coverpkg credits a package's coverage from every test binary that exercises
# it, not just its own. Lower-layer packages (e.g. pkg/cache) are driven through
# upper-layer controller/infra tests, so without this their cross-package
# coverage is dropped and project/patch coverage under-reports.
.PHONY: test
test:
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" go test -race -p 1 ./pkg/... -coverpkg=./pkg/... -coverprofile raw-cover.out
	grep -v "pkg/client" raw-cover.out > cover.out

# Keep API schema and real admission checks separate from pkg coverage.
# Resolve assets in the shell so setup failures cannot silently skip admission.
.PHONY: test-api
test-api: envtest
	@envtest_assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" && \
		test -n "$$envtest_assets" && \
		KUBEBUILDER_ASSETS="$$envtest_assets" go test -race ./api/v1alpha1 -count=1

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: deploy-crd
deploy-crd: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/sandbox-controller && $(KUSTOMIZE) edit set image controller=${CONTROLLER_IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: controller-gen
controller-gen: ## Tidy tools.mod, which pins the code generation tools as tool directives.
	go mod tidy -modfile=tools.mod

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package

# Install dependencies
#
# tools.mod mirrors go.mod (same module path, same dependency versions) and adds
# tool directives for the code generation tools: controller-gen
# (sigs.k8s.io/controller-tools) and the client generators
# (k8s.io/code-generator). Whenever dependencies are upgraded in go.mod, apply
# the same upgrades to tools.mod and re-run tidy so both files and tools.sum
# stay in sync; `make deps` tidies both module files.
.PHONY: deps
deps:
	go mod tidy
	go mod tidy -modfile=tools.mod

define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $$(realpath $(1)-$(3)) $(1)
endef

# Derived from go.mod like ENVTEST_VERSION above: the ginkgo CLI must match the
# version of the library the e2e package links, or every e2e job warns about the
# mismatch.
GINKGO_VERSION ?= $(shell go list -m -f "{{ .Version }}" github.com/onsi/ginkgo/v2)
GINKGO = $(shell pwd)/bin/ginkgo
ginkgo: ## Download ginkgo locally if necessary.
	$(call go-install-tool,$(GINKGO),github.com/onsi/ginkgo/v2/ginkgo,$(GINKGO_VERSION))
