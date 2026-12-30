.PHONY: check tools proto lint test secrets build test-image e2e test-integration shared release-guard

.DEFAULT_GOAL := help

# help, latest and release come from metacensus/skills' make/release.mk
# at this commit; make fetches it into the gitignored .shared/ when it is missing.
SHARED_REF      := 7e91843ab5a55d55c1b59f9fd2898996aa083c40
SHARED          := .shared/$(SHARED_REF)
HOOKS_DIR       :=
RELEASE_CONFIRM := About to tag and push $$TAG.
# No default: a release names its TYPE or VERSION.
TYPE            ?=
-include $(SHARED)/release.mk

## shared — fetch the shared make fragment at SHARED_REF
shared: $(SHARED)/release.mk

$(SHARED)/release.mk:
	mkdir -p $(@D) && curl -fsSL https://raw.githubusercontent.com/metacensus/skills/$(SHARED_REF)/make/release.mk -o $@.tmp && mv $@.tmp $@

## check — every gate: lint and test
check: shared lint test

BIN := $(CURDIR)/.bin

## tools — install golangci-lint and workflowcheck from tools/go.mod, and buf and protoc-gen-go from tools/proto/go.mod, into the gitignored .bin/
tools:
	cd tools && GOWORK=off GOBIN=$(BIN) go install tool
	cd tools/proto && GOWORK=off GOBIN=$(BIN) go install tool

## proto — regenerate gen/ from proto/
proto: tools
	PATH="$(BIN):$$PATH" $(BIN)/buf generate

## lint — fail if proto/ fails buf's lint or format or gen/ is not what it generates, Go is unformatted or fails vet (the integration tests too), golangci-lint or workflowcheck, a script has a syntax error, or a Dockerfile fails BuildKit's checks (needs Docker)
lint: tools
	$(BIN)/buf lint
	$(BIN)/buf format -d --exit-code
	gen=$$(mktemp -d) && PATH="$(BIN):$$PATH" $(BIN)/buf generate -o "$$gen" && diff -r "$$gen/gen" gen && rm -rf "$$gen"
	test -z "$$(gofmt -l cmd internal e2e stats/fixtures)"
	go vet ./...
	go vet -tags=integration ./...
	$(BIN)/golangci-lint run ./...
	$(BIN)/workflowcheck ./...
	sh -n scripts/test-image.sh
	docker build --check -f sandbox/Dockerfile --target python .
	docker build --check -f sandbox/Dockerfile --target r .
	docker build --check -f cmd/workers/operant/Dockerfile .

## test — run the stats library's tests and the operant's (needs uv and Go)
test:
	uv run --directory stats --frozen pytest
	go test ./...

GITLEAKS := ghcr.io/gitleaks/gitleaks:v8.30.1@sha256:c00b6bd0aeb3071cbcb79009cb16a60dd9e0a7c60e2be9ab65d25e6bc8abbb7f

## secrets — scan the whole git history for secrets with gitleaks, from a clone or a worktree (needs Docker)
secrets:
	common=$$(git rev-parse --path-format=absolute --git-common-dir); \
	gitdir=$$(git rev-parse --path-format=absolute --git-dir); \
	docker run --rm -v "$$PWD:/repo:ro" -v "$$common:/git:ro" -e GIT_DIR="/git$${gitdir#$$common}" \
	  -e GIT_CONFIG_COUNT=1 -e GIT_CONFIG_KEY_0=safe.directory -e GIT_CONFIG_VALUE_0='*' \
	  $(GITLEAKS) git --no-banner --redact --verbose /repo

# python or r: a sandbox's Dockerfile target and image; operant: the worker's image.
KIND ?= python
ifeq ($(KIND),operant)
IMAGE ?= worker-agents-stats-operant
BUILD := -f cmd/workers/operant/Dockerfile
else
IMAGE ?= sandbox-stats-$(KIND)
BUILD := -f sandbox/Dockerfile --target $(KIND)
endif

## build — build IMAGE on native arm64 (KIND=python|r|operant; needs Docker)
build:
	docker build --platform linux/arm64 $(BUILD) -t $(IMAGE) .

## test-image — check IMAGE with the network off: a sandbox's toolchain, or each worker's startup (KIND=python|r|operant; needs Docker)
test-image:
	scripts/test-image.sh $(IMAGE) $(KIND)

## e2e — drive prepare, the gates and after over the fixture in the built stats-python image, against a fake API (run make build KIND=python first; needs Docker and Go)
e2e:
	E2E_SANDBOX_IMAGE=$(IMAGE) go test -v -run '^TestE2E$$' -count=1 ./internal/analysis | tee /dev/stderr | grep -q -e '--- PASS: TestE2E '

# library-agents at the version go.mod pins, whose e2e harness test-integration
# runs, its images built from the module cache.
AGENTS_DIR = $(shell go list -m -f '{{.Dir}}' github.com/metacensus/library-agents)

## test-integration — prepare an invented project's corpus in a stats-python sandbox, through library-agents' e2e harness, its object store and the images built here from it (needs Docker)
# Tagged per checkout, so worktrees testing at once never load each other's images.
test-integration: TAG = test-$(shell printf %s '$(CURDIR)' | cksum | cut -d' ' -f1)
test-integration: SIDECAR_IMAGE = metacensus/worker-agents-sidecar:$(TAG)
test-integration: NODE_IMAGE = metacensus/e2e-node:$(TAG)
test-integration: STATS_SANDBOX_IMAGE = sandbox-stats-python:$(TAG)
test-integration: BASE_IMAGE = $(shell sed -nE 's/^[[:space:]]*BaseImage *= *"([^"]*)"/\1/p' $(AGENTS_DIR)/lib/sandbox/v1/types.go)
test-integration:
	test -n "$(AGENTS_DIR)" && test -n "$(BASE_IMAGE)"
	docker build -t $(BASE_IMAGE) - < $(AGENTS_DIR)/lib/sandbox/v1/Dockerfile
	docker build -f $(AGENTS_DIR)/cmd/workers/sidecar/Dockerfile -t $(SIDECAR_IMAGE) $(AGENTS_DIR)
	docker build -t $(NODE_IMAGE) $(AGENTS_DIR)/e2e/harness
	docker build -f sandbox/Dockerfile --target python -t $(STATS_SANDBOX_IMAGE) .
	SIDECAR_IMAGE=$(SIDECAR_IMAGE) NODE_IMAGE=$(NODE_IMAGE) STATS_SANDBOX_IMAGE=$(STATS_SANDBOX_IMAGE) go test -v -failfast -tags=integration -count=1 -timeout 20m ./e2e/...

## release-guard — fetch origin's tags, then refuse a release while the tree is dirty or HEAD is off origin/main
release-guard:
	@set -e; \
	git fetch -q --tags origin main; \
	if [ -n "$$(git status --porcelain)" ]; then \
		echo "Error: working tree is dirty; commit or clean it before releasing"; \
		exit 1; \
	fi; \
	if ! git merge-base --is-ancestor HEAD origin/main; then \
		echo "Error: HEAD is not on origin/main; refusing to tag"; \
		exit 1; \
	fi
