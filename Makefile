.PHONY: help check lint build test-image

.DEFAULT_GOAL := help

help:
	@awk -F' — ' '/^## /{ sub(/^## /, ""); printf "  make %-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

## check — every gate: lint
check: lint

## lint — fail if a script has a syntax error or a Dockerfile fails BuildKit's checks (needs Docker)
lint:
	sh -n scripts/test-image.sh
	docker build --check -f sandbox/Dockerfile --target python .
	docker build --check -f sandbox/Dockerfile --target r .

# python or r: the Dockerfile target, and the image's name.
KIND ?= python
IMAGE ?= sandbox-stats-$(KIND)

## build — build sandbox-stats-$(KIND) on native arm64 (KIND=python|r; needs Docker)
build:
	docker build --platform linux/arm64 -f sandbox/Dockerfile --target $(KIND) -t $(IMAGE) .

## test-image — run IMAGE's toolchain with the network off (KIND=python|r; needs Docker)
test-image:
	scripts/test-image.sh $(IMAGE) $(KIND)
