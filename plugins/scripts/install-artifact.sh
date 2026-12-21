#!/usr/bin/env bash
set -euo pipefail

# Verify a release artifact and install it into the local QwenPaw runtime.
#
# Usage: install-artifact.sh --artifact FILE (--sha256 HEX | --manifest FILE | --sha256sums FILE)
#                            [--dry-run]
#
# The checksum is read from the release metadata; a mismatch stops before
# anything is installed. Zip artifacts are unpacked first because the QwenPaw
# installer expects a plugin directory (the nested QwenPaw archive has
# plugin.json under one top-level directory). Installation is delegated to
# `qwenpaw plugin install --force`, which hot-loads when QwenPaw is running.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ARTIFACT=""
SHA256=""
MANIFEST=""
SUMS=""
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: install-artifact.sh --artifact FILE (--sha256 HEX | --manifest FILE | --sha256sums FILE) [--dry-run]
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --artifact) ARTIFACT="${2:?--artifact requires a value}"; shift 2 ;;
    --sha256) SHA256="${2:?--sha256 requires a value}"; shift 2 ;;
    --manifest) MANIFEST="${2:?--manifest requires a value}"; shift 2 ;;
    --sha256sums) SUMS="${2:?--sha256sums requires a value}"; shift 2 ;;
    --dry-run) DRY_RUN=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

[ -n "$ARTIFACT" ] || { echo "ERROR: --artifact is required" >&2; exit 2; }
[ -f "$ARTIFACT" ] || { echo "ERROR: artifact not found: $ARTIFACT" >&2; exit 1; }

verify_args=(--artifact "$ARTIFACT")
[ -n "$SHA256" ] && verify_args+=(--sha256 "$SHA256")
[ -n "$MANIFEST" ] && verify_args+=(--manifest "$MANIFEST")
[ -n "$SUMS" ] && verify_args+=(--sha256sums "$SUMS")
bash "${SCRIPT_DIR}/verify-artifact.sh" "${verify_args[@]}"

if [ "$DRY_RUN" -eq 1 ]; then
  echo "dry-run: qwenpaw plugin install --force $ARTIFACT"
  exit 0
fi

if ! command -v qwenpaw >/dev/null 2>&1; then
  echo "ERROR: qwenpaw command not found" >&2
  exit 1
fi

install_source="$ARTIFACT"
tmp_dir=""
cleanup() {
  if [ -n "$tmp_dir" ]; then
    rm -rf "$tmp_dir"
  fi
}
trap cleanup EXIT

case "$ARTIFACT" in
  *.zip)
    command -v python3 >/dev/null 2>&1 || { echo "ERROR: python3 is required to extract a zip artifact" >&2; exit 1; }
    tmp_dir="$(mktemp -d)"
    install_source="$(python3 - "$ARTIFACT" "$tmp_dir" <<"PY"
import sys
import zipfile
from pathlib import Path

archive = Path(sys.argv[1])
target = Path(sys.argv[2])
with zipfile.ZipFile(archive) as zf:
    zf.extractall(target)

root = target
if (root / "plugin.json").is_file():
    print(root)
elif len([p for p in root.iterdir() if p.is_dir()]) == 1:
    candidate = next(p for p in root.iterdir() if p.is_dir())
    if not (candidate / "plugin.json").is_file():
        raise SystemExit("ERROR: plugin.json not found in the zip top-level directory")
    print(candidate)
else:
    raise SystemExit("ERROR: zip must contain exactly one plugin directory or plugin.json at root")
PY
    )"
    ;;
  *.tar.gz|*.tgz)
    echo "ERROR: local tarball install is not supported by the QwenPaw CLI; use the qwenpaw zip" >&2
    exit 1
    ;;
esac

qwenpaw plugin install --force "$install_source"
echo "ok: installed $ARTIFACT"
