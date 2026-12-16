# GoProxy container image. Build from the repository root:
#   docker build -t goproxy:local .                 (core, the default target)
#   docker build --target vpn -t goproxy:vpn .      (core plus the docker CLI)
#
# The Go build runs on the build machine's own platform and cross-compiles for
# TARGETOS/TARGETARCH/TARGETVARIANT, so an arm64 or arm/v7 image is built
# without emulating the compiler. CGO is off, so the binary is static.

ARG GO_IMAGE=golang:1.24.5-alpine
ARG RUNTIME_IMAGE=alpine:3.22

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src/core

# Module download in its own layer: it changes only when go.mod or go.sum do.
COPY core/go.mod core/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY core/ ./

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eux; \
    case "${TARGETVARIANT}" in \
      v6) export GOARM=6 ;; \
      v7) export GOARM=7 ;; \
    esac; \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/goproxyd ./cmd/goproxyd

# Shared runtime: no shell tools beyond alpine, a fixed non-root user, and
# /data as the one place the daemon writes (the root file system is read-only).
FROM ${RUNTIME_IMAGE} AS base
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -g 1000 goproxy \
 && adduser -D -u 1000 -G goproxy -h /data -H goproxy \
 && mkdir -p /data \
 && chown 1000:1000 /data
COPY --from=build /out/goproxyd /usr/local/bin/goproxyd
ENV GOPROXY_CONTAINER=1 \
    HOME=/data \
    TZ=UTC
USER 1000:1000
WORKDIR /data
VOLUME /data
EXPOSE 4880 4881
ENTRYPOINT ["/usr/local/bin/goproxyd", "--config", "/data/config.json", "--data-dir", "/data"]

# Optional: the VPN variant. The docker CLI lets the daemon start per-account
# VPN containers through the mounted socket (see docs/docker.md, VPN section).
FROM base AS vpn
USER root
RUN apk add --no-cache docker-cli docker-cli-buildx
USER 1000:1000

# Default target (last stage).
FROM base AS core
