# syntax=docker/dockerfile:1

# Build natively and cross-compile: no QEMU per target architecture.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS buildstage
WORKDIR /src
ARG TARGETOS TARGETARCH
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd cmd
COPY gen gen
COPY internal internal
COPY stats/fixtures/calls.go stats/fixtures/calls.json stats/fixtures/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    sh -c 'go build -o /bin/worker ./cmd/workers/operant && go build -o /bin/run-chat ./cmd/workers/run-chat && go build -o /bin/stager ./cmd/stager'

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
# The pinned base ships busybox 1.38.0-r9, affected by CVE-2026-124747; drop this once the base carries r12 or later.
RUN apk upgrade --no-cache busybox busybox-binsh ssl_client
# git is the stager's: it clones a research project and bundles it. The workers never run it.
RUN apk add --no-cache git
COPY --from=buildstage /bin/worker /bin/run-chat /bin/stager /bin/
USER 65532:65532
# The operant worker; the run-chat worker's Deployment runs /bin/run-chat, and a stager Job /bin/stager.
ENTRYPOINT ["/bin/worker"]
