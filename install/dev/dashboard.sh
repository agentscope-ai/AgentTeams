#!/usr/bin/env bash
# Match the website installer's entry selection. Never source the credentials file.
set -euo pipefail
action=$1
prefix=${AGENTTEAMS_RESOURCE_PREFIX:-agentteams-}
file=${AGENTTEAMS_ENV_FILE:-$HOME/${prefix}manager.env}
saved() {
    if [[ -f "$file" ]]; then
        sed -n "s/^$1=//p" "$file" | tr -d '\r' | tail -1
    fi
}
fail() { echo "Dashboard: $*" >&2; exit 1; }
saved_prefix=$(saved AGENTTEAMS_RESOURCE_PREFIX)
prefix=${AGENTTEAMS_RESOURCE_PREFIX:-${saved_prefix:-agentteams-}}
[[ -z "$saved_prefix" || "$saved_prefix" == "$prefix" ]] || fail "prefix conflicts with $file"
[[ "$prefix" =~ ^[a-zA-Z0-9][a-zA-Z0-9_-]*$ ]] || fail "invalid resource prefix"
if [[ "$action" == uninstall-dashboard ]]; then
    if docker container inspect "${prefix}dashboard" >/dev/null 2>&1; then
        docker stop "${prefix}dashboard"
        docker rm "${prefix}dashboard"
    else
        echo "No ${prefix}dashboard container found"
    fi
    exit 0
fi
saved_mode=$(saved AGENTTEAMS_UNIFIED_ENTRY)
# Installs predating unified entry used a separate port.
if [[ -f "$file" && -z "$saved_mode" ]]; then
    case "$(saved AGENTTEAMS_UNIFIED_ENTRY_ENABLED)" in
        1|true) saved_mode=1 ;;
        *) saved_mode=0 ;;
    esac
fi
mode=${AGENTTEAMS_UNIFIED_ENTRY:-${saved_mode:-1}}
case "$mode" in
    1) base=/dashboard ;;
    0) base='' ;;
    *) fail "AGENTTEAMS_UNIFIED_ENTRY must be 0 or 1" ;;
esac
if [[ "$action" != build-dashboard && -n "$saved_mode" && "$mode" != "$saved_mode" ]]; then
    fail "entry mode conflicts with $file; change the Controller configuration first"
fi
version=${DASHBOARD_VERSION:?}
image=${DASHBOARD_IMAGE:-$REGISTRY/$REPO/agentteams-dashboard:$version}
port=${AGENTTEAMS_PORT_DASHBOARD:-$(saved AGENTTEAMS_PORT_DASHBOARD)}
gateway=${AGENTTEAMS_PORT_GATEWAY:-$(saved AGENTTEAMS_PORT_GATEWAY)}
entry=${AGENTTEAMS_ENTRY_EXTERNAL_URL:-$(saved AGENTTEAMS_ENTRY_EXTERNAL_URL)}
entry=${entry:-http://127.0.0.1:${gateway:-18080}}
if [[ "$mode" == 0 ]]; then entry=http://127.0.0.1:${port:-13000}; fi
url=${entry%/}$base/
check_image() {
    local label
    label=$(docker image inspect --format '{{index .Config.Labels "io.agentteams.dashboard-base-path"}}' "$1") || fail "cannot inspect $1"
    [[ "$label" == "$base" ]] || fail "$image has base path '$label', expected '$base' for $url. Run make build-dashboard with the matching instance configuration."
}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
case "$action" in
    build-dashboard|update-dashboard)
        [[ -f "$DASHBOARD_CONTEXT/Dockerfile" ]] || fail "missing $DASHBOARD_CONTEXT/Dockerfile"
        docker build --build-arg "NEXT_PUBLIC_BASE_PATH=$base" --build-arg "DASHBOARD_BUILD_ID=$version" --iidfile "$tmp/id" "$DASHBOARD_CONTEXT"
        id=$(cat "$tmp/id")
        check_image "$id"
        docker tag "$id" "$image"
        echo "Built $image for $url"
        if [[ "$action" == build-dashboard ]]; then exit 0; fi ;;
    install-dashboard|wait-dashboard-ready) ;;
    *) fail "unknown action $action" ;;
esac
if [[ "$action" != wait-dashboard-ready ]]; then
    [[ $(docker inspect --format '{{.State.Running}}' "${prefix}controller") == true ]] || fail "${prefix}controller is not running"
    docker image inspect "$image" >/dev/null 2>&1 || docker pull "$image"
    check_image "$image"
    # Let the installer check the running Controller before it replaces any container.
    curl -fsSL https://agentteams.cloud/install.sh -o "$tmp/install.sh"
    AGENTTEAMS_NON_INTERACTIVE=1 AGENTTEAMS_DASHBOARD=1 AGENTTEAMS_ENV_FILE="$file" \
        AGENTTEAMS_DASHBOARD_IMAGE="$image" AGENTTEAMS_DASHBOARD_VERSION="$version" \
        AGENTTEAMS_RESOURCE_PREFIX="$prefix" AGENTTEAMS_UNIFIED_ENTRY="$mode" \
        AGENTTEAMS_PORT_DASHBOARD="${port:-13000}" bash "$tmp/install.sh" dashboard
fi
get() {
    local status
    status=$(curl -fsS --max-time 5 --write-out '%{http_code}' "$1" -o "$2") && [[ "$status" == 200 ]]
}
ready() {
    local asset
    get "$url" "$tmp/page" || return 1
    asset=$(grep -Eo "(\"|')$base/_next/static/[^\"'<> ]+\.js" "$tmp/page" | sed -n '1s/^.//p') || return 1
    [[ -n "$asset" ]] &&
        get "${entry%/}$asset" /dev/null &&
        get "${url}api/agentteams/healthz/" /dev/null
}
for ((i=0; i<30; i++)); do
    if ready; then echo "Dashboard ready at $url"; exit 0; fi
    sleep 2
done
fail "page, JavaScript asset or Controller health check failed at $url"
