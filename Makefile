# Image URL to use all building/pushing image targets
IMG ?= controller:latest
MIGRATION_IMG ?= supervisor-network-migration-operator:latest
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION ?= 1.33.0
LDFLAGS            :=
GOFLAGS            :=
COVERAGE	       ?= false
BINDIR             ?= $(CURDIR)/bin
GO_FILES           := $(shell find . -type d -name '.cache' -prune -o -type f -name '*.go' -print)

GOLANGCI_LINT_VERSION := v2.11.4
GOLANGCI_LINT_BINDIR  := $(CURDIR)/.golangci-bin
GOLANGCI_LINT_BIN     := $(GOLANGCI_LINT_BINDIR)/$(GOLANGCI_LINT_VERSION)/golangci-lint

# Setting SHELL to bash allows bash commands to be executed by recipes.
# This is a requirement for 'setup-envtest.sh' in the test target.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build build-clean build-migration

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk commands is responsible for reading the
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
.PHONY: changecrd
changecrd: manifests generate generate-api-docs


.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1" output:crd:artifacts:config=build/yaml/crd/legacy/
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1" output:crd:artifacts:config=build/yaml/crd/vpc/
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd:allowDangerousTypes=true webhook paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1" output:crd:artifacts:config=build/yaml/crd/eas/
	$(CONTROLLER_GEN) crd paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1" output:crd:artifacts:config=build/yaml/crd/migration/
	$(MAKE) manifests-migration

# NOTE: EAS types are served by the generic API server (via APIService), NOT as CRDs.
# Do NOT run controller-gen crd for pkg/apis/eas/v1alpha1 — installing EAS CRDs alongside
# the APIService causes duplicate-resource conflicts in kube-apiserver.

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./pkg/apis/..."
	$(MAKE) generate-migration

.PHONY: fmt
fmt: ## Run go fmt against code.
	@echo
	@echo "===> Formatting Go files <==="
	@gofmt -s -l -w $(GO_FILES)

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

$(GOLANGCI_LINT_BIN):
	@echo "===> Installing Golangci-lint <==="
	@rm -rf $(GOLANGCI_LINT_BINDIR)/* # remove old versions
	@curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b $(GOLANGCI_LINT_BINDIR)/$(GOLANGCI_LINT_VERSION) $(GOLANGCI_LINT_VERSION)

.PHONY: golangci
golangci: $(GOLANGCI_LINT_BIN)
	@echo "===> Running golangci (linux) <==="
	@GOOS=linux $(GOLANGCI_LINT_BIN) run -c $(CURDIR)/.golangci.yml

.PHONY: golangci-fix
golangci-fix: $(GOLANGCI_LINT_BIN)
	@echo "===> Running golangci (linux) <==="
	@GOOS=linux $(GOLANGCI_LINT_BIN) run -c $(CURDIR)/.golangci.yml --fix

.PHONY: .coverage
.coverage:
	mkdir -p $(CURDIR)/.coverage

.PHONY: test
test: manifests generate fmt vet envtest .coverage ## Run tests with clean output (only pass/fail results)
	ENVTEST_K8S_VERSION="$(ENVTEST_K8S_VERSION)" ./hack/test-unit.sh

.PHONY: test-snaps-update
test-snaps-update: ## Run unit tests and cleanly regenerate snapshots without orphan blocks (Usage: make test-snaps-update [FEATURE=subnet | ALL=true])
	@FEATURE="$(FEATURE)" ALL="$(ALL)" ./hack/update-snapshots.sh $(FEATURE)

.PHONY: test-snaps-cleanup
test-snaps-cleanup: ## Detect and delete obsolete centralized snapshot files whose feature names are no longer referenced in any Go code
	@./hack/snaps-cleanup.sh

##@ Build

.PHONY: build
build: generate fmt vet ## Build manager binary.
	@mkdir -p $(BINDIR)
ifeq ($(COVERAGE), true)
	GOOS=linux go build -o $(BINDIR)/manager -covermode atomic $(GOFLAGS) -ldflags '$(LDFLAGS)' cmd/main.go
else
	GOOS=linux go build -o $(BINDIR)/manager $(GOFLAGS) -ldflags '$(LDFLAGS)' cmd/main.go
endif

.PHONY: build-migration generate-migration manifests-migration test-migration test-migration-api
build-migration: generate-migration ## Build the separate Supervisor migration executable.
	@mkdir -p $(BINDIR)
ifeq ($(COVERAGE), true)
	GOOS=linux go build -o $(BINDIR)/supervisor-network-migration-operator -covermode atomic $(GOFLAGS) -ldflags '$(LDFLAGS)' ./cmd_migration
else
	GOOS=linux go build -o $(BINDIR)/supervisor-network-migration-operator $(GOFLAGS) -ldflags '$(LDFLAGS)' ./cmd_migration
endif

.PHONY: docker-build-migration
docker-build-migration: ## Build the dedicated Supervisor migration image.
	docker build -f build/image/migration/Dockerfile -t $(MIGRATION_IMG) .

generate-migration: controller-gen ## Generate migration API deepcopy implementations.
	$(CONTROLLER_GEN) object:headerFile=hack/migration-boilerplate.go.txt paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"

manifests-migration: controller-gen ## Generate migration CRDs and RBAC for the shared NCP Pod.
	$(CONTROLLER_GEN) crd:headerFile=hack/migration-boilerplate.yaml.txt paths="github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1" output:crd:artifacts:config=build/yaml/crd/migration/
	$(CONTROLLER_GEN) rbac:roleName=supervisor-network-migration-operator,headerFile=hack/migration-boilerplate.yaml.txt paths="./pkg/migration/..." output:rbac:dir=build/yaml/migration/rbac/

test-migration: generate-migration manifests-migration test-migration-api ## Test the migration framework, API admission, and shared configuration.
	go test ./cmd_migration/... ./pkg/migration/... ./pkg/nsx/services/migration/... ./pkg/config

test-migration-api: generate-migration manifests-migration ## Test migration API admission and serialization in the API module.
	cd pkg/apis && go test ./migration/v1alpha1

.PHONY: test-vpc-api
test-vpc-api: ## Test VPC APIs in the API module.
	cd pkg/apis && go test ./vpc/v1alpha1

.PHONY: build-clean
build-clean: generate fmt vet ## Build clean binary.
	@mkdir -p $(BINDIR)
	GOOS=linux go build -o $(BINDIR)/clean $(GOFLAGS) -ldflags '$(LDFLAGS)' cmd_clean/main.go

.PHONY: build-eas
build-eas: generate fmt vet ## Build EAS (Extension API Server) binary.
	@mkdir -p $(BINDIR)
	GOOS=linux go build -o $(BINDIR)/eas $(GOFLAGS) -ldflags '$(LDFLAGS)' cmd_eas/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

.PHONY: docker-build
docker-build: test ## Build docker image with the manager.
	docker build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	docker push ${IMG}

.PHONY: photon
photon:
	docker build -t github.com/vmware-tanzu/nsx-operator -f build/image/photon/Dockerfile .

.PHONY: eas
eas:
	docker build -t github.com/vmware-tanzu/nsx-eas -f build/image/eas/Dockerfile .

.PHONY: carvel-package
carvel-package: manifests ## Build Carvel package for nsx-operator
	@if [ -d "../nsx-ujo/installation/carvel" ]; then \
		$(MAKE) -C ../nsx-ujo/installation/wcp carvel-package; \
	else \
		echo "nsx-ujo directory not found at ../nsx-ujo"; \
	fi

.PHONY: clean
clean:
	@rm -rf $(BINDIR)
	@rm -rf $(GOLANGCI_LINT_BINDIR)
	@rm -rf $(CURDIR)/.coverage

.PHONY: verify
verify:
	@echo "===> Verifying spellings <==="
	GO=$(GO) $(CURDIR)/hack/verify-spelling.sh

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build build/yaml/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build build/yaml/crd | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd build/yaml/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build build/yaml/default | kubectl apply -f -

.PHONY: undeploy
undeploy: ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build build/yaml/default | kubectl delete --ignore-not-found=$(ignore-not-found) -f -

CONTROLLER_GEN = $(shell pwd)/bin/controller-gen
.PHONY: controller-gen
controller-gen: ## Download controller-gen locally if necessary.
	$(call go-get-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen@v0.16.5)

KUSTOMIZE = $(shell pwd)/bin/kustomize
.PHONY: kustomize
kustomize: ## Download kustomize locally if necessary.
	$(call go-get-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v3@v3.8.7)

.PHONY: code-generator
code-generator: ## Download code-generator locally if necessary.
	go mod download k8s.io/code-generator@v0.35.1

generated: code-generator
	./hack/update-codegen.sh

OPENAPI_GEN = $(shell pwd)/bin/openapi-gen
# Use go.mod's Go version for package loading: a newer Go on PATH may expose
# standard-library syntax that the generator's parser does not support.
OPENAPI_GOTOOLCHAIN ?= $(shell awk '$$1 == "go" {print "go" $$2; exit}' go.mod)
# openapi-gen moved from k8s.io/code-generator to k8s.io/kube-openapi (since ~v0.27).
# We install it directly via "go install" in the project root so it uses the
# version already pinned in go.mod without needing to create a throw-away module.
.PHONY: openapi-gen
openapi-gen: ## Build openapi-gen binary into bin/ (uses k8s.io/kube-openapi version from go.mod).
	@[ -f $(OPENAPI_GEN) ] || GOTOOLCHAIN=$(OPENAPI_GOTOOLCHAIN) GOBIN=$(CURDIR)/bin go install k8s.io/kube-openapi/cmd/openapi-gen

.PHONY: generate-eas-openapi
generate-eas-openapi: openapi-gen ## Generate OpenAPI definitions for EAS types plus the apimachinery meta/v1 and version types they reference.
	GOTOOLCHAIN=$(OPENAPI_GOTOOLCHAIN) $(OPENAPI_GEN) \
	  --output-dir     pkg/apis/eas/v1alpha1 \
	  --output-pkg     github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1 \
	  --output-file    zz_generated.openapi.go \
	  --go-header-file hack/boilerplate.go.txt \
	  --report-filename - \
	  github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1 \
	  k8s.io/apimachinery/pkg/apis/meta/v1 \
	  k8s.io/apimachinery/pkg/version
	@echo ""
	@echo "Generated pkg/apis/eas/v1alpha1/zz_generated.openapi.go"

CRD_REF_DOCS = $(shell pwd)/bin/crd-ref-docs
.PHONY: crd-ref-docs
crd-ref-docs: ## Install crd-ref-docs
	$(call go-get-tool,$(CRD_REF_DOCS),github.com/elastic/crd-ref-docs@v0.3.0)

.PHONY: generate-api-docs
generate-api-docs: crd-ref-docs
generate-api-docs: ## Generate API documentation
	$(CRD_REF_DOCS) \
	  --renderer=markdown \
	  --source-path=./pkg/apis/vpc/v1alpha1 \
	  --config=./.crd-ref-docs/config.yaml \
	  --output-path=./docs/ref/apis/
	mv ./docs/ref/apis/out.md ./docs/ref/apis/vpc.md
	$(CRD_REF_DOCS) --renderer=markdown --source-path=./pkg/apis/migration/v1alpha1 --config=./.crd-ref-docs/config.yaml --output-path=./docs/ref/apis/migration.md
	$(CRD_REF_DOCS) \
	  --renderer=markdown \
	  --source-path=./pkg/apis/legacy/v1alpha1 \
	  --config=./.crd-ref-docs/config.yaml \
	  --output-path=./docs/ref/apis/
	mv ./docs/ref/apis/out.md ./docs/ref/apis/legacy.md
	$(CRD_REF_DOCS) \
	  --renderer=markdown \
	  --source-path=./pkg/apis/migration/v1alpha1 \
	  --config=./.crd-ref-docs/config.yaml \
	  --output-path=./docs/ref/apis/migration.md

ENVTEST = $(shell pwd)/bin/setup-envtest
.PHONY: envtest
envtest: ## Download envtest-setup locally if necessary.
	$(call go-get-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest@latest)

# go-get-tool will 'go get' any package $2 and install it to $1.
PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))
define go-get-tool
@[ -f $(1) ] || { \
set -e ;\
TMP_DIR=$$(mktemp -d) ;\
cd $$TMP_DIR ;\
go mod init tmp ;\
echo "Downloading $(2)" ;\
GOBIN=$(PROJECT_DIR)/bin go install $(2) ;\
rm -rf $$TMP_DIR ;\
}
endef
