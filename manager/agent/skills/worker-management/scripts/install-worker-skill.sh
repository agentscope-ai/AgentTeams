#!/bin/bash
# Keep older image build contexts working while using the same installer.
set -euo pipefail
args=()
while (( $# )); do
    case "$1" in
        --worker|--archive)
            if (( $# < 2 )); then echo "Missing value for $1" >&2; exit 2; fi
            if [[ "$1" == --archive ]]; then args+=("--file=$2"); else args+=("--worker=$2"); fi
            shift 2 ;;
        --replace|--no-notify) args+=("$1"); shift ;;
        *) echo "Unknown option: $1" >&2; exit 2 ;;
    esac
done
exec agt skill install "${args[@]}"
