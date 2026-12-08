#!/bin/bash
# start-tuwunel.sh - Start Tuwunel Matrix Homeserver
# NOTE: Tuwunel is a conduwuit fork. Environment variables use CONDUWUIT_ prefix.

mkdir -p /data/tuwunel

export CONDUWUIT_SERVER_NAME="${AGENTTEAMS_MATRIX_DOMAIN:-matrix-local.agentteams.io:8080}"
export CONDUWUIT_DATABASE_PATH="/data/tuwunel"
export CONDUWUIT_ADDRESS="0.0.0.0"
export CONDUWUIT_PORT=6167
# An empty CONDUWUIT_REGISTRATION_TOKEN is rejected by tuwunel's config
# check (registration.token must not be empty). Only advertise registration
# when the installer actually supplied a token; otherwise keep the homeserver
# private instead of failing to boot.
registration_token="${AGENTTEAMS_REGISTRATION_TOKEN:-${AGENTTEAMS_MATRIX_REGISTRATION_TOKEN:-}}"
if [ -n "$registration_token" ]; then
    export CONDUWUIT_ALLOW_REGISTRATION=true
    export CONDUWUIT_REGISTRATION_TOKEN="$registration_token"
else
    export CONDUWUIT_ALLOW_REGISTRATION=false
    unset CONDUWUIT_REGISTRATION_TOKEN
    echo "registration token not set: starting tuwunel with open registration disabled" >&2
fi
export CONDUWUIT_ALLOW_LEGACY_MEDIA=true
export CONDUWUIT_ALLOW_UNSTABLE_ROOM_VERSIONS=true
export CONDUWUIT_DATABASE__POOL__AFFINITY="${CONDUWUIT_DATABASE__POOL__AFFINITY:-false}"
export CONDUWUIT_DATABASE__POOL__WORKERS="${CONDUWUIT_DATABASE__POOL__WORKERS:-16}"
export CONDUWUIT_DATABASE__POOL__MAX_WORKERS="${CONDUWUIT_DATABASE__POOL__MAX_WORKERS:-32}"
# Keep existing AgentTeams creator power-level overrides valid on Tuwunel 2.x.
export CONDUWUIT_DEFAULT_ROOM_VERSION="${CONDUWUIT_DEFAULT_ROOM_VERSION:-\"10\"}"
# Disable Tuwunel's default new-user displayname suffix ("💕") so Matrix
# profiles match the AgentTeams worker/human/manager names exactly.
export CONDUWUIT_NEW_USER_DISPLAYNAME_SUFFIX="${CONDUWUIT_NEW_USER_DISPLAYNAME_SUFFIX:-}"
# Increase default cache capacity to prevent RocksDB thrashing (tuwunel#123)
export CONDUWUIT_CACHE_CAPACITY_MODIFIER="${CONDUWUIT_CACHE_CAPACITY_MODIFIER:-2.0}"

# Agent lifecycle cleanup: collapse rooms once their last local member
# leaves and force a /forget on leave so a recreated same-named
# worker/manager/human starts from a clean room state. See
# agentteams-controller LeaveAll*Rooms / DeleteRoom flows.
export CONDUWUIT_DELETE_ROOMS_AFTER_LEAVE="${CONDUWUIT_DELETE_ROOMS_AFTER_LEAVE:-true}"
export CONDUWUIT_FORGET_FORCED_UPON_LEAVE="${CONDUWUIT_FORGET_FORCED_UPON_LEAVE:-true}"

# User creation is handled by start-manager-agent.sh via Registration API
# (single-step registration, no UIAA flow needed)

if [ -f /data/tuwunel.toml ] && [ -z "${TUWUNEL_CONFIG:-}${CONDUWUIT_CONFIG:-}${CONDUIT_CONFIG:-}" ]; then
    export TUWUNEL_CONFIG=/data/tuwunel.toml
fi

exec tuwunel
