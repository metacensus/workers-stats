# syntax=docker/dockerfile:1

# Build natively and cross-compile: no QEMU per target architecture.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS buildstage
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

FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# The pinned base ships busybox 1.38.0-r9, affected by CVE-2026-124747; drop this once the base carries r12 or later.
RUN apk upgrade --no-cache busybox busybox-binsh ssl_client
# git is the stager's: it clones a research project and bundles it. The workers never run it.
RUN apk add --no-cache git
COPY --from=buildstage /bin/worker /bin/run-chat /bin/stager /bin/
USER 65532:65532
# The operant worker; the run-chat worker's Deployment runs /bin/run-chat, and a stager Job /bin/stager.
ENTRYPOINT ["/bin/worker"]
