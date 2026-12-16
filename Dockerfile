# GoProxy container image. Build from the repository root:
#   docker build -t goproxy:local .                 (core, the default target)
#   docker build --target vpn -t goproxy:vpn .      (core plus the docker CLI)
#
# The Go build runs on the build machine's own platform and cross-compiles for
# TARGETOS/TARGETARCH/TARGETVARIANT, so an arm64 or arm/v7 image is built
# without emulating the compiler. CGO is off, so the binary is static.

ARG GO_IMAGE=golang:1.27.5-alpine
ARG RUNTIME_IMAGE=alpine:3.24

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src/core

# Module download in its own layer: it changes only when go.mod or go.sum do.
COPY core/go.mod core/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY core/ ./
# The VERSION file is the fallback version. docker/goproxy-docker.sh passes
# --build-arg VERSION=<scripts/version.sh output>, which wins when set.
COPY VERSION /src/VERSION

ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
ARG VERSION=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -eux; \
    case "${TARGETVARIANT}" in \
      v6) export GOARM=6 ;; \
      v7) export GOARM=7 ;; \
    esac; \
    VER="${VERSION:-$(tr -d '[:space:]' < /src/VERSION)}"; \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -ldflags="-s -w -X main.Version=${VER}" \
      -o /out/goproxyd ./cmd/goproxyd

# What the runtime needs besides the binary. Prepared on the build machine's own
# platform, because certificates, time zones and an empty folder are the same on
# every CPU: the Raspberry Pi images then build without ARM emulation.
FROM --platform=$BUILDPLATFORM ${RUNTIME_IMAGE} AS rootfs
RUN apk add --no-cache ca-certificates tzdata \
 && mkdir -p /out/etc/ssl /out/usr/share /out/data \
 && cp -a /etc/ssl/certs /out/etc/ssl/ \
 && cp -a /usr/share/zoneinfo /out/usr/share/ \
 && { cat /etc/passwd; echo 'goproxy:x:1000:1000:goproxy:/data:/sbin/nologin'; } > /out/etc/passwd \
 && { cat /etc/group; echo 'goproxy:x:1000:'; } > /out/etc/group

# Shared runtime: plain alpine, a fixed non-root user, and /data as the one
# place the daemon writes (the root file system is read-only). No RUN here.
FROM ${RUNTIME_IMAGE} AS base
COPY --from=rootfs /out/etc/ /etc/
COPY --from=rootfs /out/usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=rootfs --chown=1000:1000 /out/data /data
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
