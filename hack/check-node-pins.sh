#!/usr/bin/env bash
# Enforce a pinned Node.js LTS floor across AgentTeams images. The floor is the fixed
# version of the latest security releases (Node.js 2026-12-09: 24.24.0 / 26.15.0; 26.15.1
# also carries the 2026-12-17 critical JSON.parse fix, CVE-2026-143945). Any version at or
# after the floor for its line is accepted, so newer patches keep passing; the pin itself
# is still required (builds resolve the latest LTS and verify its SHA-256).
#
# Fails when:
#   - a Dockerfile uses a floating Node 24 reference (node:24, node:24-*), or NodeSource setup_24.x
#   - a Node-bearing Dockerfile pins a floor below the current security floor for its line
#   - the DeepSeek Harness base image is not the pinned tag
#   - the live SHASUMS256.txt extraction yields no valid checksum for x64/arm64 (set SKIP_NODE_LIVE=1 to skip in offline environments
set -euo pipefail

# Floors = fixed versions of the latest security releases for the two LTS lines.
NODE_FLOOR_24=24.24.0
NODE_FLOOR_26=26.15.1
# Pinned harness submodules (qwenpaw / hermes / deepseek-harness) still declare their own
# older security floors; their images resolve the latest Node LTS at build time. Accept
# the floor they pin and warn while it is behind the current line floor (bump upstream).
NODE_SUBMODULE_MIN_24=24.22.1
NODE_SUBMODULE_MIN_DSH_24=24.22.3

node_version_ge() { [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n1)" = "$2" ]; }

# Major a Dockerfile pins: guard `required_major="N"` / `requiredMajor=N`, else `FROM node:N`.
node_major_of() {
  local major
  major="$(grep -oE 'required_major="?[0-9]+' "$1" | head -1 | grep -oE '[0-9]+')"
  [ -n "$major" ] || major="$(grep -oE 'requiredMajor=[0-9]+' "$1" | head -1 | cut -d= -f2)"
  [ -n "$major" ] || major="$(grep -oE '^FROM node:[0-9]+' "$1" | head -1 | cut -d: -f2)"
  printf '%s' "$major"
}

# node_floor_ok FILE [LENIENT_FLOOR] — the declared NODE_MIN_VERSION must be at or after the
# floor for its line (or the lenient floor for a pinned submodule) and match the major.
node_floor_ok() {
  local file="$1" lenient="${2:-}" major ver floor
  major="$(node_major_of "$file")"
  ver="$(grep -oE 'NODE_MIN_VERSION=[0-9]+\.[0-9]+\.[0-9]+' "$file" | head -1 | cut -d= -f2)"
  [ -n "$ver" ] || return 1
  case "$major" in
    24) floor="$NODE_FLOOR_24" ;;
    26) floor="$NODE_FLOOR_26" ;;
    *) return 1 ;;
  esac
  [ -n "$lenient" ] && floor="$lenient"
  [ "${ver%%.*}" = "$major" ] || return 1
  node_version_ge "$ver" "$floor"
}

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
fail=0

while IFS= read -r f; do
  if grep -nE 'node:24([^-.]|$)|setup_24\.x' "$f"; then
    echo "ERROR: floating Node 24 reference in $f (pin the latest Node 24 LTS; current floor ${NODE_FLOOR_24})" >&2
    fail=1
  fi
done < <(git ls-files '*Dockerfile*' 'hack/mirror-images.sh')

# Manager is a compatibility tag for the shared QwenPaw image; verify the
# alias still points there, then check the actual Node installation below.
if ! grep -q '^FROM ${QWENPAW_HARNESS_IMAGE}$' manager/Dockerfile.qwenpaw || \
   ! grep -q '^build-manager-qwenpaw: build-qwenpaw-worker ' Makefile; then
  echo "ERROR: QwenPaw Manager must reuse the shared QwenPaw Harness" >&2
  fail=1
fi

for f in openclaw-base/Dockerfile qwenpaw/Dockerfile hermes/Dockerfile; do
  case "$f" in
    qwenpaw/Dockerfile|hermes/Dockerfile) lenient="$NODE_SUBMODULE_MIN_24" ;;
    *) lenient="" ;;
  esac
  if ! node_floor_ok "$f" "$lenient"; then
    echo "ERROR: $f must set NODE_MIN_VERSION>=${NODE_FLOOR_24} (Node 24 LTS security floor)" >&2
    fail=1
  elif [ -n "$lenient" ] && ! node_floor_ok "$f"; then
    echo "WARN: $f floor is behind the current Node 24 security floor ${NODE_FLOOR_24} (pinned submodule; bump upstream)" >&2
  fi
  if ! grep -q 'nodejs.org/dist/index.json' "$f"; then
    echo "ERROR: $f must resolve Node 24 LTS from nodejs.org dist index" >&2
    fail=1
  fi
  if ! grep -q 'required_major="24"' "$f"; then
    echo "ERROR: $f must validate the Node 24 major (required_major=24)" >&2
    fail=1
  fi
  if ! grep -q 'major.*required_major' "$f"; then
    echo "ERROR: $f must reject a non-24 resolved/explicit major" >&2
    fail=1
  fi
done

if ! grep -q 'FROM node:24-bookworm-slim' deepseek-harness/Dockerfile; then
  echo "ERROR: deepseek-harness/Dockerfile must use node:24-bookworm-slim" >&2
  fail=1
fi
if ! node_floor_ok deepseek-harness/Dockerfile "$NODE_SUBMODULE_MIN_DSH_24"; then
  echo "ERROR: deepseek-harness/Dockerfile must enforce NODE_MIN_VERSION>=${NODE_SUBMODULE_MIN_DSH_24} (pinned submodule) / ${NODE_FLOOR_24} (current Node 24 security floor)" >&2
  fail=1
elif ! node_floor_ok deepseek-harness/Dockerfile; then
  echo "WARN: deepseek-harness/Dockerfile floor is behind the current Node 24 security floor ${NODE_FLOOR_24} (pinned submodule; bump upstream)" >&2
fi
if ! grep -q 'requiredMajor=24' deepseek-harness/Dockerfile; then
  echo "ERROR: deepseek-harness/Dockerfile must reject a non-24 major" >&2
  fail=1
fi

if ! grep -q 'node:24-bookworm-slim' hack/mirror-images.sh; then
  echo "ERROR: hack/mirror-images.sh must mirror node:24-bookworm-slim" >&2
  fail=1
fi

# Live extraction check: resolve the version and pull the tarball checksum
# from the official SHASUMS256.txt exactly as the Dockerfiles do. The text
# checks above cannot catch an extraction that fails at build time.
if [ "${SKIP_NODE_LIVE:-0}" != "1" ]; then
  live_ver="$(curl -fsSL https://nodejs.org/dist/index.json | jq -r '[.[] | select(.lts != false) | select(.version | startswith("v24."))][0].version' | sed 's/^v//')"
  if [ -z "$live_ver" ]; then
    echo "ERROR: could not resolve latest Node 24 LTS from dist index" >&2
    fail=1
  else
    for node_arch in x64 arm64; do
      tarball="node-v${live_ver}-linux-${node_arch}.tar.xz"
      sha="$(curl -fsSL "https://nodejs.org/dist/v${live_ver}/SHASUMS256.txt" | awk -v f="$tarball" '$2 == f {print $1}')"
      if printf '%s' "$sha" | grep -qE '^[0-9a-f]{64}$'; then
        echo "OK: $tarball sha256=$sha"
      else
        echo "ERROR: no valid SHASUMS256.txt entry for $tarball" >&2
        fail=1
      fi
    done
    # Missing-entry failure path: an unknown filename must extract to empty.
    bogus="node-v${live_ver}-linux-sparc64.tar.xz"
    if [ -n "$(curl -fsSL "https://nodejs.org/dist/v${live_ver}/SHASUMS256.txt" | awk -v f="$bogus" '$2 == f {print $1}')" ]; then
      echo "ERROR: checksum extraction is not exact-filename (matched $bogus)" >&2
      fail=1
    fi
  fi
fi

if [ "$fail" -ne 0 ]; then
  echo "Node pin check failed." >&2
  exit 1
fi
echo "Node pins OK (Node 24 >= ${NODE_FLOOR_24}, Node 26 >= ${NODE_FLOOR_26}; pinned-submodule floors accepted with a warning)."
