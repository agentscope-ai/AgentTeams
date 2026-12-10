#!/usr/bin/env bash
# Run on an AppArmor-enforcing Linux engine after loading the packaged profile.
set -eu
engine=${1:?usage: test-codex-apparmor.sh docker-or-podman codex-image}
image=${2:?missing Codex image}
"$engine" run --rm --network none --security-opt seccomp=unconfined \
    --security-opt apparmor=agentteams-bwrap --entrypoint sh "$image" -ec '
    test "$(cat /proc/self/attr/current)" = "agentteams-bwrap (enforce)"
    mkdir -p /var/tmp/codex-smoke
    cd /var/tmp/codex-smoke
    codex sandbox -- /bin/true
    codex sandbox -- agt --help >/dev/null
    workload=$(codex sandbox -- cat /proc/self/attr/current)
    case "$workload" in
        "agentteams-bwrap//&agentteams-bwrap//setup (enforce)"|"agentteams-bwrap//setup//&agentteams-bwrap (enforce)") ;;
        *) echo "unexpected workload profile: $workload" >&2; exit 1 ;;
    esac
    codex sandbox -c '\''sandbox_mode="workspace-write"'\'' -- sh -ec '\''
        echo ok > allowed
        test "$(cat allowed)" = ok
        if touch /etc/agentteams-sandbox-probe; then exit 1; fi
    '\''
    test ! -e /etc/agentteams-sandbox-probe
'
