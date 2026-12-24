# ============================================================
# agentteams-controller - Standalone build for Go binaries
# ============================================================
# Produces: /agentteams-controller, /agt, /kube-apiserver, /opt/agentteams/config/crd/
# Manager Dockerfile copies these artifacts via: COPY --from=agentteams-controller ...
#
# Since v0.2: includes merged worker lifecycle, auth, credentials, and proxy.

ARG HIGRESS_REGISTRY=higress-registry.cn-hangzhou.cr.aliyuncs.com

# ============ Stage 1: Build Go binaries ============
FROM ${HIGRESS_REGISTRY}/higress/golang:1.26-alpine AS builder

ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
# The pinned base image may still carry Go 1.26.10; go.mod requires 1.26.11
# (GO-2026-6859). Let the toolchain fetch the exact patch release from GOPROXY
# instead of failing with "go.mod requires go >= 1.26.11 (running 1.26.10)".
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache gcc musl-dev

WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download || true

COPY . .
# CONTROLLER_VERSION is stamped into the binary (-X main.version) and reported
# by GET /api/v1/version. Release builds pass --build-arg CONTROLLER_VERSION=vX.Y.Z.
ARG CONTROLLER_VERSION=dev
RUN CGO_ENABLED=1 go build -ldflags "-X main.version=${CONTROLLER_VERSION} -extldflags '-static'" -o /agentteams-controller ./cmd/controller/
RUN CGO_ENABLED=0 go build -o /agt ./cmd/agt/
RUN CGO_ENABLED=0 go build -o /agentteams-kine-backup ./cmd/agentteams-kine-backup/
RUN CGO_ENABLED=0 go build -o /agentteams-kine-restore ./cmd/agentteams-kine-restore/

# ============ Stage 2: mc (MinIO Client) ============
FROM ${HIGRESS_REGISTRY}/higress/mc:20260216 AS mc

# ============ Stage 3: Download kube-apiserver (native arch to avoid QEMU TLS bugs) ============
FROM --platform=$BUILDPLATFORM ${HIGRESS_REGISTRY}/higress/alpine:3.20 AS kube-bin
ARG KUBE_VERSION=v1.31.3
# TARGETARCH is auto-injected by buildx for multi-arch builds. For plain
# `docker build` (no buildx) it is unset, so fall back to `uname -m` —
# safe here because the stage is pinned to BUILDPLATFORM and a non-buildx
# build is always single-arch == host arch.
ARG TARGETARCH
RUN apk add --no-cache curl && \
    ARCH="${TARGETARCH:-$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')}" && \
    curl -fSL -o /kube-apiserver \
      "https://dl.k8s.io/release/${KUBE_VERSION}/bin/linux/${ARCH}/kube-apiserver" && \
    chmod +x /kube-apiserver

# ============ Final: Minimal image with all artifacts ============
FROM ${HIGRESS_REGISTRY}/higress/alpine:3.20

RUN apk add --no-cache bash jq curl unzip kubectl

COPY --from=mc /usr/bin/mc /usr/local/bin/mc
COPY --from=builder /agentteams-controller /usr/local/bin/agentteams-controller
COPY --from=builder /agt /usr/local/bin/agt
COPY --from=builder /agentteams-kine-backup /usr/local/bin/agentteams-kine-backup
COPY --from=builder /agentteams-kine-restore /usr/local/bin/agentteams-kine-restore
COPY --from=kube-bin /kube-apiserver /usr/local/bin/kube-apiserver
COPY config/crd/ /opt/agentteams/config/crd/
COPY config/apparmor/ /opt/agentteams/config/apparmor/
LABEL io.agentteams.bwrap-apparmor="1"
COPY agent/ /opt/agentteams/agent/
COPY plugins/ /opt/agentteams/plugins/

# Default endpoint + token-file for the bundled `agt` CLI. The controller process mints a
# long-lived admin SA token at startup (see internal/app.bootstrapAdminCLIToken)
# and writes it to AGENTTEAMS_AUTH_TOKEN_FILE; the CLI's discoverToken() then
# auto-loads it so operators don't need to pass `-e AGENTTEAMS_AUTH_TOKEN=…` on
# every exec. Both vars are container-local defaults — `docker exec -e` still
# overrides them, and the controller binary itself does not read them.
ENV AGENTTEAMS_CONTROLLER_URL=http://127.0.0.1:8090 \
    AGENTTEAMS_AUTH_TOKEN_FILE=/var/run/agentteams/cli-token

ENTRYPOINT ["agentteams-controller"]
