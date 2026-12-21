# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# devzero.io/zxporter-bundle:$VERSION and devzero.io/zxporter-catalog:$VERSION.
IMAGE_TAG_BASE ?= devzero.io/zxporter

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.39.1
# Image URLs to use all building/pushing image targets
IMG ?= ttl.sh/zxporter:latest
# Testserver image URL
TESTSERVER_IMG ?= ttl.sh/zxporter-testserver:latest
# Stress test image URL
STRESS_IMG ?= ttl.sh/zxporter-stress:latest
# DAKR URL to use for deployment
DAKR_URL ?= https://dakr.devzero.io
# TARGET_NAMESPACES for limiting collection to specific namespaces (comma-separated)
TARGET_NAMESPACES ?= 
# COLLECTION_FILE is used to control the collectionpolicies.
COLLECTION_FILE ?= env_configmap.yaml
# ENV_CONFIGMAP_FILE is used to control the zxporter-manager deployment.
ENV_CONFIGMAP_FILE ?= config/manager/env_configmap.yaml
# CLUSTER_TOKEN: optional token to embed in the generated dist/install.yaml.
# When empty, the Secret keeps the '{{ .cluster_token }}' placeholder (for curl installer templating).
CLUSTER_TOKEN ?=

# Monitoring resources
DEVZERO_MONITORING_NAMESPACE ?= devzero-system

# DIST_INSTALL_BUNDLE is the final complete manifest
DIST_DIR ?= dist
DIST_INSTALL_BUNDLE ?= $(DIST_DIR)/install.yaml
DIST_INSTALL_GCP_BUNDLE ?= $(DIST_DIR)/install-gcp.yaml
DIST_BACKEND_INSTALL_BUNDLE ?= $(DIST_DIR)/backend-install.yaml
DIST_BACKEND_INSTALL_GCP_BUNDLE ?= $(DIST_DIR)/backend-install-gcp.yaml
DIST_INSTALLER_UPDATER_BUNDLE ?= $(DIST_DIR)/installer_updater.yaml
DIST_INSTALLER_UPDATER_GCP_BUNDLE ?= $(DIST_DIR)/installer_updater-gcp.yaml
DIST_ZXPORTER_BUNDLE ?= $(DIST_DIR)/zxporter.yaml
# -lowpriv variants: nodemon rendered with runtimeMetrics.enabled=false, i.e. no
# hostPID / root / SYS_PTRACE. Mirrors the -gcp provider-suffix convention above.
DIST_INSTALL_LOWPRIV_BUNDLE ?= $(DIST_DIR)/install-lowpriv.yaml
DIST_INSTALL_GCP_LOWPRIV_BUNDLE ?= $(DIST_DIR)/install-gcp-lowpriv.yaml
DIST_BACKEND_INSTALL_LOWPRIV_BUNDLE ?= $(DIST_DIR)/backend-install-lowpriv.yaml
DIST_BACKEND_INSTALL_GCP_LOWPRIV_BUNDLE ?= $(DIST_DIR)/backend-install-gcp-lowpriv.yaml
DIST_INSTALLER_UPDATER_LOWPRIV_BUNDLE ?= $(DIST_DIR)/installer_updater-lowpriv.yaml
DIST_INSTALLER_UPDATER_GCP_LOWPRIV_BUNDLE ?= $(DIST_DIR)/installer_updater-gcp-lowpriv.yaml

# final-installer's dakr-sync destination filenames (see DAKR_DIR below). Parameterized
# so build-installer's second (lowpriv) final-installer invocation can override them to
# the -lowpriv names instead of clobbering the privileged sync from the first invocation.
DAKR_INSTALL_DEST ?= install.yaml
DAKR_INSTALL_GCP_DEST ?= install-gcp.yaml
DAKR_UPDATER_DEST ?= installer_updater.yaml
DAKR_UPDATER_GCP_DEST ?= installer_updater-gcp.yaml

# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION = 1.31.0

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

.PHONY: all
all: build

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
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."
	go generate ./...

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-collectors
test-collectors:
	go test ./internal/collector/... -v

# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
.PHONY: test-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-e2e:
	go test ./test/e2e/ -v -ginkgo.v

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

GITVERSION ?= $(shell git describe --tags 2>/dev/null || echo "v0.0.0-$(shell git rev-parse --short HEAD)")

ifeq ($(shell echo $(GITVERSION) | grep -E "^v[0-9]+\.[0-9]+\.[0-9]+"),)
  MAJOR := 0
  MINOR := 0
  PATCH := 1
else
  MAJOR := $(shell echo $(GITVERSION) | sed -E 's/^v([0-9]+)\..*/\1/')
  MINOR := $(shell echo $(GITVERSION) | sed -E 's/^v[0-9]+\.([0-9]+)\..*/\1/')
  PATCH := $(shell echo $(GITVERSION) | sed -E 's/^v[0-9]+\.[0-9]+\.(.*)/\1/')
endif

GITVERSION ?= $(shell git describe --tags 2>/dev/null || echo "v0.0.0-$(shell git rev-parse --short HEAD)")
COMMIT_HASH ?= $(shell git rev-parse --short HEAD 2>/dev/null)
GIT_TREE_STATE ?= $(if $(shell git status --porcelain),dirty,clean)
BUILD_DATE ?= $(shell date -u +'%Y-%m-%dT%H:%M:%SZ')

# The image version interface (KUB-151 S7) is VERSION / COMMIT / BUILD_DATE.
# VERSION is not the bundle VERSION above, so it gets its own name here.
IMAGE_VERSION := v$(MAJOR).$(MINOR).$(PATCH)
# Shared by every image target, so local manager, netmon and nodemon builds
# all stamp the checkout's version, commit and tree state.
IMAGE_VERSION_ARGS := --build-arg VERSION=$(IMAGE_VERSION) \
	--build-arg COMMIT=$(COMMIT_HASH) \
	--build-arg BUILD_DATE=$(BUILD_DATE) \
	--build-arg GIT_TREE_STATE=$(GIT_TREE_STATE)

# -X only sets package-level string variables: the lowercase vars in
# internal/version (Go reports its own version via runtime.Version()).
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.major=$(MAJOR)
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.minor=$(MINOR)
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.patch=$(PATCH)
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.gitCommit=$(COMMIT_HASH)
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.gitTreeState=$(GIT_TREE_STATE)
LDFLAGS += -X github.com/devzero-inc/zxporter/internal/version.buildDate=$(BUILD_DATE)

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -ldflags "$(LDFLAGS)" -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: helm ## Build docker image with the manager.
	@echo "[INFO] version $(IMAGE_VERSION), commit $(COMMIT_HASH), tree $(GIT_TREE_STATE)"
	$(CONTAINER_TOOL) build --load \
			$(IMAGE_VERSION_ARGS) \
			-t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: testserver-docker-build
testserver-docker-build: ## Build docker image for the testserver.
	$(CONTAINER_TOOL) build -t ${TESTSERVER_IMG} -f Dockerfile.testserver .

.PHONY: testserver-docker-push
testserver-docker-push: ## Push docker image for the testserver.
	$(CONTAINER_TOOL) push ${TESTSERVER_IMG}

.PHONY: stress-docker-build
stress-docker-build: ## Build docker image for the stress test.
	$(CONTAINER_TOOL) build -t ${STRESS_IMG} -f Dockerfile.stress .

.PHONY: stress-docker-push
stress-docker-push: ## Push docker image for the stress test.
	$(CONTAINER_TOOL) push ${STRESS_IMG}

# zxporter-netmon images
IMG_NETMON ?= ttl.sh/zxporter-netmon:latest

.PHONY: docker-build-netmon
docker-build-netmon: ## Build docker image for zxporter-netmon
	$(CONTAINER_TOOL) buildx build $(IMAGE_VERSION_ARGS) $(BUILD_ARGS) -t ${IMG_NETMON} -f Dockerfile.netmon .

.PHONY: docker-push-netmon
docker-push-netmon: ## Push docker image for zxporter-netmon
	$(CONTAINER_TOOL) push ${IMG_NETMON}

# zxporter-nodemon images
IMG_NODEMON ?= ttl.sh/zxporter-nodemon:latest

.PHONY: docker-build-nodemon
docker-build-nodemon: ## Build docker image for zxporter-nodemon
	$(CONTAINER_TOOL) buildx build $(IMAGE_VERSION_ARGS) $(BUILD_ARGS) -t ${IMG_NODEMON} -f Dockerfile.nodemon .

.PHONY: docker-push-nodemon
docker-push-nodemon: ## Push docker image for zxporter-nodemon
	$(CONTAINER_TOOL) push ${IMG_NODEMON}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# The Dockerfile's builder already runs on $$BUILDPLATFORM and cross-compiles,
	# so it is built as is (no Dockerfile.cross rewrite).
	- $(CONTAINER_TOOL) buildx create --name zxporter-builder
	$(CONTAINER_TOOL) buildx use zxporter-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(IMAGE_VERSION_ARGS) --tag ${IMG} -f Dockerfile .
	- $(CONTAINER_TOOL) buildx rm zxporter-builder

.PHONY: final-installer
# public.ecr.aws/devzeroinc only mirrors versioned release tags, never :latest.
# The customer-facing installers (install*.yaml / installer_updater*.yaml,
# see sync-zxporter-metadata in the root Justfile) are always version-pinned
# and correctly point at public ECR. These backend-install* bundles are the
# only place that legitimately tracks :latest -- keep those two images on
# docker.io so they keep resolving; only the version-pinned paths need to
# move off Docker Hub to avoid its anonymous-pull rate limit.
final-installer:
	@cp $(DIST_INSTALL_BUNDLE) $(DIST_BACKEND_INSTALL_BUNDLE)
	@$(YQ) -i '(select(.kind == "ConfigMap" and .metadata.name == "devzero-zxporter-env-config") | .data.DAKR_URL) = "{{ .api_url }}/dakr"' $(DIST_BACKEND_INSTALL_BUNDLE)
	@$(YQ) -i '(select(.kind == "Deployment") | .spec.template.spec.containers[]? | select(.image == "ttl.sh/zxporter:latest")).image = "docker.io/devzeroinc/zxporter:latest"' $(DIST_BACKEND_INSTALL_BUNDLE)
# nodemon's DaemonSet image must also come off the ephemeral ttl.sh registry and
# point at the permanent production registry, consistent with the manager image above.
	@$(YQ) -i '(select(.kind == "DaemonSet") | .spec.template.spec.containers[]? | select(.image == "ttl.sh/zxporter-nodemon:latest")).image = "docker.io/devzeroinc/zxporter-nodemon:latest"' $(DIST_BACKEND_INSTALL_BUNDLE)
	@$(YQ) -i '(select(.kind == "Secret" and .metadata.name == "devzero-zxporter-token") | .stringData.CLUSTER_TOKEN) = "{{ .cluster_token }}"' $(DIST_BACKEND_INSTALL_BUNDLE)
	@$(MAKE) installer-without-configmap
	@echo "[INFO] Templating namespace in backend-install.yaml for DAKR backend"
	@sed \
		-e 's|namespace: $(DEVZERO_MONITORING_NAMESPACE)|namespace: {{.zxporter_namespace}}|g' \
		-e 's|name: $(DEVZERO_MONITORING_NAMESPACE)|name: {{.zxporter_namespace}}|g' \
		$(DIST_BACKEND_INSTALL_BUNDLE) > $(DIST_BACKEND_INSTALL_BUNDLE).tmp && mv $(DIST_BACKEND_INSTALL_BUNDLE).tmp $(DIST_BACKEND_INSTALL_BUNDLE)
	@echo "[INFO] Building GCP backend installer"
	@cp $(DIST_INSTALL_GCP_BUNDLE) $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@$(YQ) -i '(select(.kind == "ConfigMap" and .metadata.name == "devzero-zxporter-env-config") | .data.DAKR_URL) = "{{ .api_url }}/dakr"' $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@$(YQ) -i '(select(.kind == "Deployment") | .spec.template.spec.containers[]? | select(.image == "ttl.sh/zxporter:latest")).image = "docker.io/devzeroinc/zxporter:latest"' $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@$(YQ) -i '(select(.kind == "DaemonSet") | .spec.template.spec.containers[]? | select(.image == "ttl.sh/zxporter-nodemon:latest")).image = "docker.io/devzeroinc/zxporter-nodemon:latest"' $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@$(YQ) -i '(select(.kind == "Secret" and .metadata.name == "devzero-zxporter-token") | .stringData.CLUSTER_TOKEN) = "{{ .cluster_token }}"' $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@$(MAKE) installer-without-configmap DIST_BACKEND_INSTALL_BUNDLE=$(DIST_BACKEND_INSTALL_GCP_BUNDLE) DIST_INSTALLER_UPDATER_BUNDLE=$(DIST_INSTALLER_UPDATER_GCP_BUNDLE)
	@echo "[INFO] Templating namespace in backend-install-gcp.yaml for DAKR backend"
	@sed \
		-e 's|namespace: $(DEVZERO_MONITORING_NAMESPACE)|namespace: {{.zxporter_namespace}}|g' \
		-e 's|name: $(DEVZERO_MONITORING_NAMESPACE)|name: {{.zxporter_namespace}}|g' \
		$(DIST_BACKEND_INSTALL_GCP_BUNDLE) > $(DIST_BACKEND_INSTALL_GCP_BUNDLE).tmp && mv $(DIST_BACKEND_INSTALL_GCP_BUNDLE).tmp $(DIST_BACKEND_INSTALL_GCP_BUNDLE)
	@if [ -d "$(DAKR_DIR)/services/dakr_installers" ]; then \
		cp $(DIST_BACKEND_INSTALL_BUNDLE) $(DAKR_DIR)/services/dakr_installers/$(DAKR_INSTALL_DEST); \
		cp $(DIST_BACKEND_INSTALL_GCP_BUNDLE) $(DAKR_DIR)/services/dakr_installers/$(DAKR_INSTALL_GCP_DEST); \
		cp $(DIST_INSTALLER_UPDATER_BUNDLE) $(DAKR_DIR)/services/dakr_installers/$(DAKR_UPDATER_DEST); \
		cp $(DIST_INSTALLER_UPDATER_GCP_BUNDLE) $(DAKR_DIR)/services/dakr_installers/$(DAKR_UPDATER_GCP_DEST); \
		echo "[INFO] Synced installer files to $(DAKR_DIR)/services/dakr_installers/"; \
	fi

.PHONY: installer-without-configmap
installer-without-configmap:
	@cp $(DIST_BACKEND_INSTALL_BUNDLE) $(DIST_INSTALLER_UPDATER_BUNDLE)
	@$(YQ) -i 'select((.kind != "ConfigMap" or .metadata.name != "devzero-zxporter-env-config") and (.kind != "Secret" or .metadata.name != "devzero-zxporter-token"))' $(DIST_INSTALLER_UPDATER_BUNDLE)
	@sed \
		-e "s|^  name: $(DEVZERO_MONITORING_NAMESPACE)$$|  name: '{{.zxporter_namespace}}'|g" \
		-e "s|^    app.kubernetes.io/name: $(DEVZERO_MONITORING_NAMESPACE)$$|    app.kubernetes.io/name: '{{.zxporter_namespace}}'|g" \
		-e "s|^  namespace: $(DEVZERO_MONITORING_NAMESPACE)$$|  namespace: '{{.zxporter_namespace}}'|g" \
		-e "s|^    namespace: $(DEVZERO_MONITORING_NAMESPACE)$$|    namespace: '{{.zxporter_namespace}}'|g" \
		$(DIST_INSTALLER_UPDATER_BUNDLE) > $(DIST_INSTALLER_UPDATER_BUNDLE).tmp && mv $(DIST_INSTALLER_UPDATER_BUNDLE).tmp $(DIST_INSTALLER_UPDATER_BUNDLE)

.PHONY: build-installer
build-installer: manifests generate kustomize yq helm helm-deps ## Generate a consolidated YAML with deployment.
	@mkdir -p $(DIST_DIR)

	@echo "[INFO] Generating installer bundle..."
	@echo "# ZXPorter installer bundle" > $(DIST_INSTALL_BUNDLE)

	@echo "[INFO] Adding namespace to the main installer"
	@echo "apiVersion: v1" >> $(DIST_INSTALL_BUNDLE)
	@echo "kind: Namespace" >> $(DIST_INSTALL_BUNDLE)
	@echo "metadata:" >> $(DIST_INSTALL_BUNDLE)
	@echo "  labels:" >> $(DIST_INSTALL_BUNDLE)
	@echo "    control-plane: controller-manager" >> $(DIST_INSTALL_BUNDLE)
	@echo "    app.kubernetes.io/name: $(DEVZERO_MONITORING_NAMESPACE)" >> $(DIST_INSTALL_BUNDLE)
	@echo "  name: $(DEVZERO_MONITORING_NAMESPACE)" >> $(DIST_INSTALL_BUNDLE)

	@echo "---" >> $(DIST_INSTALL_BUNDLE)

	@echo "[INFO] Append zxporter-manager to the installer bundle"
	@cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}

	@echo "[INFO] Replacing env variables in configmap"
	@$(YQ) e '.data.DAKR_URL = "$(DAKR_URL)"' -i $(ENV_CONFIGMAP_FILE)
	@$(YQ) e '.data.TARGET_NAMESPACES = "$(TARGET_NAMESPACES)"' -i $(ENV_CONFIGMAP_FILE)

	@$(KUSTOMIZE) build config/default > $(DIST_ZXPORTER_BUNDLE)
	@echo "[INFO] Patching cluster token into generated bundle"
# Only substitute when CLUSTER_TOKEN is set; an empty value must KEEP the
# '{{ .cluster_token }}' placeholder so the curl installer can template it.
# Do not remove this guard -- see #372; its loss in #376 produced CLUSTER_TOKEN: "".
	@if [ -n "$(CLUSTER_TOKEN)" ]; then \
		sed "s|CLUSTER_TOKEN: '{{ .cluster_token }}'|CLUSTER_TOKEN: \"$(CLUSTER_TOKEN)\"|g" $(DIST_ZXPORTER_BUNDLE) > $(DIST_ZXPORTER_BUNDLE).tmp && mv $(DIST_ZXPORTER_BUNDLE).tmp $(DIST_ZXPORTER_BUNDLE); \
	fi
	@cat $(DIST_ZXPORTER_BUNDLE) >> $(DIST_INSTALL_BUNDLE)
	@# Save the base bundle (namespace + controller) before appending nodemon — used
	@# as the starting point for both the default and GCP installer variants, and
	@# the low-privilege (runtimeMetrics.enabled=false) variants of each.
	@cp $(DIST_INSTALL_BUNDLE) $(DIST_INSTALL_GCP_BUNDLE)
	@cp $(DIST_INSTALL_BUNDLE) $(DIST_INSTALL_LOWPRIV_BUNDLE)
	@cp $(DIST_INSTALL_BUNDLE) $(DIST_INSTALL_GCP_LOWPRIV_BUNDLE)

	@echo "[INFO] Generate and append default nodemon DaemonSets (provider=other)"
	@$(HELM) template zxporter-nodemon ./helm-chart/zxporter-nodemon \
		--kube-version $(HELM_KUBE_VERSION) \
		--namespace $(DEVZERO_MONITORING_NAMESPACE) \
		--set global.k8sProvider=other \
		--set global.gpuRuntime.mode=auto \
		--set global.gpuRuntime.runtimeClassName=nvidia \
		--set priorityClass.create=false \
		--set image.repository=$(word 1,$(subst :, ,$(IMG_NODEMON))) \
		--set image.tag=$(word 2,$(subst :, ,$(IMG_NODEMON))) \
		> $(DIST_DIR)/nodemon.yaml
	@cat $(DIST_DIR)/nodemon.yaml >> $(DIST_INSTALL_BUNDLE)

	@echo "[INFO] Generate and append GCP nodemon DaemonSets (provider=gcp)"
	@$(HELM) template zxporter-nodemon ./helm-chart/zxporter-nodemon \
		--kube-version $(HELM_KUBE_VERSION) \
		--namespace $(DEVZERO_MONITORING_NAMESPACE) \
		--set global.k8sProvider=gcp \
		--set global.gpuRuntime.mode=auto \
		--set global.gpuRuntime.runtimeClassName=nvidia \
		--set priorityClass.create=false \
		--set image.repository=$(word 1,$(subst :, ,$(IMG_NODEMON))) \
		--set image.tag=$(word 2,$(subst :, ,$(IMG_NODEMON))) \
		> $(DIST_DIR)/nodemon-gcp.yaml
	@cat $(DIST_DIR)/nodemon-gcp.yaml >> $(DIST_INSTALL_GCP_BUNDLE)

	@echo "[INFO] Generate and append low-privilege default nodemon DaemonSets (provider=other, runtimeMetrics.enabled=false)"
	@$(HELM) template zxporter-nodemon ./helm-chart/zxporter-nodemon \
		--kube-version $(HELM_KUBE_VERSION) \
		--namespace $(DEVZERO_MONITORING_NAMESPACE) \
		--set global.k8sProvider=other \
		--set global.gpuRuntime.mode=auto \
		--set global.gpuRuntime.runtimeClassName=nvidia \
		--set priorityClass.create=false \
		--set runtimeMetrics.enabled=false \
		--set image.repository=$(word 1,$(subst :, ,$(IMG_NODEMON))) \
		--set image.tag=$(word 2,$(subst :, ,$(IMG_NODEMON))) \
		> $(DIST_DIR)/nodemon-lowpriv.yaml
	@cat $(DIST_DIR)/nodemon-lowpriv.yaml >> $(DIST_INSTALL_LOWPRIV_BUNDLE)

	@echo "[INFO] Generate and append low-privilege GCP nodemon DaemonSets (provider=gcp, runtimeMetrics.enabled=false)"
	@$(HELM) template zxporter-nodemon ./helm-chart/zxporter-nodemon \
		--kube-version $(HELM_KUBE_VERSION) \
		--namespace $(DEVZERO_MONITORING_NAMESPACE) \
		--set global.k8sProvider=gcp \
		--set global.gpuRuntime.mode=auto \
		--set global.gpuRuntime.runtimeClassName=nvidia \
		--set priorityClass.create=false \
		--set runtimeMetrics.enabled=false \
		--set image.repository=$(word 1,$(subst :, ,$(IMG_NODEMON))) \
		--set image.tag=$(word 2,$(subst :, ,$(IMG_NODEMON))) \
		> $(DIST_DIR)/nodemon-gcp-lowpriv.yaml
	@cat $(DIST_DIR)/nodemon-gcp-lowpriv.yaml >> $(DIST_INSTALL_GCP_LOWPRIV_BUNDLE)

	@echo "[INFO] Building backend installer"
	@$(MAKE) final-installer

	@echo "[INFO] Building low-privilege backend installer (runtime metrics disabled)"
	@$(MAKE) final-installer \
		DIST_INSTALL_BUNDLE=$(DIST_INSTALL_LOWPRIV_BUNDLE) \
		DIST_INSTALL_GCP_BUNDLE=$(DIST_INSTALL_GCP_LOWPRIV_BUNDLE) \
		DIST_BACKEND_INSTALL_BUNDLE=$(DIST_BACKEND_INSTALL_LOWPRIV_BUNDLE) \
		DIST_BACKEND_INSTALL_GCP_BUNDLE=$(DIST_BACKEND_INSTALL_GCP_LOWPRIV_BUNDLE) \
		DIST_INSTALLER_UPDATER_BUNDLE=$(DIST_INSTALLER_UPDATER_LOWPRIV_BUNDLE) \
		DIST_INSTALLER_UPDATER_GCP_BUNDLE=$(DIST_INSTALLER_UPDATER_GCP_LOWPRIV_BUNDLE) \
		DAKR_INSTALL_DEST=install-lowpriv.yaml \
		DAKR_INSTALL_GCP_DEST=install-gcp-lowpriv.yaml \
		DAKR_UPDATER_DEST=installer_updater-lowpriv.yaml \
		DAKR_UPDATER_GCP_DEST=installer_updater-gcp-lowpriv.yaml

.PHONY: build-env-configmap
build-env-configmap: DIST_INSTALL_BUNDLE=$(DIST_DIR)/env_configmap.yaml
build-env-configmap: yq
build-env-configmap:
	echo "" > $(DIST_INSTALL_BUNDLE)
	# Copy and patch environment config
	sed "s|\$$(DAKR_URL)|$(DAKR_URL)|g" $(ENV_CONFIGMAP_FILE) > temp.yaml && mv temp.yaml $(ENV_CONFIGMAP_FILE)
	sed "s|\$$(TARGET_NAMESPACES)|$(TARGET_NAMESPACES)|g" $(ENV_CONFIGMAP_FILE) > temp.yaml && mv temp.yaml $(ENV_CONFIGMAP_FILE)
	$(KUSTOMIZE) build config/default | \
	yq eval 'select(.kind == "ConfigMap" and .metadata.name == "devzero-zxporter-env-config")' - >> $(DIST_INSTALL_BUNDLE)

.PHONY: build-chart
build-chart: build-installer ## Generate a consolidated helm chart from the installer manifest.
	@echo "[INFO] Generating helm chart from the installer bundle"
	@cat $(DIST_INSTALL_BUNDLE) | helmify chart
	@echo "[INFO] Helm chart generated in the 'chart' directory"

##@ Helm Chart

HELM_CHART_DIR := helm-chart/zxporter
HELM_CHART_PACKAGE_DIR := helm-chart/packages

# Every chart vendors devzero-common (and zxporter vendors zxporter-nodemon) into
# its gitignored charts/ directory, and helm refuses to render a chart whose
# dependencies are missing. nodemon builds first so the copy zxporter packages
# carries its own devzero-common.
.PHONY: helm-deps
helm-deps: helm ## Vendor each chart's dependencies into its charts/ directory
	@for chart in zxporter-nodemon zxporter-netmon zxporter; do \
		$(HELM) dependency build helm-chart/$$chart > /dev/null || exit 1; \
	done

.PHONY: helm-chart-build
helm-chart-build: helm helm-deps ## Build and package the Helm chart
	@echo "[INFO] Building Helm chart..."
	@mkdir -p $(HELM_CHART_PACKAGE_DIR)
	
	# Update chart version and appVersion
	@$(YQ) eval '.version = "$(VERSION)"' -i $(HELM_CHART_DIR)/Chart.yaml
	@$(YQ) eval '.appVersion = "$(VERSION)"' -i $(HELM_CHART_DIR)/Chart.yaml
	
	# Package the chart
	@$(HELM) package $(HELM_CHART_DIR) --destination $(HELM_CHART_PACKAGE_DIR)
	@echo "[INFO] Helm chart packaged successfully"

.PHONY: helm-chart-lint
helm-chart-lint: helm helm-deps ## Lint the Helm chart
	@echo "[INFO] Linting Helm chart..."
	@$(HELM) lint $(HELM_CHART_DIR)

.PHONY: helm-chart-template
helm-chart-template: helm helm-deps ## Generate Kubernetes manifests from the Helm chart
	@echo "[INFO] Generating manifests from Helm chart..."
	@$(HELM) template zxporter $(HELM_CHART_DIR) \
		--kube-version $(HELM_KUBE_VERSION) \
		--namespace devzero-system \
		--output-dir $(DIST_DIR)/helm-manifests

.PHONY: helm-chart-install
helm-chart-install: helm-chart-build ## Install the Helm chart locally for testing
	@echo "[INFO] Installing Helm chart locally..."
	@$(HELM) upgrade --install zxporter $(HELM_CHART_DIR) \
		--namespace devzero-system \
		--create-namespace \
		--wait

.PHONY: helm-chart-uninstall
helm-chart-uninstall: helm ## Uninstall the Helm chart
	@echo "[INFO] Uninstalling Helm chart..."
	@$(HELM) uninstall zxporter --namespace devzero-system || true

.PHONY: helm-chart-push
helm-chart-push: helm-chart-build ## Push Helm chart to OCI registry (requires HELM_REGISTRY)
ifndef HELM_REGISTRY
	@echo "[ERROR] HELM_REGISTRY is not set. Please set it to your OCI registry URL (e.g., oci://ghcr.io/myorg/helm-charts)"
	@exit 1
endif
	@echo "[INFO] Pushing Helm chart to $(HELM_REGISTRY)..."
	@$(HELM) push $(HELM_CHART_PACKAGE_DIR)/zxporter-$(VERSION).tgz $(HELM_REGISTRY)

.PHONY: helm-chart-clean
helm-chart-clean: ## Clean Helm chart build artifacts
	@echo "[INFO] Cleaning Helm chart artifacts..."
	@rm -rf $(HELM_CHART_PACKAGE_DIR)
	@rm -rf $(DIST_DIR)/helm-manifests

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: build-installer ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cat $(DIST_INSTALL_BUNDLE) | $(KUBECTL) apply -f -

.PHONY: deploy-lowpriv
deploy-lowpriv: build-installer ## Deploy controller with the low-privilege nodemon variant (no hostPID/root/SYS_PTRACE, no runtime metrics) to the K8s cluster specified in ~/.kube/config.
	cat $(DIST_INSTALL_LOWPRIV_BUNDLE) | $(KUBECTL) apply -f -

.PHONY: local-deploy
local-deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: deploy-env-configmap
deploy-env-configmap: DIST_INSTALL_BUNDLE=$(DIST_DIR)/env_configmap.yaml
deploy-env-configmap: build-env-configmap
	cat $(DIST_INSTALL_BUNDLE) | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	@echo "[BIN] Creating $(LOCALBIN) directory"
	@mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
HELM ?= $(LOCALBIN)/helm
# to download: https://github.com/mikefarah/yq?tab=readme-ov-file#install
YQ ?= $(LOCALBIN)/yq
# to download: `brew install arttor/tap/helmify`
HELMIFY ?= helmify

## Tool Versions
# Build helper tools with the toolchain this module targets, not whatever `go`
# the caller happens to resolve. golangci-lint refuses to start when the Go it
# was built with is older than the target module's go directive:
#
#   can't load config: the Go language version (go1.24) used to build
#   golangci-lint is lower than the targeted Go version (1.26.0)
#
# `go install pkg@version` builds in the tool's own module context, so it does
# not inherit this module's go directive — without the pin, the binary silently
# takes whatever toolchain the environment resolves and `make lint` breaks on
# some machines but not others. Derived from go.mod so a Go bump carries it.
GO_MOD_TOOLCHAIN ?= go$(shell awk '/^go [0-9]/{print $$2; exit}' go.mod)
KUSTOMIZE_VERSION ?= v5.4.3
CONTROLLER_TOOLS_VERSION ?= v0.16.5
# setup-envtest from the release branch of the controller-runtime in go.mod,
# the same derivation operators/tunr/Makefile uses, so the two operators no
# longer pin the tool separately (KUB-154). The tool only fetches the envtest
# assets; the Kubernetes version under test is ENVTEST_K8S_VERSION above.
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
GOLANGCI_LINT_VERSION ?= v1.62.2
HELM_VERSION ?= v3.14.2
# The Kubernetes version `helm template` renders for. The charts declare a
# kubeVersion floor, and helm otherwise checks it against the version it was
# built with (v1.29 for the helm above), which the floor refuses.
HELM_KUBE_VERSION ?= v1.31.0
YQ_VERSION ?= v4.40.5

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
# Recipe on the phony target, not on the bin/setup-envtest file: once that
# symlink exists a file target never reruns, so a controller-runtime bump would
# keep the old tool. go-install-tool skips the install when the versioned
# binary is already there and just repoints the symlink.
envtest: $(LOCALBIN) ## Download setup-envtest locally if necessary.
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: helm
helm: $(HELM) ## Download helm locally if necessary.
$(HELM): $(LOCALBIN)
	@if [ ! -f $(HELM) ]; then \
		OS=$$(go env GOOS) ;\
		ARCH=$$(go env GOARCH) ;\
		echo "[BIN] Downloading helm $(HELM_VERSION) $$VERSION for $$OS/$$ARCH..." ;\
		curl -sSLo helm.tar.gz https://get.helm.sh/helm-$(HELM_VERSION)-$$OS-$$ARCH.tar.gz ;\
		tar -zxvf helm.tar.gz -C $(LOCALBIN) --strip-components=1 $$OS-$$ARCH/helm ;\
		rm -f helm.tar.gz ;\
	fi

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package} (toolchain $(GO_MOD_TOOLCHAIN))" ;\
rm -f $(1) || true ;\
GOTOOLCHAIN=$(GO_MOD_TOOLCHAIN) GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

.PHONY: yq
yq: $(YQ) ## Download yq locally if necessary.
$(YQ): $(LOCALBIN)
	@if [ ! -f $(YQ) ]; then \
		OS=$(shell go env GOOS) ;\
		ARCH=$(shell go env GOARCH) ;\
		echo "[BIN]  Downloading yq $(YQ_VERSION) for $$OS/$$ARCH..." ;\
		curl -sSLo $(YQ) https://github.com/mikefarah/yq/releases/download/$(YQ_VERSION)/yq_$${OS}_$${ARCH} ;\
		chmod +x $(YQ) ;\
	fi

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	echo "[BIN] Downloading operator-sdk $(OPERATOR_SDK_VERSION) for $$OS/$$ARCH..." ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	$(OPERATOR_SDK) generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	sed "s|\$$(DAKR_URL)|$(DAKR_URL)|g" config/manager/env_configmap.yaml > temp.yaml && mv temp.yaml config/manager/env_configmap.yaml
	sed "s|\$$(TARGET_NAMESPACES)|$(TARGET_NAMESPACES)|g" config/manager/env_configmap.yaml > temp.yaml && mv temp.yaml config/manager/env_configmap.yaml
	$(KUSTOMIZE) build config/manifests | $(OPERATOR_SDK) generate bundle $(BUNDLE_GEN_FLAGS)
	$(OPERATOR_SDK) bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.23.0/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool docker --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)

# DAKR_DIR is where build-installer syncs the dakr installer bundles (see above).
DAKR_DIR ?= ../services/dakr

# gen/api/v1 holds two kinds of bindings:
#   - mpa.proto (MpaService, which tunr consumes) is zxporter's own. Its only
#     source is proto/api/v1/mpa.proto; `generate-mpa-proto` runs buf on it.
#   - Every other file is dakr's. dakr/proto is their source and dakr/gen holds
#     the bindings generated from it. zxporter keeps a copy of the ones it needs
#     because the public devzero-inc/zxporter mirror has no dakr tree to import.
#     The copy is byte-for-byte, except that the connect files import this
#     module's gen/api/v1 instead of dakr's. tools/zxporterprotocopy, in the
#     monorepo's root module, fails CI when the copy differs from dakr/gen.
#     DAKR_GEN_PROTOS is the manifest of copied protos; that test reads it.
# copy-dakr-gen only works inside the services monorepo.
DAKR_GEN_DIR ?= ../../dakr/gen/api/v1
DAKR_GEN_PROTOS := cluster common instance k8s metrics_collector operator operator_health

# BUF_VERSION and BUF_BINARY_NAME are to generate a Dakr protobuf/gRPC client.
# buf.yaml / buf.gen.yaml are v2 configs, which need buf >= 1.32; kept equal to
# dakr's pin (dakr/Justfile, dakr/Makefile).
BUF_VERSION := 1.56.0
BUF_MIN_VERSION := 1.32.0
BUF_BINARY_NAME := buf

# Install buf. An existing buf older than BUF_MIN_VERSION (e.g. the 1.31.0 this
# target used to pin) cannot read the v2 configs, so it is replaced; a newer one
# on PATH is left alone.
.PHONY: install-buf
install-buf: ## Install buf if missing or too old for the v2 configs
	@have="$$($(BUF_BINARY_NAME) --version 2>/dev/null)"; \
	if [ -z "$$have" ] || ! awk -v h="$$have" -v m="$(BUF_MIN_VERSION)" 'BEGIN { split(h, a, "."); split(m, b, "."); for (i = 1; i <= 3; i++) if (a[i] + 0 != b[i] + 0) exit !(a[i] + 0 > b[i] + 0); exit 0 }'; then \
		echo "Installing $(BUF_BINARY_NAME) $(BUF_VERSION) (found: $${have:-none})..."; \
		curl -sSL "https://github.com/bufbuild/buf/releases/download/v${BUF_VERSION}/${BUF_BINARY_NAME}-$(shell uname -s)-$(shell uname -m)" -o "/usr/local/bin/${BUF_BINARY_NAME}"; \
		chmod +x "/usr/local/bin/${BUF_BINARY_NAME}"; \
	else \
		echo "$(BUF_BINARY_NAME) $$have is already installed."; \
	fi

# BPF_CLANG is a clang with the BPF target: Homebrew's llvm on macOS (Apple's
# clang has no BPF backend), the distro clang on Linux.
BPF_CLANG ?= $(shell test -x /opt/homebrew/opt/llvm/bin/clang && echo /opt/homebrew/opt/llvm/bin/clang || echo clang)

.PHONY: generate-goheap-bpf
generate-goheap-bpf: ## Regenerate nodemon's Go heap BPF objects (internal/nodemon/goheap) from c/goheap.c
	cd internal/nodemon/goheap && go run github.com/cilium/ebpf/cmd/bpf2go -go-package goheap -no-strip -cc $(BPF_CLANG) \
		-target amd64,arm64 -type heap_stats goheap c/goheap.c

# GOHEAP_GO_TOOLCHAINS are the releases offsets.go's table is generated from:
# the first and last patch of every supported minor, so a layout change within
# a minor fails generation. Add the new minor's releases when Go ships one.
GOHEAP_GO_TOOLCHAINS ?= go1.21.0 go1.21.13 go1.22.0 go1.22.12 go1.23.0 go1.23.12 go1.24.0 go1.24.13 \
	go1.25.0 go1.25.14 go1.26.0 go1.26.12 go1.27.0 go1.27.5

.PHONY: generate-goheap-offsets
generate-goheap-offsets: ## Regenerate the Go heap probe's per-Go-minor struct offsets from DWARF (downloads toolchains)
	go run ./internal/nodemon/goheap/offsetsgen -o internal/nodemon/goheap/offsets_table.go $(GOHEAP_GO_TOOLCHAINS)

.PHONY: generate-proto
generate-proto: copy-dakr-gen generate-mpa-proto ## Refresh gen/api/v1: copy dakr's bindings, generate mpa.proto

.PHONY: generate-mpa-proto
generate-mpa-proto: install-buf ## Generate zxporter's own mpa.proto into gen/api/v1
	rm -f gen/api/v1/mpa.pb.go gen/api/v1/mpa_grpc.pb.go gen/api/v1/apiv1connect/mpa.connect.go
	buf generate --verbose --timeout=5m .

.PHONY: copy-dakr-gen
copy-dakr-gen: ## Copy dakr's generated bindings for the dakr protos zxporter speaks (monorepo only)
	@test -d "$(DAKR_GEN_DIR)" || { echo "$(DAKR_GEN_DIR) not found: dakr's bindings are copied from the services monorepo's dakr/gen (set DAKR_GEN_DIR)"; exit 1; }
	@set -e; for p in $(DAKR_GEN_PROTOS); do \
		rm -f "gen/api/v1/$$p.pb.go" "gen/api/v1/$${p}_grpc.pb.go" "gen/api/v1/apiv1connect/$$p.connect.go"; \
		cp "$(DAKR_GEN_DIR)/$$p.pb.go" gen/api/v1/; \
		if [ -f "$(DAKR_GEN_DIR)/$${p}_grpc.pb.go" ]; then cp "$(DAKR_GEN_DIR)/$${p}_grpc.pb.go" gen/api/v1/; fi; \
		if [ -f "$(DAKR_GEN_DIR)/apiv1connect/$$p.connect.go" ]; then \
			sed 's|github.com/devzero-inc/services/dakr/gen/api/v1"|github.com/devzero-inc/zxporter/gen/api/v1"|' \
				"$(DAKR_GEN_DIR)/apiv1connect/$$p.connect.go" > "gen/api/v1/apiv1connect/$$p.connect.go"; \
		fi; \
	done; \
	echo "Copied dakr's bindings for: $(DAKR_GEN_PROTOS)"

##@ Verification

# Lima Verification
LIMA_INSTANCE := zxporter-verify
LIMA_CONFIG := verification/lima.yaml

.PHONY: setup-lima
setup-lima:
	@echo "Checking for Lima..."
	@which limactl >/dev/null || (echo "Installing Lima..." && brew install lima)
	@echo "Checking if instance $(LIMA_INSTANCE) exists..."
	@limactl list | grep -q $(LIMA_INSTANCE) || (echo "Creating instance $(LIMA_INSTANCE)..." && limactl start --tty=false --name=$(LIMA_INSTANCE) $(LIMA_CONFIG))
	@echo "Lima instance $(LIMA_INSTANCE) is ready."

.PHONY: verify-local
verify-local: setup-lima
	@echo "Running local verification in Lima..."
	@chmod +x verification/verify_local.sh
	@./verification/verify_local.sh $(LIMA_INSTANCE)

# for local, this will be something like: 
#         make verify-e2e CLUSTER_CONTEXT=kind-zxporter-e2e NAMESPACE=devzero-system
.PHONY: verify-e2e
verify-e2e: ## Run E2E verification on a Kind or Cloud cluster
	@echo "Running E2E verification..."
	@chmod +x verification/verify_e2e.sh
	@./verification/verify_e2e.sh $(CLUSTER_CONTEXT) $(NAMESPACE)

KIND_CLUSTER_NAME := zxporter-e2e
.PHONY: create-kind
create-kind: ## Create Kind cluster
	@echo "Creating Kind cluster $(KIND_CLUSTER_NAME)..."
	@kind create cluster --name $(KIND_CLUSTER_NAME) --config verification/kind-config.yaml || echo "Cluster might already exist"

.PHONY: delete-kind
delete-kind: ## Delete Kind cluster
	@echo "Deleting Kind cluster $(KIND_CLUSTER_NAME)..."
	@kind delete cluster --name $(KIND_CLUSTER_NAME)

.PHONY: verify-e2e-kind-lifecycle
verify-e2e-kind-lifecycle: delete-kind create-kind ## Full Kind E2E (Delete -> Create -> Verify)
	$(MAKE) verify-e2e CLUSTER_CONTEXT=kind-$(KIND_CLUSTER_NAME) NAMESPACE=devzero-system

.PHONY: provision-eks
provision-eks: ## Create EKS cluster
	@echo "Creating EKS cluster..."
	@chmod +x verification/provision_eks.sh
	@./verification/provision_eks.sh create

.PHONY: deprovision-eks
deprovision-eks: ## Delete EKS cluster
	@echo "Deleting EKS cluster..."
	@chmod +x verification/provision_eks.sh
	@./verification/provision_eks.sh delete

.PHONY: verify-e2e-eks
verify-e2e-eks: ## Run verification against an existing EKS cluster (reads state from ~/.cache/zxporter-e2e/eks.state)
	@if [ ! -f ~/.cache/zxporter-e2e/eks.state ]; then echo "Error: State file not found. Run 'make provision-eks' first."; exit 1; fi
	@source ~/.cache/zxporter-e2e/eks.state && \
	echo "Using cached config for cluster $${CLUSTER_NAME} in $${REGION}..." && \
	AWS_PROFILE=self-hosted aws eks update-kubeconfig --region $${REGION} --name $${CLUSTER_NAME} && \
	CONTEXT=$$(kubectl config current-context) && \
	$(MAKE) verify-e2e CLUSTER_CONTEXT="$${CONTEXT}" NAMESPACE=devzero-system CNI_TYPE="$${CNI_TYPE}"

.PHONY: verify-e2e-eks-lifecycle
verify-e2e-eks-lifecycle: provision-eks ## Full EKS E2E (Provision -> Verify -> Deprovision)
	@echo "Detected User: $$(whoami)"
	@export AWS_PROFILE=$${AWS_PROFILE:-self-hosted} && \
	@VERIFY_EXIT=0; \
	$(MAKE) verify-e2e-eks || VERIFY_EXIT=$$?; \
	$(MAKE) deprovision-eks; \
	exit $$VERIFY_EXIT

.PHONY: provision-aks
provision-aks: ## Create AKS cluster
	@echo "Creating AKS cluster..."
	@chmod +x verification/provision_aks.sh
	@./verification/provision_aks.sh create

.PHONY: deprovision-aks
deprovision-aks: ## Delete AKS cluster
	@echo "Deleting AKS cluster..."
	@chmod +x verification/provision_aks.sh
	@./verification/provision_aks.sh delete

.PHONY: verify-e2e-aks
verify-e2e-aks: ## Run verification against an existing AKS cluster (reads state from ~/.cache/zxporter-e2e/aks.state)
	@if [ ! -f ~/.cache/zxporter-e2e/aks.state ]; then echo "Error: State file not found. Run 'make provision-aks' first."; exit 1; fi
	@source ~/.cache/zxporter-e2e/aks.state && \
	echo "Using cached config for cluster $${CLUSTER_NAME} in $${RESOURCE_GROUP}..." && \
	az aks get-credentials --resource-group $${RESOURCE_GROUP} --name $${CLUSTER_NAME} --overwrite-existing && \
	CONTEXT=$$(kubectl config current-context) && \
	$(MAKE) verify-e2e CLUSTER_CONTEXT="$${CONTEXT}" NAMESPACE=devzero-system CNI_TYPE="$${CNI_TYPE}"

.PHONY: verify-e2e-aks-lifecycle
verify-e2e-aks-lifecycle: provision-aks ## Full AKS E2E (Provision -> Verify -> Deprovision). Use CNI_TYPE=cilium|kubenet (default: cilium).
	@VERIFY_EXIT=0; \
	$(MAKE) verify-e2e-aks || VERIFY_EXIT=$$?; \
	$(MAKE) deprovision-aks; \
	exit $$VERIFY_EXIT

.PHONY: provision-gke
provision-gke: ## Create GKE cluster
	@echo "Creating GKE cluster..."
	@chmod +x verification/provision_gke.sh
	@./verification/provision_gke.sh create

.PHONY: deprovision-gke
deprovision-gke: ## Delete GKE cluster
	@echo "Deleting GKE cluster..."
	@chmod +x verification/provision_gke.sh
	@./verification/provision_gke.sh delete

.PHONY: verify-e2e-gke
verify-e2e-gke: ## Run verification against an existing GKE cluster (reads state from ~/.cache/zxporter-e2e/gke.state)
	@if [ ! -f ~/.cache/zxporter-e2e/gke.state ]; then echo "Error: State file not found. Run 'make provision-gke' first."; exit 1; fi
	@source ~/.cache/zxporter-e2e/gke.state && \
	echo "Using cached config for cluster $${CLUSTER_NAME} in $${REGION} in $${ZONE}..." && \
	gcloud container clusters get-credentials $${CLUSTER_NAME} --zone $${ZONE} && \
	CONTEXT=$$(kubectl config current-context) && \
	$(MAKE) verify-e2e CLUSTER_CONTEXT="$${CONTEXT}" NAMESPACE=devzero-system CNI_TYPE="$${CNI_TYPE}"

.PHONY: verify-e2e-gke-lifecycle
verify-e2e-gke-lifecycle: provision-gke ## Full GKE E2E (Provision -> Verify -> Deprovision)
	@VERIFY_EXIT=0; \
	$(MAKE) verify-e2e-gke || VERIFY_EXIT=$$?; \
	$(MAKE) deprovision-gke; \
	exit $$VERIFY_EXIT

## clean out metrics in verification directory
.PHONY: clean-metrics
clean-metrics:
	@rm -f verification/metrics-*.json

# Load simulation replicas (override to increase pressure)
LOAD_SIM_REPLICAS ?= 10

.PHONY: load-test
load-test: ## Apply load simulation manifests to stress-test zxporter collectors
	@echo "[INFO] Applying load simulation manifests..."
	@$(KUBECTL) apply -f verification/load-simulation.yaml
	@echo "[INFO] Scaling deployments to $(LOAD_SIM_REPLICAS) replicas..."
	@$(KUBECTL) scale deploy -n load-test load-web --replicas=$(LOAD_SIM_REPLICAS)
	@$(KUBECTL) scale deploy -n load-test load-api --replicas=$(LOAD_SIM_REPLICAS)
	@$(KUBECTL) scale deploy -n load-test load-worker --replicas=$(LOAD_SIM_REPLICAS)
	@echo "[INFO] Load simulation applied. Monitor with: kubectl get all -n load-test"

.PHONY: load-test-cleanup
load-test-cleanup: ## Remove all load simulation resources
	@echo "[INFO] Deleting load-test namespace..."
	@$(KUBECTL) delete ns load-test --ignore-not-found
	@echo "[INFO] Load simulation cleaned up."
