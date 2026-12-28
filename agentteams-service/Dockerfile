# syntax=docker/dockerfile:1

# Build stage: the module pins go 1.26.11; the base is pinned to the same
# patch level so the build never relies on GOTOOLCHAIN auto-fetch.
FROM golang:1.26.11 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-service ./cmd/agentteams-service
# U5-2: the supervised task module binary. The kernel supervisor spawns it
# when AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED=true; the default
# AGENTTEAMS_SERVICE_TASKFORGE_BIN=taskforge resolves to this image path
# via PATH.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/taskforge ./cmd/taskforge
# Migration/import tools ship in the same image for the maintenance window
# (legacy project/room/ACL migration and resource import). They are not
# started by the service entrypoint; operators invoke them explicitly.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/legacy-corpus-merge ./cmd/legacy-corpus-merge
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/project-room-migrate ./cmd/project-room-migrate
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/project-acl-migrate ./cmd/project-acl-migrate
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-import ./cmd/agentteams-import
# R3 native ExternalAgent import: external-agents.json -> res.external_agents
# (dry-run by default, idempotent upsert with -apply).
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-ea-import ./cmd/agentteams-ea-import
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-export ./cmd/agentteams-export
# Read-only reconciliation gate for the CRD-to-DB migration: compares an
# agentteams-export directory with the active resource tables.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/agentteams-verify ./cmd/agentteams-verify

# Runtime stage: CPython 3.12 + the pinned PowerContext wheel. PowerContext
# is the default memory service (D8), so the default service image must ship
# its runtime and adapter; the default image is no longer Python-free.
#
# Pin source: modules/powercontext/powercontext.lock
# (pypi:powercontext==1.6.3). The top-level wheel sha256 is verified inside
# the build against the lock value; the extras install pulls the same
# version's dependencies from PyPI.
#
# Base is python:3.12-slim (glibc/Debian): the "builtin" extra depends on
# sqlite-vec, which publishes manylinux wheels only (no musllinux), so an
# Alpine base cannot resolve its dependencies.
FROM python:3.12-slim
ARG POWERCONTEXT_VERSION=1.6.3
ARG POWERCONTEXT_WHEEL_SHA256=d12235e49f0c023a8f202f10301115d8eef37cb7c3d7c113b93a75277086ce86
RUN set -eux; \
    useradd --uid 10001 --system --create-home --home-dir /home/app --shell /usr/sbin/nologin app; \
    pip download --no-deps --quiet --dest /wheel "powercontext==${POWERCONTEXT_VERSION}"; \
    echo "${POWERCONTEXT_WHEEL_SHA256}  /wheel/powercontext-${POWERCONTEXT_VERSION}-py3-none-any.whl" | sha256sum -c -; \
    pip install --no-cache-dir "powercontext[builtin,cli,server]==${POWERCONTEXT_VERSION}"; \
    rm -rf /wheel
# Per-agent ReMe runtime for the platform-side memory service (design doc
# 10). Pinned to ReMe main @ 0f2f6734 — the first revision exposing the
# REME_API_TOKEN instance-token mechanism the manager's per-agent proxy
# depends on; the PyPI release reme-ai==0.4.2.3 predates it. Content-hash
# pinned like the PowerContext wheel above. Installed into an isolated
# venv at /opt/reme-venv so its dependency tree (fastapi/uvicorn/fastmcp)
# cannot collide with PowerContext's system-Python packages. The manager
# is only active when AGENTTEAMS_SERVICE_REME_ENABLED=true at runtime.
ARG REME_TARBALL_URL=https://codeload.github.com/agentscope-ai/ReMe/tar.gz/0f2f6734
ARG REME_TARBALL_SHA256=f936af4d78e3469ddf86ad5c42b40c9fa6c978128a7db19178bff9a2db8769ab
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends curl; \
    rm -rf /var/lib/apt/lists/*; \
    curl -fL --retry 3 -o /tmp/reme.tar.gz "${REME_TARBALL_URL}"; \
    echo "${REME_TARBALL_SHA256}  /tmp/reme.tar.gz" | sha256sum -c -; \
    python3 -m venv /opt/reme-venv; \
    /opt/reme-venv/bin/pip install --no-cache-dir --upgrade pip setuptools wheel; \
    /opt/reme-venv/bin/pip install --no-cache-dir "/tmp/reme.tar.gz[as]" "openai-codex>=0.174.0"; \
    rm -rf /tmp/reme.tar.gz; \
    /opt/reme-venv/bin/python -c "import reme, openai_codex; assert reme.__version__ == '0.4.3', reme.__version__"
COPY --from=build /out/agentteams-service /usr/local/bin/agentteams-service
COPY --from=build /out/taskforge /usr/local/bin/taskforge
COPY --from=build /out/legacy-corpus-merge /usr/local/bin/legacy-corpus-merge
COPY --from=build /out/project-room-migrate /usr/local/bin/project-room-migrate
COPY --from=build /out/project-acl-migrate /usr/local/bin/project-acl-migrate
COPY --from=build /out/agentteams-import /usr/local/bin/agentteams-import
COPY --from=build /out/agentteams-ea-import /usr/local/bin/agentteams-ea-import
COPY --from=build /out/agentteams-export /usr/local/bin/agentteams-export
COPY --from=build /out/agentteams-verify /usr/local/bin/agentteams-verify
COPY --chown=app:app modules/powercontext/adapter.py modules/powercontext/manifest.json modules/powercontext/allowlist.json modules/powercontext/powercontext.lock /opt/agentteams/powercontext/
# POWERCONTEXT_HOME holds the local cursor-signing key and plugin state (D7:
# local disk/PVC). POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase refuses PC's
# SQLite default; deployments must inject POWERCONTEXT_SERVER_DATABASE_URL
# (embedded seekdb or k8s OceanBase, database `mem` per D52/D127).
RUN mkdir -p /data/powercontext /data/reme /run/agentteams/modules/powercontext \
    && chmod 0700 /run/agentteams/modules/powercontext \
    && chown -R app:app /data/powercontext /data/reme /run/agentteams
ENV POWERCONTEXT_HOME=/data/powercontext \
    POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase \
    AGENTTEAMS_SERVICE_POWERCONTEXT_ENABLED=true \
    AGENTTEAMS_SERVICE_POWERCONTEXT_PROXY_ENABLED=true \
    AGENTTEAMS_SERVICE_POWERCONTEXT_DIR=/opt/agentteams/powercontext \
    AGENTTEAMS_SERVICE_POWERCONTEXT_PYTHON=/usr/local/bin/python3 \
    AGENTTEAMS_SERVICE_POWERCONTEXT_SOCKET=/run/agentteams/modules/powercontext/powercontext.sock \
    AGENTTEAMS_SERVICE_REME_VENV=/opt/reme-venv \
    AGENTTEAMS_SERVICE_REME_WORKSPACE_ROOT=/data/reme
USER app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/agentteams-service"]
