# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.42.3

# Match go.mod and the pinned tools. Environment and command-line overrides win.
export GOTOOLCHAIN ?= go1.26.7

# The Go command used by every recipe.
GO ?= go

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
# Pass GOTOOLCHAIN explicitly to $(shell): Make 3.81 does not export it there.
ifeq (,$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOBIN))
GOBIN=$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOPATH)/bin
else
GOBIN=$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOBIN)
endif

# Container tool (docker or podman)
CONTAINER_TOOL ?= $(notdir $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null))

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

# Root directory
ROOT_DIR := $(dir $(realpath $(firstword $(MAKEFILE_LIST))))

# Tool versioning
TOOL_MOD := $(ROOT_DIR)tools/go.mod
gotool = $(GO) tool -modfile="$(TOOL_MOD)" $(1)

# Tool shortcuts
CONTROLLER_GEN := $(call gotool,controller-gen)
GOLANGCI_LINT := $(call gotool,golangci-lint)
KUSTOMIZE := $(call gotool,kustomize)
SETUP_ENVTEST := $(call gotool,setup-envtest)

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
manifests: ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	$(GO) fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	$(GO) vet -tags=upgrade_e2e ./...

.PHONY: gofmt
gofmt: fmt ## Alias for fmt (used by the hyperfleet-gofmt pre-commit hook).

.PHONY: go-vet
go-vet: vet ## Alias for vet (used by the hyperfleet-go-vet pre-commit hook).

.PHONY: install-hooks
install-hooks: ## Install pre-commit hooks.
	pre-commit install

##@ Unit/Integration Testing
ENVTEST_K8S_VERSION ?= $(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')

.PHONY: setup-envtest
setup-envtest: $(LOCALBIN) ## Download the envtest binaries (etcd, kube-apiserver) into the local bin directory.
	$(SETUP_ENVTEST) use '$(ENVTEST_K8S_VERSION)' --bin-dir $(LOCALBIN) -p path

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use '$(ENVTEST_K8S_VERSION)' --bin-dir $(LOCALBIN) -p path)" $(GO) test $$($(GO) list ./... | grep -v '/test/e2e$$') -coverprofile cover.out


##@ E2E Cluster Testing

# Kind Targets
KIND_CLUSTER ?= hyperfleet-operator-test-e2e
KIND_NODE_IMAGE ?= kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5

.PHONY: check-kind
check-kind: ## Check if Kind is installed, exit with error if not.
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}

.PHONY: setup-kind-cluster
setup-kind-cluster: check-kind ## Set up a Kind cluster for e2e tests if it does not exist
	@clusters="$$($(KIND) get clusters)"; \
	if printf '%s\n' "$$clusters" | grep -Fxq -- "$(KIND_CLUSTER)"; then \
		echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation."; \
	else \
		echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
		$(KIND) create cluster --name $(KIND_CLUSTER) --image $(KIND_NODE_IMAGE); \
	fi

.PHONY: destroy-kind-cluster
destroy-kind-cluster: check-kind ## Destroy the Kind cluster used for e2e tests
	$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: pre-e2e-checks
pre-e2e-checks: ## Check for required environment variables and files for e2e tests.
	@if [ -z "$$KUBECONFIG" ]; then \
		echo "ERROR: KUBECONFIG must be set to the target cluster's kubeconfig."; \
		exit 1; \
	fi
	@if [ ! -f "$$KUBECONFIG" ]; then \
		echo "ERROR: KUBECONFIG file $$KUBECONFIG does not exist."; \
		exit 1; \
	fi

# Within test-e2e-kind, --skip-cert-manager-install=false; enable only when a compatible
# cert-manager is already present.
SKIP_CERT_MANAGER_INSTALL ?= false
E2E_KIND_FLAGS ?=
.PHONY: test-e2e-kind
test-e2e-kind: setup-kind-cluster manifests generate fmt vet pre-e2e-checks ## Run the e2e tests in a kind-cluster
	KIND_CLUSTER=$(KIND_CLUSTER) $(GO) test ./test/e2e/ -v -ginkgo.v --kind-mode=true --skip-cert-manager-install=$(SKIP_CERT_MANAGER_INSTALL) $(E2E_KIND_FLAGS)
	$(MAKE) destroy-kind-cluster KIND_CLUSTER=$(KIND_CLUSTER)

.PHONY: test-e2e-gateway-kind
test-e2e-gateway-kind: ## Run the clean gateway install and lifecycle e2e test in a disposable kind cluster
	$(MAKE) test-e2e-kind SKIP_CERT_MANAGER_INSTALL=true E2E_KIND_FLAGS='-timeout=25m --gateway-kind=true -ginkgo.label-filter=gateway-kind'

# Requires KUBECONFIG pointing at a cluster where the operator is already
# running (e.g. installed via operator-sdk run bundle). The bundle install
# provides the namespace, CRDs, RBAC, and deployment; this target does not
# create or install any of them.
.PHONY: test-e2e-ci
test-e2e-ci: manifests generate fmt vet pre-e2e-checks ## Run the e2e tests against a cluster with the operator already installed. Requires KUBECONFIG.
	$(GO) test ./test/e2e/ -v -ginkgo.v --kind-mode=false --namespace=$(OPERATOR_NAMESPACE)

##@ Local Kind Dev

CERT_MANAGER_VERSION ?= v1.21.3
CERT_MANAGER_URL ?= https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml
LOCAL_KIND_CLUSTER ?= hyperfleet
LOCAL_IMG ?= localhost/hyperfleet-operator:dev-local
LOCAL_PLATFORM ?= linux/$(shell $(GO) env GOARCH | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')
# BUILD_IMAGES controls whether local-up-kind builds the operator image.
# true (default): build from current checkout and load it — like hyperfleet-infra's local-up-kind with BUILD_IMAGES=true.
# false: skip build, reuse whatever LOCAL_IMG already points at (e.g. a pre-built or pushed image).
BUILD_IMAGES ?= true

.PHONY: check-kubectl
check-kubectl: ## Check if kubectl is installed.
	@command -v $(KUBECTL) >/dev/null 2>&1 || { echo "kubectl is not installed"; exit 1; }

.PHONY: check-local-kind-context
check-local-kind-context: check-kind check-kubectl ## Verify kubectl points at the selected local Kind cluster.
	@KIND=$(KIND) KUBECTL=$(KUBECTL) LOCAL_KIND_CLUSTER=$(LOCAL_KIND_CLUSTER) ./hack/local-kind/check-context.sh

.PHONY: install-cert-manager
install-cert-manager: check-local-kind-context ## Install cert-manager on the selected local Kind cluster.
	@echo "Installing cert-manager $(CERT_MANAGER_VERSION)..."
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) apply -f $(CERT_MANAGER_URL)
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) wait --for=condition=Available deployment/cert-manager deployment/cert-manager-cainjector deployment/cert-manager-webhook --namespace cert-manager --timeout=180s
	@deadline=$$((SECONDS + 180)); until printf '%s\n' 'apiVersion: cert-manager.io/v1' 'kind: Issuer' 'metadata:' '  name: local-kind-webhook-check' 'spec:' '  selfSigned: {}' | \
		$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) --request-timeout=5s -n cert-manager create --dry-run=server -f - >/dev/null 2>&1; do \
		if [ "$$SECONDS" -ge "$$deadline" ]; then echo "ERROR: cert-manager admission webhook did not become ready" >&2; exit 1; fi; \
		sleep 2; \
	done
	@echo "OK: cert-manager installed"

.PHONY: uninstall-cert-manager
uninstall-cert-manager: check-local-kind-context ## Uninstall cert-manager from the selected local Kind cluster.
	@echo "Uninstalling cert-manager $(CERT_MANAGER_VERSION)..."
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) delete -f $(CERT_MANAGER_URL) --ignore-not-found
	@echo "OK: cert-manager uninstalled"

.PHONY: local-kind-load-image
local-kind-load-image: check-kind check-container-tool ## Build and load operator image into kind (docker/podman aware).
ifeq ($(BUILD_IMAGES),true)
	@echo "Building operator image $(LOCAL_IMG) for $(LOCAL_PLATFORM) with $(CONTAINER_TOOL)..."
	@$(MAKE) image OPERATOR_IMG=$(LOCAL_IMG) PLATFORM=$(LOCAL_PLATFORM) CONTAINER_TOOL=$(CONTAINER_TOOL)
else
	@if [ "$(BUILD_IMAGES)" != "false" ]; then echo "ERROR: BUILD_IMAGES must be true or false" >&2; exit 1; fi
	@echo "BUILD_IMAGES=false: skipping image build, reusing $(LOCAL_IMG)"
	@$(CONTAINER_TOOL) inspect $(LOCAL_IMG) >/dev/null 2>&1 || { echo "ERROR: image $(LOCAL_IMG) not found locally; build it with 'make image OPERATOR_IMG=$(LOCAL_IMG)' or set BUILD_IMAGES=true"; exit 1; }
endif
	@echo "Loading image into kind cluster $(LOCAL_KIND_CLUSTER)..."
	@if [ "$(CONTAINER_TOOL)" = "podman" ]; then \
		tmpdir=$$(mktemp -d); \
		trap 'rm -rf -- "$$tmpdir"' EXIT; \
		trap 'exit 130' INT; trap 'exit 143' TERM; trap 'exit 129' HUP; \
		archive="$$tmpdir/operator.tar"; \
		echo "Saving image with podman..."; \
		podman save --format docker-archive -o "$$archive" $(LOCAL_IMG); \
		echo "Loading archive into kind..."; \
		$(KIND) load image-archive "$$archive" --name $(LOCAL_KIND_CLUSTER); \
	else \
		$(KIND) load docker-image $(LOCAL_IMG) --name $(LOCAL_KIND_CLUSTER); \
	fi
	@echo "OK: image loaded"

.PHONY: local-kind-deploy-operator
local-kind-deploy-operator: check-local-kind-context check-container-tool ## Install CRDs and deploy operator into kind.
	@echo "Installing CRDs and deploying operator $(LOCAL_IMG)..."
	@OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) LOCAL_IMG=$(LOCAL_IMG) CONTAINER_TOOL=$(CONTAINER_TOOL) KIND=$(KIND) KUBECTL=$(KUBECTL) LOCAL_KIND_CLUSTER=$(LOCAL_KIND_CLUSTER) ./hack/local-kind/deploy.sh
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) -n $(OPERATOR_NAMESPACE) rollout status deployment/hyperfleet-operator-controller-manager --timeout=120s
	@echo "OK: operator deployed"

.PHONY: local-kind-prereqs
local-kind-prereqs: check-local-kind-context ## Provision PostgreSQL, RabbitMQ and the Secrets they need (hack/local-kind).
	@OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) KIND=$(KIND) KUBECTL=$(KUBECTL) LOCAL_KIND_CLUSTER=$(LOCAL_KIND_CLUSTER) ./hack/local-kind/prereqs.sh

.PHONY: local-kind-apply-cr
local-kind-apply-cr: check-local-kind-context ## Apply the sample HyperFleetConfig.
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) apply -f config/samples/hyperfleet_v1alpha1_hyperfleetconfig.yaml
	@echo "Inspect: kubectl get hyperfleetconfig cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}){\"\\n\"}{end}'"

.PHONY: local-up-kind
local-up-kind: check-kind check-container-tool ## Create a kind cluster with the operator and everything a HyperFleetConfig needs (docker/podman).
	@echo "Cluster: $(LOCAL_KIND_CLUSTER), Namespace: $(OPERATOR_NAMESPACE), Image: $(LOCAL_IMG), Platform: $(LOCAL_PLATFORM), Tool: $(CONTAINER_TOOL), Build: $(BUILD_IMAGES)"
	@$(MAKE) setup-kind-cluster KIND_CLUSTER=$(LOCAL_KIND_CLUSTER)
	@$(KIND) export kubeconfig --name $(LOCAL_KIND_CLUSTER)
	@$(MAKE) install-cert-manager
	@$(MAKE) local-kind-load-image
	@$(MAKE) local-kind-deploy-operator
	@$(MAKE) local-kind-prereqs
	@$(MAKE) local-kind-apply-cr
	@$(KUBECTL) --context kind-$(LOCAL_KIND_CLUSTER) get pods -n $(OPERATOR_NAMESPACE)

.PHONY: local-down-kind
local-down-kind: check-kind ## Delete the local kind cluster.
	@$(KIND) delete cluster --name $(LOCAL_KIND_CLUSTER)

##@ Upgrade Testing

# The OLM upgrade suite runs against a prepared cluster and consumes
# published bundle/catalog images.
# It does not run the operator image build, test-e2e-kind, or deploy local CRDS
# Only the live entrypoint (upgrade_e2e_test.go) carries the upgrade_e2e build
# tag, so `make test` runs the package's helper unit tests while the
# 2h+ live upgrade is excluded unless invoked via -tags=upgrade_e2e.
export KUBECONFIG OLM_CATALOG_IMAGE UPGRADE_FROM_BUNDLE UPGRADE_TO_BUNDLE OLM_CHANNEL
export UPGRADE_SCENARIO UPGRADE_NAMESPACE UPGRADE_TIMEOUT UPGRADE_RETAIN_ON_SUCCESS OPM PODMAN ARTIFACT_DIR

.PHONY: test-e2e-upgrade
test-e2e-upgrade: opm ## Test a published N-1 -> N OLM Classic upgrade on a prepared isolated cluster.
	@for path_var in KUBECONFIG UPGRADE_SCENARIO ARTIFACT_DIR; do \
		path_value="$${!path_var}"; \
		if [[ -n "$$path_value" && "$$path_value" != /* ]]; then \
			printf -v "$$path_var" '%s/%s' "$$PWD" "$$path_value"; export "$$path_var"; \
		fi; \
	done; \
	test -n "$$ARTIFACT_DIR" || { echo "ARTIFACT_DIR is required" >&2; exit 1; }; \
	UPGRADE_CLEANUP_ONLY=false $(GO) test -tags=upgrade_e2e ./test/e2e/upgrade -run '^TestOLMUpgrade$$' -count=1 -timeout=2h30m -v \
		-args -ginkgo.timeout=2h -ginkgo.junit-report="$$ARTIFACT_DIR/junit-upgrade.xml"

.PHONY: cleanup-e2e-upgrade
cleanup-e2e-upgrade: ## Clean a retained upgrade run using its UID-bound ARTIFACT_DIR/cleanup.json receipt.
	@for path_var in KUBECONFIG ARTIFACT_DIR; do \
		path_value="$${!path_var}"; \
		if [[ -n "$$path_value" && "$$path_value" != /* ]]; then \
			printf -v "$$path_var" '%s/%s' "$$PWD" "$$path_value"; export "$$path_var"; \
		fi; \
	done; \
	UPGRADE_CLEANUP_ONLY=true $(GO) test -tags=upgrade_e2e ./test/e2e/upgrade -run '^TestOLMUpgrade$$' -count=1 -timeout=45m -v \
		-args -ginkgo.timeout=15m

##@ Lint

.PHONY: lint
lint: ## Run golangci-lint.
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

##@ Build

OC_MIRROR_IMAGE ?= hyperfleet-oc-mirror:local
# Disposable destination registry used only by test-disconnected-mirror to
# simulate the disconnected mirror; it is not the source or production registry.
REGISTRY_IMAGE ?= docker.io/library/registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373

.PHONY: build-oc-mirror-image
build-oc-mirror-image: check-container-tool ## Build the containerized oc-mirror runner.
	"$(CONTAINER_TOOL)" build --platform "$(PLATFORM)" -f hack/oc-mirror.Dockerfile -t "$(OC_MIRROR_IMAGE)" .

.PHONY: test-disconnected-mirror
test-disconnected-mirror: build-oc-mirror-image ## Test catalog archive import using a catalog archive (no cluster install).
	"$(CONTAINER_TOOL)" pull --platform "$(PLATFORM)" "$(REGISTRY_IMAGE)"
	CONTAINER_TOOL="$(CONTAINER_TOOL)" OC_MIRROR_IMAGE="$(OC_MIRROR_IMAGE)" \
		CATALOG_IMG="$(CATALOG_IMG)" \
		REGISTRY_IMAGE="$(REGISTRY_IMAGE)" REGISTRY_AUTH_FILE="$(REGISTRY_AUTH_FILE)" CONTAINER_DNS="$(CONTAINER_DNS)" MIRROR_PLATFORM="$(PLATFORM)" \
		./hack/test-disconnected-mirror.sh

.PHONY: build
build: ## Build manager binary.
	$(GO) build $(GOFLAGS) -ldflags="-s -w -X github.com/openshift-hyperfleet/hyperfleet-operator/internal/version.version=$(APP_VERSION) -X github.com/openshift-hyperfleet/hyperfleet-operator/internal/version.commit=$(GIT_SHA)" -o bin/manager ./cmd

.PHONY: build-related-images-validator
build-related-images-validator: ## Build the bundle validator (build-time tooling, not a shipped service).
	$(GO) build $(GOFLAGS) -o bin/related-images-validator ./validators/related-images/

# OPERATOR_NAMESPACE is the namespace the operator creates operands in. In-cluster
# it comes from the downward API; for `make run` it defaults here so local dev works.
# Override with e.g. `make run OPERATOR_NAMESPACE=my-ns`.
OPERATOR_NAMESPACE ?= hyperfleet-system

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) $(GO) run $(GOFLAGS) ./cmd


##@ Container Images

# Image configuration
PLATFORM ?= linux/amd64
QUAY_USER ?=
QUAY_REPO ?= $(if $(QUAY_USER),$(QUAY_USER),openshift-hyperfleet)
IMG_REGISTRY ?= quay.io/$(QUAY_REPO)
IMG_NAME ?= hyperfleet-operator
IMG_TAG ?= $(APP_VERSION)
OPERATOR_IMG ?= $(IMG_REGISTRY)/$(IMG_NAME):$(IMG_TAG)
export RELATED_IMAGE_HYPERFLEET_OPERATOR ?= $(OPERATOR_IMG)
export RELATED_IMAGE_HYPERFLEET_API ?= quay.io/redhat-services-prod/hyperfleet-tenant/hyperfleet/hyperfleet-api:latest
export RELATED_IMAGE_HYPERFLEET_SENTINEL ?= quay.io/redhat-services-prod/hyperfleet-tenant/hyperfleet/hyperfleet-sentinel:latest
export RELATED_IMAGE_HYPERFLEET_DESIRE_STORE ?= quay.io/redhat-services-prod/hyperfleet-tenant/hyperfleet/hyperfleet-desire-store:latest
export RELATED_IMAGE_HYPERFLEET_GATEWAY_AUTHORINO ?= registry.redhat.io/rhcl-1/authorino-rhel9@sha256:fb72464b7c88f036afad7667ccdbe7a465919a5722f492e7da3598399ac13c16
export RELATED_IMAGE_HYPERFLEET_GATEWAY_ENVOY ?= registry.redhat.io/openshift-service-mesh/istio-proxyv2-rhel9@sha256:ae0042b86a8eb4cbf5c784f24a4ddebfff23e69e972f812aa31f30e800f68954
# Sentinel broker backend: rabbitmq (the operator's default, no extra settings) or
# googlepubsub, which also needs BROKER_GOOGLEPUBSUB_PROJECT_ID. Only googlepubsub
# adds broker variables to the operator Deployment (config/overlays/googlepubsub).
BROKER_TYPE ?= rabbitmq
export BROKER_GOOGLEPUBSUB_PROJECT_ID ?=

# Base image for production builds - matches Dockerfile default
# Override with DEV_BASE_IMAGE for dev builds (see image-dev target)
BASE_IMAGE ?= registry.access.redhat.com/ubi9/ubi-minimal:latest

APP_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.0.0-dev")
GIT_SHA ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
GIT_DIRTY ?= $(shell [ -z "$$(git status --porcelain 2>/dev/null)" ] || echo "-modified")

# For container builds, use linux by default; override PLATFORM to build for other platforms (e.g. linux/arm64)

# FIPS mode is turned on only in the container image build. See the Dockerfile.
CGO_ENABLED ?= 1
export CGO_ENABLED
GOFLAGS ?= -trimpath
# `make run` uses `go run` directly, so it won't embed APP_VERSION/GIT_SHA (see internal/version).

# shell-quote safely single-quotes $(1) for use as one shell word.
shell-quote = '$(subst ','\'',$(1))'

.PHONY: check-container-tool
check-container-tool:
ifndef CONTAINER_TOOL
	@echo "Error: No container tool found (docker or podman)"
	@exit 1
else ifeq ($(CONTAINER_TOOL),docker)
else ifeq ($(CONTAINER_TOOL),podman)
else
	@echo "Error: Unsupported CONTAINER_TOOL" $(call shell-quote,$(CONTAINER_TOOL)) "(must be docker or podman)"
	@exit 1
endif

.PHONY: image
image: check-container-tool manifests generate fmt vet ## Build container image with configurable registry/tag
	@echo "Building container image $(OPERATOR_IMG)..."
	$(CONTAINER_TOOL) build \
		--platform $(PLATFORM) \
		--build-arg BASE_IMAGE=$(BASE_IMAGE) \
		--build-arg APP_VERSION=$(APP_VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		-t $(OPERATOR_IMG) .
	@echo "Image built: $(OPERATOR_IMG)"
	@echo "$(OPERATOR_IMG)"

.PHONY: image-push
image-push: check-container-tool ## Push container image to registry
	@echo "Pushing image $(OPERATOR_IMG)..."
	$(CONTAINER_TOOL) push $(OPERATOR_IMG)
	@echo "Image pushed: $(OPERATOR_IMG)"

.PHONY: image-build-push
image-build-push: image image-push ## Build and push container image to registry

.PHONY: check-quay-user
check-quay-user:
ifeq ($(strip $(QUAY_USER)),)
	@echo "Error: QUAY_USER is not set"
	@echo ""
	@echo "Usage: QUAY_USER=myuser make image-dev"
	@exit 1
endif

# Usage: QUAY_USER=myuser make image-dev
# Dev image configuration - set QUAY_USER to push to personal registry
DEV_TAG ?= dev-$(GIT_SHA)
DEV_BASE_IMAGE ?= registry.access.redhat.com/ubi9/ubi-minimal:latest

.PHONY: image-dev
image-dev: IMG_TAG = $(DEV_TAG)
image-dev: BASE_IMAGE = $(DEV_BASE_IMAGE)
image-dev: check-quay-user image-build-push ## Build and push dev image to dev Quay registry (requires QUAY_USER)

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@$(KUSTOMIZE)  build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests ## Uninstall operator CRDs, preserving registration records. Call with ignore-not-found=true to ignore missing resources.
	@$(KUSTOMIZE) build config/uninstall | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: build-deployer ## Deploy controller to the K8s cluster specified in ~/.kube/config.
ifeq ($(GATEWAY_PREREQUISITES),true)
	@test "$(words $(KUBECTL))" = 1 || { echo 'For gateway bootstrap, set KUBECTL to an executable and select the target via KUBECONFIG.' >&2; exit 1; }
	@set -eu; rendered=$$(mktemp); trap 'rm -f "$$rendered"' EXIT; \
		$(KUBECTL) config view --minify --flatten --raw | \
			$(GO) run $(GOFLAGS) ./cmd/gateway-prerequisites --operator-manifest=dist/install.yaml > "$$rendered"; \
		$(KUBECTL) apply -f "$$rendered"
else
	@$(KUBECTL) apply -f dist/install.yaml
endif

.PHONY: gateway-prerequisites
gateway-prerequisites: ## Bootstrap shared gateway controllers without installing the HyperFleet operator.
	@test "$(words $(KUBECTL))" = 1 || { echo 'For gateway bootstrap, set KUBECTL to an executable and select the target via KUBECONFIG.' >&2; exit 1; }
	@$(KUBECTL) config view --minify --flatten --raw | $(GO) run $(GOFLAGS) ./cmd/gateway-prerequisites

.PHONY: undeploy
undeploy: ## Undeploy controller, preserving the registration CRD and records. Call with ignore-not-found=true to ignore missing resources.
	@$(KUSTOMIZE) build config/undeploy | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -


##@ Bundles/Catalog


# Non-olm installs
# Generates dist/install.yaml
# Install resources:  kubectl apply -f dist/install.yaml
# Uninstall resources: make undeploy (preserves the registration CRD and records)
# Override images via env vars:
#   make build-deployer RELATED_IMAGE_HYPERFLEET_OPERATOR=<op-img> RELATED_IMAGE_HYPERFLEET_API=<api-img> RELATED_IMAGE_HYPERFLEET_SENTINEL=<sentinel-img>

# Kustomize directory rendered by build-deployer, chosen by BROKER_TYPE.
ifeq ($(BROKER_TYPE),rabbitmq)
DEPLOYER_KUSTOMIZE_DIR := config/default
else ifeq ($(BROKER_TYPE),googlepubsub)
DEPLOYER_KUSTOMIZE_DIR := config/overlays/googlepubsub
endif

.PHONY: build-deployer
build-deployer: manifests generate ## Generate a consolidated YAML with CRDs and deployment (BROKER_TYPE=rabbitmq|googlepubsub).
ifndef DEPLOYER_KUSTOMIZE_DIR
	$(error BROKER_TYPE must be rabbitmq or googlepubsub, got '$(BROKER_TYPE)')
endif
ifeq ($(BROKER_TYPE),googlepubsub)
ifeq ($(strip $(BROKER_GOOGLEPUBSUB_PROJECT_ID)),)
	$(error BROKER_GOOGLEPUBSUB_PROJECT_ID must be set when BROKER_TYPE=googlepubsub)
endif
endif
	@mkdir -p dist
ifeq ($(BROKER_TYPE),googlepubsub)
	@[[ "$$BROKER_GOOGLEPUBSUB_PROJECT_ID" =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$$ ]] || { \
		echo "Error: BROKER_GOOGLEPUBSUB_PROJECT_ID '$$BROKER_GOOGLEPUBSUB_PROJECT_ID' is not a valid GCP project ID:" \
			"6-30 lowercase letters, digits, or hyphens; must start with a letter and end with a letter or digit"; \
		exit 1; \
	}
endif
	@$(KUSTOMIZE) build $(DEPLOYER_KUSTOMIZE_DIR) | envsubst > dist/install.yaml


# For now `stable` channel is the default and only channel
# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
CHANNELS ?= stable
BUNDLE_CHANNELS := --channels=$(CHANNELS)

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
DEFAULT_CHANNEL ?= stable
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)


# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Defines the base of the registry we use for `make bundle-build catalog-build catalog-push bundle-push`
# Defaults to quay.io/openshift-hyperfleet/hyperfleet-operator
# For dev: If QUAY_REPO is set quay.io/<QUAY_REPO>/hyperfleet-operator
REG_REPO_BASE ?= $(IMG_REGISTRY)/$(IMG_NAME)

# Image tag for the bundle
BUNDLE_IMG ?= $(REG_REPO_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(REG_REPO_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Substitutes RELATED_IMAGE_* env vars into patch-images.yaml via envsubst,
# then builds the bundle image. This mirrors the Konflux pipeline bundle build.
# To override the operator, API and Sentinel images:
#   make bundle-build RELATED_IMAGE_HYPERFLEET_OPERATOR=<image> RELATED_IMAGE_HYPERFLEET_API=<image> RELATED_IMAGE_HYPERFLEET_SENTINEL=<image>
KUSTOMIZE_VARIANT ?= config/manifests/dev
# For dev builds - unset validation of related images
VALIDATE_RELATED_IMAGES ?= false
.PHONY: bundle-build
bundle-build: check-container-tool ## Builds the bundle and bundle image.
	cat config/manifests/dev/patch-images.yaml | envsubst > config/manifests/dev/kustomization.yaml
	$(CONTAINER_TOOL) build -f bundle.Dockerfile \
		--platform $(PLATFORM) \
		--build-arg BUNDLE_VERSION=$(VERSION) \
		--build-arg CHANNELS=$(CHANNELS) \
		--build-arg DEFAULT_CHANNEL=$(DEFAULT_CHANNEL) \
		--build-arg KUSTOMIZE_VARIANT=$(KUSTOMIZE_VARIANT) \
		--build-arg VALIDATE_RELATED_IMAGES=$(VALIDATE_RELATED_IMAGES) \
		--build-arg APP_VERSION=$(APP_VERSION) \
		-t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: check-container-tool ## Push bundle image to registry
	@echo "Pushing image $(BUNDLE_IMG)..."
	$(CONTAINER_TOOL) push $(BUNDLE_IMG)
	@echo "Image pushed: $(BUNDLE_IMG)"

# Konflux renders the same template in the run-opm-command pipeline task.
# Locally the olm.bundle image is swapped for BUNDLE_IMG, the template itself is left untouched.
CATALOG_TEMPLATE ?= catalog/konflux-template.yaml
CATALOG_RENDERED ?= catalog/hyperfleet-operator/catalog.yaml
.PHONY: catalog-render
# BUNDLE_IMG reaches the recipe through the environment, never as shell or sed syntax
catalog-render: export CATALOG_BUNDLE_IMG = $(BUNDLE_IMG)
catalog-render: opm ## Render the catalog from CATALOG_TEMPLATE using BUNDLE_IMG as the bundle image
	@[[ "$$CATALOG_BUNDLE_IMG" =~ ^[A-Za-z0-9][A-Za-z0-9._/:@-]*$$ ]] || \
		{ echo "Error: BUNDLE_IMG is not a valid image reference: $$CATALOG_BUNDLE_IMG"; exit 1; }
	@mkdir -p _output $(dir $(CATALOG_RENDERED))
	sed "s|image: .*|image: $$CATALOG_BUNDLE_IMG|" $(CATALOG_TEMPLATE) > _output/catalog-template.yaml
	$(OPM) alpha render-template basic --migrate-level=bundle-object-to-csv-metadata \
		-o yaml _output/catalog-template.yaml > $(CATALOG_RENDERED)
	@echo "Rendered $(CATALOG_RENDERED) with bundle image: $$CATALOG_BUNDLE_IMG"

.PHONY: catalog-build
catalog-build: check-container-tool catalog-render ## Render the catalog and build the catalog image
	$(CONTAINER_TOOL) build \
		-f catalog.Dockerfile \
		--platform $(PLATFORM) \
		--build-arg APP_VERSION="$(APP_VERSION)" \
		-t $(CATALOG_IMG) .

.PHONY: catalog-push
catalog-push: check-container-tool ## Push catalog image to registry
	@echo "Pushing image $(CATALOG_IMG)..."
	$(CONTAINER_TOOL) push $(CATALOG_IMG)
	@echo "Image pushed: $(CATALOG_IMG)"

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOOS) && ARCH=$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif


.PHONY: opm
OPM = $(LOCALBIN)/opm
OPM_VERSION ?= v1.55.0
OPM_PLATFORM = $(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOOS)-$(shell GOTOOLCHAIN="$(GOTOOLCHAIN)" $(GO) env GOARCH)
# sha256 of the $(OPM_VERSION) release binaries, from the release's checksums.txt
OPM_SHA256_linux-amd64 := eed05ce8d6c21bb4acf4683f270ea7fd69ecf492cb58459c5689575c80800921
OPM_SHA256_linux-arm64 := 4048b965d25a96bdaca5c2ca4e45418ba286391f960708e774760c7abfa509ad
OPM_SHA256_darwin-amd64 := 69d13eab1faf88031ce3cdcc91aa0a430e1e15f3f96294660a0e29cba17751eb
OPM_SHA256_darwin-arm64 := 7b8f4e904888f4551289793d0a5c43dfb37985ee1ad6d1b6db2d1859e60d3f37
OPM_SHA256 = $(OPM_SHA256_$(OPM_PLATFORM))
opm: ## Download opm locally if necessary, verified against a pinned checksum.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	if [ -z "$(OPM_SHA256)" ]; then echo "Error: no pinned opm checksum for $(OPM_PLATFORM)"; exit 1; fi ;\
	mkdir -p $(dir $(OPM)) ;\
	curl -fsSLo $(OPM).download https://github.com/operator-framework/operator-registry/releases/download/$(OPM_VERSION)/$(OPM_PLATFORM)-opm ;\
	if command -v sha256sum >/dev/null 2>&1; then SHA256="sha256sum"; else SHA256="shasum -a 256"; fi ;\
	echo "$(OPM_SHA256)  $(OPM).download" | $$SHA256 -c - || { rm -f $(OPM).download; echo "Error: opm checksum mismatch"; exit 1; } ;\
	mv $(OPM).download $(OPM) ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif
