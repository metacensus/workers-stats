.PHONY: check tools lint test secrets build test-image e2e shared release-guard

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

GOLANGCI_LINT_VERSION := v2.14.0
WORKFLOWCHECK_VERSION := v0.7.0
BIN := $(CURDIR)/.bin
# installed succeeds when .bin/$(1) is module version $(2), built by the Go this module selects.
installed = go version -m $(BIN)/$(1) 2>/dev/null | awk -v v=$(2) -v g=$$(go env GOVERSION) 'NR == 1 { ok = $$2 == g } $$1 == "mod" && $$3 == v { m = 1 } END { exit !(ok && m) }'

## tools — install golangci-lint and workflowcheck at their pinned versions into the gitignored .bin/
tools:
	@$(call installed,golangci-lint,$(GOLANGCI_LINT_VERSION)) || GOBIN=$(BIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	@$(call installed,workflowcheck,$(WORKFLOWCHECK_VERSION)) || GOBIN=$(BIN) go install go.temporal.io/sdk/contrib/tools/workflowcheck@$(WORKFLOWCHECK_VERSION)

## lint — fail if Go is unformatted or fails vet, golangci-lint or workflowcheck, a script has a syntax error, or a Dockerfile fails BuildKit's checks (needs Docker)
lint: tools
	test -z "$$(gofmt -l cmd internal stats/fixtures)"
	go vet ./...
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

## test-image — check IMAGE with the network off: a sandbox's toolchain, or the worker's startup (KIND=python|r|operant; needs Docker)
test-image:
	scripts/test-image.sh $(IMAGE) $(KIND)

## e2e — drive prepare, the gates and after over the fixture in the built stats-python image, against a fake API (run make build KIND=python first; needs Docker and Go)
e2e:
	E2E_SANDBOX_IMAGE=$(IMAGE) go test -v -run '^TestE2E$$' -count=1 ./internal/analysis | tee /dev/stderr | grep -q -e '--- PASS: TestE2E '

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
