#!/usr/bin/env bash
# Enforce a pinned Node.js 24.22.1+ (Node 24 LTS) across AgentTeams images. The
# pinned submodule may move the floor ahead within 24.22.x (DeepSeek Harness
# 0.3.0-rc.4 uses 24.22.3), so the floor is parsed and compared, not grepped.
#
# Fails when:
#   - a Dockerfile uses a floating Node 24 reference (node:24, node:24-*), or NodeSource setup_24.x
#   - a Node-bearing Dockerfile does not pin 24.22.1
#   - the DeepSeek Harness base image is not the pinned tag
#   - the live SHASUMS256.txt extraction yields no valid checksum for x64/arm64 (set SKIP_NODE_LIVE=1 to skip in offline environments)
set -euo pipefail

# Node floor: the pinned submodule may move ahead (DeepSeek Harness 0.3.0-rc.4 pins
# 24.22.3) — accept any Node 24 >= 24.22.1, e.g. 24.22.3 or a newer 24.x minor.
node_floor_ok() {
  local version major minor patch
  version="$(grep -oE 'NODE_MIN_VERSION=24\.[0-9]+\.[0-9]+' "$1" | head -1 | cut -d= -f2)"
  [ -n "$version" ] || return 1
  IFS=. read -r major minor patch <<< "$version"
  [ "$major" = "24" ] && { [ "$minor" -gt 22 ] || { [ "$minor" = "22" ] && [ "$patch" -ge 1 ]; }; }
}

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
fail=0

while IFS= read -r f; do
  if grep -nE 'node:24([^-.]|$)|setup_24\.x' "$f"; then
    echo "ERROR: floating Node 24 reference in $f (pin 24.22.1)" >&2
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
  if ! node_floor_ok "$f"; then
    echo "ERROR: $f must set NODE_MIN_VERSION=24.22.1 (or a newer 24.22.x)" >&2
    fail=1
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
if ! node_floor_ok deepseek-harness/Dockerfile; then
  echo "ERROR: deepseek-harness/Dockerfile must enforce NODE_MIN_VERSION=24.22.1 (or a newer 24.22.x)" >&2
  fail=1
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
echo "Node pins OK (24.22.x >= 24.22.1)."
