#!/usr/bin/env bash
# Disposable full-install e2e against the website one-click installer.
# Opt-in: AGENTTEAMS_E2E_RUN=1. Namespaces every mutable
# container/network/volume and uses non-default ports, then verifies the
# default agentteams-* resources were untouched.
#
# Installer resolution: AGENTTEAMS_E2E_INSTALLER (local path) wins;
# otherwise the live installer is downloaded from
# https://agentteams.cloud/install.sh. The installer must support
# AGENTTEAMS_INSTALL_NAMESPACE (see install/website-installer-namespace.patch
# for the reference patch; pending in the website repository); until then
# this script skips loudly instead of running, so it can never clobber a
# default install.
set -euo pipefail

if [[ "${AGENTTEAMS_E2E_RUN:-}" != "1" ]]; then
  echo "Refusing to run: set AGENTTEAMS_E2E_RUN=1" >&2
  exit 2
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
NS="at-e2e-$$"
E2E_HOME="${TMPDIR:-/tmp}/${NS}-home"
mkdir -p "$E2E_HOME"
export HOME="$E2E_HOME"

INSTALLER="${AGENTTEAMS_E2E_INSTALLER:-}"
if [[ -z "$INSTALLER" ]]; then
  INSTALLER="${E2E_HOME}/install.sh"
  curl -fsSL --max-time 120 https://agentteams.cloud/install.sh -o "$INSTALLER"
fi
if ! grep -q 'AGENTTEAMS_INSTALL_NAMESPACE' "$INSTALLER"; then
  echo "SKIP: installer at $INSTALLER has no AGENTTEAMS_INSTALL_NAMESPACE support yet"
  echo "      (reference patch: install/website-installer-namespace.patch)"
  exit 0
fi

ENV_FILE="$E2E_HOME/agentteams-manager.env"
WORKSPACE="${TMPDIR:-/tmp}/${NS}-manager"
export AGENTTEAMS_INSTALL_NAMESPACE="$NS"
export AGENTTEAMS_ENV_FILE="$ENV_FILE"
export AGENTTEAMS_WORKSPACE_DIR="$WORKSPACE"
export AGENTTEAMS_NON_INTERACTIVE=1
export AGENTTEAMS_LANGUAGE=en
export AGENTTEAMS_DASHBOARD=0
export AGENTTEAMS_LLM_API_KEY="${AGENTTEAMS_E2E_LLM_API_KEY:-e2e-placeholder}"
if [[ -n "${AGENTTEAMS_E2E_LLM_BASE_URL:-}" ]]; then
  export AGENTTEAMS_LLM_PROVIDER="${AGENTTEAMS_E2E_LLM_PROVIDER:-openai-compat}"
  export AGENTTEAMS_OPENAI_BASE_URL="${AGENTTEAMS_E2E_LLM_BASE_URL}"
  export AGENTTEAMS_DEFAULT_MODEL="${AGENTTEAMS_E2E_LLM_MODEL:-qwen3.5-4b-q8}"
  export AGENTTEAMS_MODEL_CONTEXT_WINDOW="${AGENTTEAMS_E2E_LLM_CONTEXT:-40000}"
  export AGENTTEAMS_MODEL_MAX_TOKENS="${AGENTTEAMS_E2E_LLM_MAX_TOKENS:-1024}"
fi
free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("", 0)); print(s.getsockname()[1]); s.close()'
}
export AGENTTEAMS_PORT_GATEWAY="${AGENTTEAMS_E2E_PORT_GATEWAY:-$(free_port)}"
export AGENTTEAMS_PORT_CONSOLE="${AGENTTEAMS_E2E_PORT_CONSOLE:-$(free_port)}"
export AGENTTEAMS_PORT_ELEMENT_WEB="${AGENTTEAMS_E2E_PORT_ELEMENT:-$(free_port)}"
export AGENTTEAMS_PORT_MANAGER_CONSOLE="${AGENTTEAMS_E2E_PORT_MANAGER:-$(free_port)}"

snapshot() {
  docker ps -a --format '{{.Names}}' | grep -E '^agentteams-(controller|worker-)' || true
  docker network ls --format '{{.Name}}' | grep -x 'agentteams-net' || true
  docker volume ls -q | grep -x 'agentteams-data' || true
}

before="$(snapshot)"
cleanup() {
  set +e
  bash "$INSTALLER" uninstall >/dev/null 2>&1 || true
  docker ps -a --format '{{.Names}}' | grep "^${NS}-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker network ls --format '{{.Name}}' | grep "^${NS}-" | xargs -r docker network rm >/dev/null 2>&1 || true
  docker volume ls -q | grep "^${NS}-" | xargs -r docker volume rm >/dev/null 2>&1 || true
  rm -f "$ENV_FILE"
  rm -rf "$WORKSPACE" "$E2E_HOME"
}
trap 'if [[ "${AGENTTEAMS_E2E_KEEP:-}" != "1" ]]; then cleanup; fi' EXIT

bash "$INSTALLER"

docker inspect "${NS}-controller" >/dev/null
# The default names must not have been touched by this namespaced install.
after="$(snapshot)"
if [[ "$before" != "$after" ]]; then
  echo "default docker resources changed unexpectedly" >&2
  diff <(printf '%s
' "$before") <(printf '%s
' "$after") >&2 || true
  exit 1
fi

echo "disposable install ok: $NS"