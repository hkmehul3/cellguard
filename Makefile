IMG ?= cellguard:dev
CELLS ?= cell-1 cell-2
ENVTEST_K8S_VERSION ?= 1.32.0

CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.17.2
SETUP_ENVTEST  ?= go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.20

.PHONY: help
help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-14s %s\n", $$1, $$2}'

##@ Development

.PHONY: tidy
tidy: ## Resolve Go dependencies (run once after cloning)
	go mod tidy

.PHONY: generate
generate: ## Regenerate DeepCopy methods
	$(CONTROLLER_GEN) object paths="./api/..."

.PHONY: manifests
manifests: ## Regenerate CRD and RBAC from kubebuilder markers
	$(CONTROLLER_GEN) rbac:roleName=cellguard-manager crd paths="./..." \
		output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac

.PHONY: fmt vet
fmt: ## go fmt
	go fmt ./...
vet: ## go vet
	go vet ./...

.PHONY: test-unit
test-unit: ## Self-healing policy tests (no cluster needed)
	go test ./internal/heal/... -v

.PHONY: test
test: manifests generate fmt vet ## All tests, including envtest integration tests
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		go test ./... -coverprofile cover.out

##@ Build

.PHONY: build
build: fmt vet ## Build manager and cellctl into bin/
	go build -o bin/manager ./cmd/manager
	go build -o bin/cellctl ./cmd/cellctl

.PHONY: run
run: ## Run the operator against the current kubectl context
	go run ./cmd/manager --cell-name=$${CELL_NAME:-local}

.PHONY: docker-build
docker-build: ## Build the operator image
	docker build -t $(IMG) .

##@ Cells (kind)

.PHONY: cells-up
cells-up: ## Create one kind cluster per cell and deploy the operator into each
	CELLS="$(CELLS)" IMG=$(IMG) ./hack/cells-up.sh

.PHONY: cells-down
cells-down: ## Delete the kind cells
	for c in $(CELLS); do kind delete cluster --name $$c; done

.PHONY: demo
demo: build ## Walk through self-healing and cell-by-cell rollout
	CELLS="$(CELLS)" ./hack/demo.sh
