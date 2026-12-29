#!/usr/bin/env bash
# Exercise the public Make targets without downloading an installer or running containers.
set -euo pipefail
cd "$(dirname "$0")/../../.."
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
export HOME="$d" PATH="$d:$PATH" LOG="$d/calls" DASHBOARD_CONTEXT="$d/web source"
unset AGENTTEAMS_ENV_FILE AGENTTEAMS_UNIFIED_ENTRY DASHBOARD_IMAGE AGENTTEAMS_RESOURCE_PREFIX
mkdir "$DASHBOARD_CONTEXT"
touch "$DASHBOARD_CONTEXT/Dockerfile"
cat >"$d/docker" <<'SH'
#!/usr/bin/env bash
echo "$*" >>"$LOG"
case "$1 $2" in
    "build --build-arg") while [[ $# -gt 0 && "$1" != --iidfile ]]; do shift; done; echo sha256:test > "$2" ;;
    "container inspect"|"stop qa-dashboard"|"rm qa-dashboard") ;;
    "image inspect") echo "${LABEL-/dashboard}" ;;
    "inspect --format") echo true ;;
    "tag "*) ;;
    *) exit 1 ;;
esac
SH
cat >"$d/curl" <<'SH'
#!/usr/bin/env bash
echo "$*" >>"$LOG"
out=${!#}
case "$*" in
    *install.sh*) echo 'echo "install $AGENTTEAMS_DASHBOARD_IMAGE $AGENTTEAMS_UNIFIED_ENTRY" >>"$LOG"' >"$out" ;;
    *static*) [[ "${FAIL:-}" != asset ]] || exit 1 ;;
    *healthz*) [[ "${FAIL:-}" != api ]] || exit 1 ;;
    *) echo "<script src=\"${ASSET_BASE-/dashboard}/_next/static/app.js\"></script>" >"$out" ;;
esac
echo "${STATUS:-200}"
SH
printf '#!/bin/sh\nexit 1\n' >"$d/sleep"
chmod +x "$d"/{docker,curl,sleep}
reject() {
    : >"$LOG"
    if "$@" >/dev/null 2>&1; then echo "unexpected success: $*" >&2; exit 1; fi
    ! grep -Eq '^(rm |stop |install )' "$LOG" || exit 1
}
make build-dashboard DASHBOARD_VERSION=test
grep -F 'NEXT_PUBLIC_BASE_PATH=/dashboard' "$LOG"
grep -F 'agentteams-dashboard:test' "$LOG"
export AGENTTEAMS_RESOURCE_PREFIX=qa-
printf 'AGENTTEAMS_UNIFIED_ENTRY=0\nAGENTTEAMS_PORT_DASHBOARD=13333\n' >"$d/qa-manager.env"
LABEL='' ASSET_BASE='' make update-dashboard DASHBOARD_IMAGE=local:web
grep -F 'install local:web 0' "$LOG"
grep -F '127.0.0.1:13333/_next/static/app.js' "$LOG"
grep -F '127.0.0.1:13333/api/agentteams/healthz/' "$LOG"
reject make install-dashboard
reject env AGENTTEAMS_UNIFIED_ENTRY=1 make update-dashboard
export AGENTTEAMS_ENV_FILE="$d/other.env"
printf 'AGENTTEAMS_RESOURCE_PREFIX=qa-\nAGENTTEAMS_UNIFIED_ENTRY=1\nAGENTTEAMS_PORT_GATEWAY=18881\n' >"$AGENTTEAMS_ENV_FILE"
make update-dashboard DASHBOARD_IMAGE=local:embedded
grep -F 'install local:embedded 1' "$LOG"
grep -F '127.0.0.1:18881/dashboard/_next/static/app.js' "$LOG"
grep -F '127.0.0.1:18881/dashboard/api/agentteams/healthz/' "$LOG"
reject env LABEL='' make update-dashboard
if grep -q '^tag ' "$LOG"; then exit 1; fi
reject env AGENTTEAMS_UNIFIED_ENTRY=invalid make build-dashboard
reject env ASSET_BASE='' make wait-dashboard-ready
reject env FAIL=asset make wait-dashboard-ready
reject env FAIL=api make wait-dashboard-ready
reject env STATUS=302 make wait-dashboard-ready
make uninstall-dashboard
grep -Fx 'rm qa-dashboard' "$LOG"
echo "Dashboard entry checks passed"
