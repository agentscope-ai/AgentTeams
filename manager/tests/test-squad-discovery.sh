#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../.."
for skill in plugins/teamharness/skills/manager/resource-management/SKILL.md manager/agent/skills/worker-management/SKILL.md; do
    for entry in https://agentteams.cloud/skills/squads.json debate-squad development-squad 'skills/<id>/manifest.json' 'agt get humans' 'agt skill publish'; do
        grep -Fq "$entry" "$skill"
    done
done

scripts=manager/agent/skills/agentteams-find-worker/scripts
unset AGENTTEAMS_NACOS_REGISTRY_URI
expect_unconfigured() {
    local msg
    if msg=$(bash "$@" 2>&1); then
        echo "Unexpected Worker lookup without a registry" >&2
        exit 1
    fi
    grep -q AGENTTEAMS_NACOS_REGISTRY_URI <<<"$msg"
}
expect_unconfigured "$scripts/agentteams-find-worker.sh" --query debate
expect_unconfigured "$scripts/install-worker-template.sh" --worker-name demo --template example --dry-run
install() {
    bash "$scripts/install-worker-template.sh" --worker-name demo --dry-run "$@" 2>&1
}
uri=nacos://registry.example.com:8848/private/example
install --package-uri "$uri" | grep -F "$uri"
AGENTTEAMS_NACOS_REGISTRY_URI=nacos://registry.example.com:8848/private install --template example | grep -F "$uri"
