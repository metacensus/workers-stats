.PHONY: help check lint test build test-image

.DEFAULT_GOAL := help

help:
	@awk -F' — ' '/^## /{ sub(/^## /, ""); printf "  make %-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

## check — every gate: lint and test
check: lint test

## lint — fail if Go is unformatted or fails vet, a script has a syntax error, or a Dockerfile fails BuildKit's checks (needs Docker)
lint:
	test -z "$$(gofmt -l cmd internal)"
	go vet ./...
	sh -n scripts/test-image.sh
	docker build --check -f sandbox/Dockerfile --target python .
	docker build --check -f sandbox/Dockerfile --target r .
	docker build --check -f cmd/workers/operant/Dockerfile .

## test — run the stats library's tests and the operant's (needs uv and Go)
test:
	uv run --directory stats --frozen pytest
	go test ./...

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
