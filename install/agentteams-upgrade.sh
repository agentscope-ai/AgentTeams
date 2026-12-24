#!/usr/bin/env bash
# ============================================================================
# agentteams-upgrade.sh — safe, layered AgentTeams upgrade (P1)
#
# P1 scope: preflight / plan / backup / controller / status / --dry-run.
# Explicit legacy data migration: migrate (never runs as part of an upgrade).
# Workers, manager, dashboard and memory are P2/P3.
#
# Safety:
#   - preflight is read-only and emits JSON;
#   - backup stops the controller for a cold kine copy, then restarts it;
#     the copy runs only once the controller is verified stopped, and a failed
#     stop, restart or post-backup health gate exits nonzero and records
#     status: failed;
#   - controller renames the old container, runs the new image with the old
#     ports/mounts/network/restart policy, health-gates it, and keeps the old
#     container for rollback;
#   - --dry-run prints every command without mutating;
#   - --yes is required for backup/controller; without it only the plan prints.
#   - migrate is an explicit, opt-in command: it reads only container env/DSNs,
#     defaults to read-only preflight + dry-run, never prints env values, and
#     requires --apply --yes --maintenance-ack --backup-ack --backup-path for
#     add-only writes. It does not create backups or run legacy-corpus-merge.
#
# Exit codes: 0 ok / 2 usage / 3 gate fail / 4 rollback failed.
# ============================================================================
set -u

EXIT_OK=0
EXIT_USAGE=2
EXIT_GATE=3
EXIT_ROLLBACK=4

PROG="$(basename "$0")"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"

ENV_FILE="${AGENTTEAMS_ENV_FILE:-$HOME/agentteams-manager.env}"
BACKUP_DIR=""
STATE_FILE=""
TARGET=""
CONTROLLER_IMAGE=""
DRY_RUN=0
YES=0
JSON=0
TIMEOUT=300
LOG_FILE=""
DOCKER_CMD=""
CONTROLLER_NAME="agentteams-controller"
OLD_NAME=""
ENV_FROM_CONTAINER=0
ALLOW_ENV_DRIFT=0
KEEP_FAILED=0
ALLOW_GATEWAY_DOWN=0
PREPARE_ONLY=0
ALLOW_STORAGE_SPLIT=0
HIGRESS_BACKFILL_DIR=""
EFFECTIVE_ENV_FILE=""
ENV_SOURCE="file"
OLD_IMAGE=""

# Explicit migration mode (command: migrate). None of these affect the normal
# upgrade commands.
MIGRATE_APPLY=0
MIGRATE_REPORT_DIR=""
MIGRATE_STATE_FILE=""
MIGRATE_SERVICE_CONTAINER="agentteams-service"
MIGRATE_SKIP_ROOMS=0
MIGRATE_CREATE_ROOMS=0
MIGRATE_OWNER_MAP=""
MIGRATE_OWNER_MAP_SHA=""
MIGRATE_EXCLUDE_PROJECTS=""
MIGRATE_ACCEPT_NEEDS_OWNER=0
MIGRATE_ALLOW_CUTOVER=0
MIGRATE_BACKUP_ACK=0
MIGRATE_BACKUP_PATH=""
MIGRATE_MAINTENANCE_ACK=0
MIGRATE_RUN_ID=""
MIGRATE_ATTEMPT=1
MIGRATE_INPUT_FINGERPRINT=""
MIGRATE_STARTED_AT=""
MIGRATE_FIRST_STARTED_AT=""
MIGRATE_UPDATED_AT=""
MIGRATE_STATUS="pending"
MIGRATE_PHASE="init"
MIGRATE_DETAIL=""
MIGRATE_MODE="dry-run"
MIGRATE_SERVICE_IMAGE=""
MIGRATE_SERVICE_IMAGE_ID=""
MIGRATE_CONTROLLER_IMAGE=""
MIGRATE_SERVICE_RUNNING="false"
MIGRATE_CONTROLLER_RUNNING="false"
MIGRATE_BIN_ROOM="false"
MIGRATE_BIN_ACL="false"
MIGRATE_BIN_LEGACY="false"
MIGRATE_BIN_IMPORT="false"
MIGRATE_ENV_WORK="false"
MIGRATE_ENV_RES="false"
MIGRATE_ENV_MATRIX_URL="false"
MIGRATE_ENV_MATRIX_TOKEN="false"
MIGRATE_CUTOVER="false"
MIGRATE_CONTROLLER_URL_HOST=""
MIGRATE_SERVICE_URL_HOST=""
MIGRATE_PREFLIGHT_STATUS="pending"
MIGRATE_PREFLIGHT_REPORT=""
MIGRATE_PREFLIGHT_SHA=""
MIGRATE_ROOM_DRYRUN_STATUS="pending"
MIGRATE_ROOM_DRYRUN_REPORT=""
MIGRATE_ROOM_DRYRUN_SHA=""
MIGRATE_ROOM_APPLY_STATUS="pending"
MIGRATE_ROOM_APPLY_REPORT=""
MIGRATE_ROOM_APPLY_SHA=""
MIGRATE_ACL_DRYRUN_STATUS="pending"
MIGRATE_ACL_DRYRUN_REPORT=""
MIGRATE_ACL_DRYRUN_SHA=""
MIGRATE_ACL_APPLY_STATUS="pending"
MIGRATE_ACL_APPLY_REPORT=""
MIGRATE_ACL_APPLY_SHA=""
MIGRATE_ROOM_DRYRUN_PROJECTS=0
MIGRATE_ROOM_DRYRUN_TASKS=0
MIGRATE_ROOM_DRYRUN_BINDINGS=0
MIGRATE_ROOM_DRYRUN_ORPHANS=0
MIGRATE_ROOM_DRYRUN_ACTIONS=0
MIGRATE_ROOM_APPLY_CREATED=0
MIGRATE_ACL_DRYRUN_PROJECTS=0
MIGRATE_ACL_DRYRUN_ACTIONS=0
MIGRATE_ACL_DRYRUN_NEEDS_OWNER=0
MIGRATE_ACL_DRYRUN_NEEDS_TEAM=0
MIGRATE_ACL_APPLY_NEEDS_OWNER=0
MIGRATE_ACL_APPLY_NEEDS_TEAM=0
MIGRATE_OWNER_MAP_CONTAINER=""
MIGRATE_TOOL_STDIN_FILE=""
MIGRATE_CONTAINER_TMP=""

WARN_LIST=()
ERR_LIST=()

# ---------------------------------------------------------------------------
# Output helpers
# ---------------------------------------------------------------------------
log() {
    local msg="[$(date -u +%Y-%m-%dT%H:%M:%SZ)] $*"
    if [ "${JSON}" = "1" ]; then
        printf '%s\n' "$msg" >&2
    else
        printf '%s\n' "$msg"
    fi
    if [ -n "${LOG_FILE}" ] && [ -d "$(dirname "${LOG_FILE}")" ]; then
        printf '%s\n' "$msg" >> "${LOG_FILE}" 2>/dev/null || true
    fi
}

warn() {
    WARN_LIST+=("$*")
    log "WARN: $*"
}

err() {
    ERR_LIST+=("$*")
    log "ERROR: $*"
}

die() {
    log "ERROR: $*"
    exit "${2:-$EXIT_GATE}"
}

json_escape() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' | tr '\n\r' '  '
}

json_list() {
    local first=1 item
    printf '['
    for item in "$@"; do
        [ "$first" = "1" ] || printf ','
        first=0
        printf '"%s"' "$(json_escape "$item")"
    done
    printf ']'
}

# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------
usage() {
    cat <<EOF
Usage: ${PROG} <command> [options]

Commands:
  preflight     read-only checks; JSON with --json
  plan          print the upgrade plan
  backup        cold kine backup + env + image record + state
  controller    upgrade the controller only (rename/create/verify + health gate + rollback)
  status        show the last state (JSON with --json)
  migrate       explicit legacy room/ACL migration (read-only dry-run by default)
  help          show this help

Options:
  --env-file PATH          default: \${AGENTTEAMS_ENV_FILE:-\$HOME/agentteams-manager.env}
  --env-from-container     use the running controller's env for the new container (recommended)
  --allow-env-drift        proceed even if the env-file key set differs from the container
  --keep-failed            keep the failed new controller (stopped) for log inspection
  --allow-gateway-down     continue even if 8080/v1/models is 000 (default: fail/rollback)
  --allow-storage-split    continue even if live components use different storage endpoints/providers
                           (migration-window override; default: fail closed)
  --higress-backfill-dir DIR  copy plugin files into the new controller and restart it (Wasm version backfill)
  --backup-dir DIR         default: \$HOME/agentteams-upgrade-backups/<UTC>
  --state-file PATH        default: <backup-dir>/state.json
  --target VERSION         target version (recorded in the plan/state)
  --controller-image IMG   target controller image (required for controller)
  --controller-name NAME   container to inspect/replace (default: agentteams-controller)
  --prepare-only           controller step: create the new container, verify the
                           boundary, then remove it and restore the old name
                           (no start, no health gate); for pre-flight checks
  --dry-run                print commands; do not mutate
  --yes                    allow mutations (required for backup/controller)
  --json                   machine-readable output (preflight/status)
  --timeout SEC            health-gate timeout (default 300)
  --log-file PATH          default: <backup-dir>/upgrade.log
  -h, --help               show this help

Migration options (only with the migrate command; see 'migrate --help'):
  --service-container NAME service container to exec migration binaries in (default: agentteams-service)
  --report-dir DIR         host dir for JSON reports + run state
                           (default: \$HOME/agentteams-migration-runs/<UTC>-<pid>)
  --owner-map PATH         host JSON project -> live human owner map for project-acl-migrate
  --exclude-projects CSV   project_uid/project_key values skipped by project-acl-migrate
  --skip-rooms             do not run project-room-migrate (no Matrix env needed)
  --create-rooms           explicitly let room apply create missing Matrix project rooms
  --accept-needs-owner     allow apply with unresolved needs_owner projects
  --allow-cutover          emergency override when TASKFORGE_ROUTES_CUTOVER is enabled
  --apply                  perform add-only writes (requires --yes and the ack flags below)
  --maintenance-ack        confirm Manager/Workers/legacy writers are frozen
  --backup-ack             confirm S3/Controller/Matrix/Service-DB backups are complete
  --backup-path DIR        existing host backup directory recorded in the run state

Exit codes: 0 ok / 2 usage / 3 gate fail / 4 rollback failed.
EOF
}

usage_migrate() {
    cat <<EOF
Usage: ${PROG} migrate [options]

Explicit legacy 1.2.8 -> work-schema migration orchestration. This command is
never called by preflight/plan/backup/controller/status or by the normal
installer upgrade. It uses the running service container's own environment
(DSNs, Matrix URL/token) and never prints env values.

Default: read-only preflight + project-room-migrate dry-run + project-acl-migrate
dry-run. Reports and a JSON run state are written to the host --report-dir.

Apply: add-only writes, in runbook order (room dry-run, room apply, ACL dry-run,
ACL apply). Requires --apply --yes --maintenance-ack --backup-ack
--backup-path DIR. The command does NOT create S3/DB/Matrix backups and does
NOT run legacy-corpus-merge.

Gates (fail closed):
  - service image has project-room-migrate (unless --skip-rooms) and
    project-acl-migrate, and the service/controller URLs point at each other;
  - TASKFORGE_ROUTES_CUTOVER is off for controller and service (override only
    with --allow-cutover for a documented emergency);
  - ACL apply requires needs_team=0 and needs_owner=0 unless
    --accept-needs-owner; --create-rooms is off unless explicitly passed.

Options:
  --service-container NAME  default: agentteams-service
  --controller-name NAME    default: agentteams-controller
  --report-dir DIR          default: \$HOME/agentteams-migration-runs/<UTC>-<pid>
  --owner-map PATH          host JSON map streamed to project-acl-migrate on stdin
  --exclude-projects CSV    forwarded to project-acl-migrate
  --skip-rooms              skip project-room-migrate (requires no Matrix env)
  --create-rooms            explicitly allow create_room actions on room apply
  --accept-needs-owner      allow ACL apply while needs_owner is non-zero
  --allow-cutover           emergency override for enabled routes cutover
  --apply                   write add-only changes (requires --yes)
  --yes                     confirm writes for --apply
  --maintenance-ack         confirm Manager/Workers/legacy writers are frozen
  --backup-ack              confirm all backups are complete
  --backup-path DIR         existing backup directory to record
  --dry-run                 explicitly keep read-only mode (cannot combine with --apply)
  --json                    print the final state JSON to stdout (logs go to stderr)
  --log-file PATH           default: <report-dir>/migrate.log
  -h, --help                show this help

Examples:
  # read-only preview
  ./install/agentteams-upgrade.sh migrate --report-dir /var/backups/at-migration-preview
  # preview without Matrix/rooms
  ./install/agentteams-upgrade.sh migrate --skip-rooms
  # apply after review, backups and the maintenance freeze
  ./install/agentteams-upgrade.sh migrate --apply --yes \\
    --maintenance-ack --backup-ack --backup-path /var/backups/at-20261215 \\
    --report-dir /var/backups/at-migration-preview

Exit codes: 0 ok / 2 usage / 3 preflight, tool or gate failure.
EOF
}

resolve_paths() {
    if [ -z "${BACKUP_DIR}" ]; then
        if [ -n "${STATE_FILE}" ]; then
            BACKUP_DIR="$(dirname "${STATE_FILE}")"
        else
            BACKUP_DIR="${HOME}/agentteams-upgrade-backups/$(date -u +%Y%m%dT%H%M%SZ)"
        fi
    fi
    if [ -z "${STATE_FILE}" ]; then
        STATE_FILE="${BACKUP_DIR}/state.json"
    fi
    if [ -z "${LOG_FILE}" ]; then
        LOG_FILE="${BACKUP_DIR}/upgrade.log"
    fi
}

# ---------------------------------------------------------------------------
# Docker / inspect helpers
# ---------------------------------------------------------------------------
detect_docker() {
    if command -v docker >/dev/null 2>&1; then
        DOCKER_CMD="docker"
    elif command -v podman >/dev/null 2>&1; then
        DOCKER_CMD="podman"
    else
        die "neither docker nor podman found" "${EXIT_GATE}"
    fi
    if ! "${DOCKER_CMD}" info >/dev/null 2>&1; then
        die "container runtime is not running: ${DOCKER_CMD}" "${EXIT_GATE}"
    fi
}

container_exists() {
    "${DOCKER_CMD}" inspect "$1" >/dev/null 2>&1
}

inspect_fmt() {
    "${DOCKER_CMD}" inspect --format "$1" "$2" 2>/dev/null || true
}

read_env() {
    [ -f "${ENV_FILE}" ] || return 0
    grep "^$1=" "${ENV_FILE}" 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d '\r'
}

data_mount() {
    inspect_fmt '{{range .Mounts}}{{if eq .Destination "/data"}}{{if eq .Type "volume"}}{{.Name}}{{else}}{{.Source}}{{end}}{{end}}{{end}}' "${CONTROLLER_NAME}"
}

ports_count() {
    inspect_fmt '{{len .HostConfig.PortBindings}}' "${CONTROLLER_NAME}"
}

mounts_count() {
    inspect_fmt '{{len .Mounts}}' "${CONTROLLER_NAME}"
}

mount_lines() {
    inspect_fmt '{{range .Mounts}}{{.Type}}|{{.Name}}|{{.Source}}|{{.Destination}}|{{.RW}}|{{.Propagation}}|{{.Driver}}{{println}}{{end}}' "${CONTROLLER_NAME}"
}

fs_type_of() {
    local path="$1" fs=""
    if command -v findmnt >/dev/null 2>&1; then
        fs="$(findmnt -T "${path}" -o FSTYPE -n 2>/dev/null | head -n 1 || true)"
    fi
    if [ -z "${fs}" ] && command -v stat >/dev/null 2>&1; then
        fs="$(stat -f -c %T "${path}" 2>/dev/null || true)"
    fi
    printf '%s' "${fs}"
}

is_remote_fs() {
    case "$1" in
        nfs|nfs4|cifs|smb|smb3|sshfs|fuse.sshfs|glusterfs|ceph|9p|virtiofs|afs|lustre|gpfs) return 0 ;;
        fuse.*) return 0 ;;
        *) return 1 ;;
    esac
}

mount_json() {
    local mtype="$1" mname="$2" msrc="$3" mdst="$4" mrw="$5" mprop="$6" mdriver="$7" mfs="$8" mremote="$9"
    local rw="false"
    [ "${mrw}" = "true" ] && rw="true"
    printf '{"type":"%s","name":"%s","source":"%s","destination":"%s","rw":%s,"propagation":"%s","driver":"%s","fs_type":"%s","remote":%s}' \
        "$(json_escape "${mtype}")" "$(json_escape "${mname}")" "$(json_escape "${msrc}")" "$(json_escape "${mdst}")" \
        "${rw}" "$(json_escape "${mprop}")" "$(json_escape "${mdriver}")" "$(json_escape "${mfs}")" "${mremote}"
}

container_running() {
    local v
    v="$(inspect_fmt '{{.State.Running}}' "${CONTROLLER_NAME}")"
    [ "${v}" = "true" ]
}

# ---------------------------------------------------------------------------
# State
# ---------------------------------------------------------------------------
write_state() {
    local step="$1" status="$2" detail="${3:-}" now
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    mkdir -p "$(dirname "${STATE_FILE}")" 2>/dev/null || true
    {
        echo "STEP=${step}"
        echo "STATUS=${status}"
        [ -n "${detail}" ] && echo "DETAIL=${detail}"
        echo "UPDATED_AT=${now}"
        echo "BACKUP_DIR=${BACKUP_DIR}"
        echo "CONTROLLER_IMAGE=${CONTROLLER_IMAGE}"
        echo "ENV_SOURCE=${ENV_SOURCE}"
    } > "${STATE_FILE%.json}.env"
    printf '{"step":"%s","status":"%s","detail":"%s","updated_at":"%s","backup_dir":"%s","controller_image":"%s","env_source":"%s"}\n' \
        "${step}" "${status}" "$(json_escape "${detail}")" "${now}" \
        "$(json_escape "${BACKUP_DIR}")" "$(json_escape "${CONTROLLER_IMAGE}")" "$(json_escape "${ENV_SOURCE}")" \
        > "${STATE_FILE}"
}

# ---------------------------------------------------------------------------
# Health gate
# ---------------------------------------------------------------------------
healthz_ok() {
    local url
    if "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" sh -c 'command -v curl >/dev/null 2>&1'; then
        for url in \
            http://127.0.0.1:8090/healthz \
            http://127.0.0.1:8001/healthz \
            http://127.0.0.1:8080/healthz; do
            if "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" curl -fsS "${url}" >/dev/null 2>&1; then
                return 0
            fi
        done
        return 1
    fi
    "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get teams >/dev/null 2>&1
}

agt_ok() {
    "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get teams >/dev/null 2>&1 \
        && "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get workers >/dev/null 2>&1
}

logs_ok() {
    local n since
    since="$(inspect_fmt '{{.State.StartedAt}}' "${CONTROLLER_NAME}")"
    if [ -n "${since}" ]; then
        n="$("${DOCKER_CMD}" logs --since "${since}" "${CONTROLLER_NAME}" 2>&1 | grep -cE 'panic|fatal' || true)"
    else
        n="$("${DOCKER_CMD}" logs --tail 200 "${CONTROLLER_NAME}" 2>&1 | grep -cE 'panic|fatal' || true)"
    fi
    [ "${n}" = "0" ]
}

gateway_http() {
    local code
    code="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/v1/models 2>/dev/null || true)"
    [ -n "${code}" ] || code="000"
    printf '%s' "${code}"
}

wait_gateway() {
    local waited=0 code
    while [ "${waited}" -lt "${TIMEOUT}" ]; do
        code="$(gateway_http)"
        [ "${code}" != "000" ] && return 0
        sleep 2
        waited=$((waited + 2))
    done
    return 1
}

higress_plugin_check() {
    local refs ref path missing=0 image="${CONTROLLER_IMAGE:-}"
    if [ -z "${image}" ]; then
        warn "no target controller image; cannot check Higress wasm refs" >&2
        printf '0'
        return
    fi
    # WasmPlugin refs live in kine/CRs, not in a plaintext file; -a is
    # required for the SQLite DB. Check the TARGET image, not the running
    # one: the old image naturally has its own (old) plugin versions.
    refs="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" sh -c 'grep -Rhao "plugins/[a-z-]*/[0-9.]*/plugin.wasm" /data /etc/istio/proxy 2>/dev/null | sort -u' 2>/dev/null || true)"
    if [ -z "${refs}" ]; then
        warn "no Higress wasm refs found; pass --higress-backfill-dir when upgrading an existing deployment" >&2
        printf '0'
        return
    fi
    for ref in ${refs}; do
        path="/usr/share/nginx/html/${ref}"
        if ! "${DOCKER_CMD}" run --rm --network none --entrypoint sh "${image}" -c "test -f '${path}'" >/dev/null 2>&1; then
            missing=$((missing + 1))
            warn "Higress plugin missing in target image: ${ref}" >&2
        fi
    done
    printf '%s' "${missing}"
}

wait_health() {
    local waited=0
    while [ "${waited}" -lt "${TIMEOUT}" ]; do
        if healthz_ok && agt_ok; then
            if ! logs_ok; then
                warn "controller logs contain panic|fatal; healthz and agt are OK, continuing"
            fi
            return 0
        fi
        sleep 2
        waited=$((waited + 2))
    done
    return 1
}

# ---------------------------------------------------------------------------
# Boundary preservation (security/resource settings of the old container)
#
# Two lists, written down explicitly and used nowhere else:
#   PRESERVED   - re-applied to the new container as docker create flags,
#                 then verified value-by-value after create and before start;
#   UNSUPPORTED - must stay at their default value; anything else fails the
#                 upgrade before the old container is stopped or renamed
#                 instead of being silently dropped.
# ---------------------------------------------------------------------------
BOUNDARY_US=$'\x1f'

join_us() {
    # join non-empty stdin lines with \x1f
    local out="" line
    while IFS= read -r line; do
        [ -n "${line}" ] || continue
        out="${out}${out:+${BOUNDARY_US}}${line}"
    done
    printf '%s' "${out}"
}

nano_cpus_to_cpus() {
    # docker inspect prints NanoCpus in CPU units (0.5); values >= 1e6 are
    # treated as 100ns units (500000000 -> 0.5). Trailing zeros are trimmed.
    local v="${1:-}"
    [ -n "${v}" ] || return 0
    case "${v}" in
        *[!0-9.]*|*.*.*) return 0 ;;
    esac
    awk -v v="${v}" 'BEGIN {
        n = v + 0
        if (n >= 1000000) n = n / 1000000000
        s = sprintf("%.9f", n)
        sub(/0+$/, "", s)
        sub(/\.$/, "", s)
        if (s == "") s = "0"
        print s
    }'
}

boundary_profile() {
    # key=value lines (fixed order); array values are joined with \x1f
    local ctr="$1"
    local user workdir ro mem memswap cpus cpushares cpuset pids init priv
    local groups seopts capadds capdrops tmpfs ulimits devices shm domain stopsig stoptimeout oomkill cgroupns
    user="$(inspect_fmt '{{.Config.User}}' "${ctr}")"
    workdir="$(inspect_fmt '{{.Config.WorkingDir}}' "${ctr}")"
    ro="$(normalize_bool "$(inspect_fmt '{{.HostConfig.ReadonlyRootfs}}' "${ctr}")")"
    mem="$(inspect_fmt '{{.HostConfig.Memory}}' "${ctr}")"
    memswap="$(inspect_fmt '{{.HostConfig.MemorySwap}}' "${ctr}")"
    cpus="$(inspect_fmt '{{.HostConfig.NanoCpus}}' "${ctr}")"
    cpus="$(nano_cpus_to_cpus "${cpus}")"
    cpushares="$(inspect_fmt '{{.HostConfig.CpuShares}}' "${ctr}")"
    cpuset="$(inspect_fmt '{{.HostConfig.CpusetCpus}}' "${ctr}")"
    pids="$(inspect_fmt '{{.HostConfig.PidsLimit}}' "${ctr}")"
    init="$(normalize_bool "$(inspect_fmt '{{.HostConfig.Init}}' "${ctr}")")"
    priv="$(normalize_bool "$(inspect_fmt '{{.HostConfig.Privileged}}' "${ctr}")")"
    groups="$(inspect_fmt '{{range .HostConfig.GroupAdd}}{{println .}}{{end}}' "${ctr}" | join_us)"
    seopts="$(inspect_fmt '{{range .HostConfig.SecurityOpt}}{{println .}}{{end}}' "${ctr}" | join_us)"
    capadds="$(inspect_fmt '{{range .HostConfig.CapAdd}}{{println .}}{{end}}' "${ctr}" | join_us)"
    capdrops="$(inspect_fmt '{{range .HostConfig.CapDrop}}{{println .}}{{end}}' "${ctr}" | join_us)"
    tmpfs="$(inspect_fmt '{{range $k, $v := .HostConfig.Tmpfs}}{{if $v}}{{$k}}:{{$v}}{{else}}{{$k}}{{end}}{{println}}{{end}}' "${ctr}" | join_us)"
    ulimits="$(inspect_fmt '{{range .HostConfig.Ulimits}}{{.Name}}={{.Soft}}:{{.Hard}}{{println}}{{end}}' "${ctr}" | join_us)"
    devices="$(inspect_fmt '{{range .HostConfig.Devices}}{{.PathOnHost}}:{{.PathInContainer}}:{{.CgroupPermissions}}{{println}}{{end}}' "${ctr}" | join_us)"
    shm="$(inspect_fmt '{{.HostConfig.ShmSize}}' "${ctr}")"
    domain="$(inspect_fmt '{{.Config.Domainname}}' "${ctr}")"
    stopsig="$(inspect_fmt '{{.Config.StopSignal}}' "${ctr}")"
    stoptimeout="$(inspect_fmt '{{.Config.StopTimeout}}' "${ctr}")"
    oomkill="$(normalize_bool "$(inspect_fmt '{{.HostConfig.OomKillDisable}}' "${ctr}")")"
    cgroupns="$(inspect_fmt '{{.HostConfig.CgroupnsMode}}' "${ctr}")"
    printf 'user=%s\nworkdir=%s\nreadonly_rootfs=%s\nmemory=%s\nmemory_swap=%s\ncpus=%s\ncpu_shares=%s\ncpuset_cpus=%s\npids_limit=%s\ninit=%s\nprivileged=%s\ngroup_add=%s\nsecurity_opt=%s\ncap_add=%s\ncap_drop=%s\ntmpfs=%s\nulimit=%s\ndevices=%s\nshm_size=%s\ndomainname=%s\nstop_signal=%s\nstop_timeout=%s\noom_kill_disable=%s\ncgroupns=%s\n' \
        "${user}" "${workdir}" "${ro}" "${mem}" "${memswap}" "${cpus}" "${cpushares}" "${cpuset}" \
        "${pids}" "${init}" "${priv}" "${groups}" "${seopts}" "${capadds}" "${capdrops}" "${tmpfs}" "${ulimits}" "${devices}" "${shm}" "${domain}" "${stopsig}" "${stoptimeout}" "${oomkill}" "${cgroupns}"
}

profile_value() {
    # value of <key> in a boundary profile ("" when absent)
    local profile="$1" key="$2" line
    while IFS= read -r line; do
        if [ "${line%%=*}" = "${key}" ]; then
            printf '%s' "${line#*=}"
            return 0
        fi
    done <<< "${profile}"
    return 0
}

us_split() {
    # print a \x1f-joined value, one element per line
    [ -n "$1" ] || return 0
    printf '%s\n' "$1" | tr '\037' '\n'
}

boundary_run_args() {
    # append the non-default preserved settings of <ctr> to RUN_ARGS
    local ctr="$1"
    local profile user workdir ro mem memswap cpus cpushares cpuset pids init priv shm item domain stopsig stoptimeout oomkill cgroupns
    profile="$(boundary_profile "${ctr}")"
    user="$(profile_value "${profile}" user)"
    workdir="$(profile_value "${profile}" workdir)"
    ro="$(profile_value "${profile}" readonly_rootfs)"
    mem="$(profile_value "${profile}" memory)"
    memswap="$(profile_value "${profile}" memory_swap)"
    cpus="$(profile_value "${profile}" cpus)"
    cpushares="$(profile_value "${profile}" cpu_shares)"
    cpuset="$(profile_value "${profile}" cpuset_cpus)"
    pids="$(profile_value "${profile}" pids_limit)"
    init="$(profile_value "${profile}" init)"
    priv="$(profile_value "${profile}" privileged)"
    [ -n "${user}" ] && RUN_ARGS+=(--user "${user}")
    [ -n "${workdir}" ] && RUN_ARGS+=(--workdir "${workdir}")
    [ "${ro}" = "true" ] && RUN_ARGS+=(--read-only)
    case "${mem}" in ''|*[!0-9]*) : ;; *) [ "${mem}" != "0" ] && RUN_ARGS+=(--memory "${mem}") ;; esac
    case "${memswap}" in
        ''|0) : ;;
        -1) RUN_ARGS+=(--memory-swap -1) ;;  # docker: -1 = unlimited swap
        *[!0-9]*) : ;;
        *) RUN_ARGS+=(--memory-swap "${memswap}") ;;
    esac
    [ -n "${cpus}" ] && [ "${cpus}" != "0" ] && RUN_ARGS+=(--cpus "${cpus}")
    case "${cpushares}" in ''|*[!0-9]*) : ;; *) [ "${cpushares}" != "0" ] && RUN_ARGS+=(--cpu-shares "${cpushares}") ;; esac
    [ -n "${cpuset}" ] && RUN_ARGS+=(--cpuset-cpus "${cpuset}")
    case "${pids}" in ''|*[!0-9]*) : ;; *) [ "${pids}" -gt 0 ] && RUN_ARGS+=(--pids-limit "${pids}") ;; esac
    [ "${init}" = "true" ] && RUN_ARGS+=(--init)
    [ "${priv}" = "true" ] && RUN_ARGS+=(--privileged)
    shm="$(profile_value "${profile}" shm_size)"
    case "${shm}" in ''|*[!0-9]*) : ;; *) [ "${shm}" != "0" ] && RUN_ARGS+=(--shm-size "${shm}") ;; esac
    [ -n "$(profile_value "${profile}" domainname)" ] && RUN_ARGS+=(--domainname "$(profile_value "${profile}" domainname)")
    [ -n "$(profile_value "${profile}" stop_signal)" ] && RUN_ARGS+=(--stop-signal "$(profile_value "${profile}" stop_signal)")
    case "$(profile_value "${profile}" stop_timeout)" in
        ''|'<nil>'|0|*[!0-9]*) : ;;
        *) RUN_ARGS+=(--stop-timeout "$(profile_value "${profile}" stop_timeout)") ;;
    esac
    [ "$(profile_value "${profile}" oom_kill_disable)" = "true" ] && RUN_ARGS+=(--oom-kill-disable)
    case "$(profile_value "${profile}" cgroupns)" in
        ''|private|'<no value>') : ;;
        *) RUN_ARGS+=(--cgroupns "$(profile_value "${profile}" cgroupns)") ;;
    esac
    while IFS= read -r item; do
        [ -n "${item}" ] && RUN_ARGS+=(--group-add "${item}")
    done < <(us_split "$(profile_value "${profile}" group_add)")
    while IFS= read -r item; do
        [ -n "${item}" ] || continue
        case "${item}" in
            no-new-privileges:true) RUN_ARGS+=(--security-opt no-new-privileges) ;;
            *) RUN_ARGS+=(--security-opt "${item}") ;;
        esac
    done < <(us_split "$(profile_value "${profile}" security_opt)")
    while IFS= read -r item; do
        [ -n "${item}" ] && RUN_ARGS+=(--cap-add "${item}")
    done < <(us_split "$(profile_value "${profile}" cap_add)")
    while IFS= read -r item; do
        [ -n "${item}" ] && RUN_ARGS+=(--cap-drop "${item}")
    done < <(us_split "$(profile_value "${profile}" cap_drop)")
    while IFS= read -r item; do
        [ -n "${item}" ] && RUN_ARGS+=(--tmpfs "${item}")
    done < <(us_split "$(profile_value "${profile}" tmpfs)")
    while IFS= read -r item; do
        [ -n "${item}" ] && RUN_ARGS+=(--ulimit "${item}")
    done < <(us_split "$(profile_value "${profile}" ulimit)")
    while IFS= read -r item; do
        [ -n "${item}" ] || continue
        RUN_ARGS+=(--device "${item%:}")
    done < <(us_split "$(profile_value "${profile}" devices)")
    return 0
}

unsupported_boundary() {
    # print the non-default unsupported field names, space separated
    local ctr="$1" out="" v
    v="$(inspect_fmt '{{.HostConfig.IpcMode}}' "${ctr}")"
    case "${v}" in ''|private) : ;; *) out="${out}ipc_mode " ;; esac
    v="$(inspect_fmt '{{.HostConfig.PidMode}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}pid_mode "
    v="$(inspect_fmt '{{.HostConfig.UTSMode}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}uts_mode "
    v="$(inspect_fmt '{{.HostConfig.UsernsMode}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}userns_mode "
    v="$(inspect_fmt '{{.HostConfig.CgroupParent}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}cgroup_parent "
    v="$(inspect_fmt '{{range .HostConfig.Sysctls}}{{println .}}{{end}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}sysctls "
    v="$(inspect_fmt '{{range .HostConfig.ExtraHosts}}{{println .}}{{end}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}extra_hosts "
    v="$(inspect_fmt '{{range .HostConfig.Dns}}{{println .}}{{end}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}dns "
    v="$(inspect_fmt '{{range .HostConfig.DnsOptions}}{{println .}}{{end}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}dns_options "
    v="$(inspect_fmt '{{range .HostConfig.DnsSearch}}{{println .}}{{end}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}dns_search "
    v="$(inspect_fmt '{{.HostConfig.LogConfig.Type}}' "${ctr}")"
    case "${v}" in ''|json-file|none) : ;; *) out="${out}log_config " ;; esac
    v="$(inspect_fmt '{{.HostConfig.OomScoreAdj}}' "${ctr}")"
    case "${v}" in ''|0) : ;; *) out="${out}oom_score_adj " ;; esac
    v="$(inspect_fmt '{{.HostConfig.Runtime}}' "${ctr}")"
    case "${v}" in ''|runc|io.containerd.runc.v2) : ;; *) out="${out}runtime " ;; esac
    v="$(inspect_fmt '{{.HostConfig.BlkioWeight}}' "${ctr}")"
    case "${v}" in ''|0) : ;; *) out="${out}blkio_weight " ;; esac
    v="$(inspect_fmt '{{.HostConfig.MemoryReservation}}' "${ctr}")"
    case "${v}" in ''|0) : ;; *) out="${out}memory_reservation " ;; esac
    v="$(inspect_fmt '{{.HostConfig.CpuQuota}}' "${ctr}")"
    case "${v}" in ''|0) : ;; *) out="${out}cpu_quota " ;; esac
    v="$(inspect_fmt '{{.Config.Hostname}}' "${ctr}")"
    if [ -n "${v}" ]; then
        local cid short
        cid="$(inspect_fmt '{{.Id}}' "${ctr}")"
        short="${cid#sha256:}"
        short="${short:0:12}"
        [ "${v}" != "${short}" ] && out="${out}hostname "
    fi
    v="$(inspect_fmt '{{.Config.MacAddress}}' "${ctr}")"
    [ -n "${v}" ] && out="${out}mac_address "
    v="$(inspect_fmt '{{.HostConfig.CpuPeriod}}' "${ctr}")"
    case "${v}" in ''|0) : ;; *) out="${out}cpu_period " ;; esac
    printf '%s' "${out% }"
}

normalize_bool() {
    # Docker templates render an unset *bool pointer as <nil>; docker create
    # stores the same setting as false. Normalize the unset/false spellings but
    # keep explicit true distinct (it changes --oom-kill-disable semantics).
    case "$1" in
        true) printf 'true' ;;
        ''|false|'<nil>'|'<no value>') printf 'false' ;;
        *) printf '%s' "$1" ;;
    esac
}

value_is_default() {
    # 1 when <key> holds a default/unset representation, so that cosmetic
    # differences between "unset" spellings (0 / false / "" / []) do not
    # fail the verify; meaningful values ("0" for user, -1 for memory_swap)
    # are never folded into the default
    local key="$1" val="$2"
    case "${key}" in
        readonly_rootfs|init|privileged|oom_kill_disable)
            case "${val}" in ''|false|'<nil>'|'<no value>') return 0 ;; *) return 1 ;; esac ;;
        memory|memory_swap|cpu_shares|pids_limit|cpus)
            case "${val}" in ''|0|'<no value>') return 0 ;; *) return 1 ;; esac ;;
        *)
            case "${val}" in ''|'<no value>') return 0 ;; *) return 1 ;; esac ;;
    esac
}

boundary_verify() {
    # compare the preserved boundary of <old> and <new> container, key by key
    local old_ctr="$1" new_ctr="$2"
    local oldp newp line key ov nv bad=0
    oldp="$(boundary_profile "${old_ctr}")"
    newp="$(boundary_profile "${new_ctr}")"
    [ "${oldp}" = "${newp}" ] && return 0
    while IFS= read -r line; do
        [ -n "${line}" ] || continue
        key="${line%%=*}"
        ov="$(profile_value "${oldp}" "${key}")"
        nv="$(profile_value "${newp}" "${key}")"
        if [ "${ov}" != "${nv}" ]; then
            if value_is_default "${key}" "${ov}" && value_is_default "${key}" "${nv}"; then
                continue
            fi
            log "boundary mismatch: ${key}: old='${ov}' new='${nv}'"
            bad=1
        fi
    done < <(printf '%s\n%s\n' "${oldp}" "${newp}" | cut -d= -f1 | sort -u)
    [ "${bad}" = "0" ]
}

boundary_summary_keys() {
    # space separated list of the non-default preserved keys of <ctr>
    local ctr="$1" out="" line key val
    local profile
    profile="$(boundary_profile "${ctr}")"
    while IFS= read -r line; do
        [ -n "${line}" ] || continue
        key="${line%%=*}"
        val="${line#*=}"
        case "${key}" in
            user|workdir|cpuset_cpus) [ -n "${val}" ] && out="${out}${key} " ;;
            readonly_rootfs|init|privileged|oom_kill_disable) [ "${val}" = "true" ] && out="${out}${key} " ;;
            cpus) [ -n "${val}" ] && [ "${val}" != "0" ] && out="${out}${key} " ;;
            memory|memory_swap|cpu_shares|pids_limit)
                case "${val}" in ''|0) : ;; *) out="${out}${key} " ;; esac
                ;;
            *) [ -n "${val}" ] && out="${out}${key} " ;;
        esac
    done <<< "${profile}"
    printf '%s' "${out% }"
}

boundary_json() {
    # boundary profile -> JSON object for the preflight output
    local profile="$1"
    local user workdir ro mem memswap cpus cpushares cpuset pids init priv
    local groups seopts capadds capdrops tmpfs ulimits devices shm domain stopsig stoptimeout oomkill cgroupns oomkill_b item k v out
    user="$(profile_value "${profile}" user)"
    workdir="$(profile_value "${profile}" workdir)"
    ro="$(profile_value "${profile}" readonly_rootfs)"
    mem="$(profile_value "${profile}" memory)"
    memswap="$(profile_value "${profile}" memory_swap)"
    cpus="$(profile_value "${profile}" cpus)"
    cpushares="$(profile_value "${profile}" cpu_shares)"
    cpuset="$(profile_value "${profile}" cpuset_cpus)"
    pids="$(profile_value "${profile}" pids_limit)"
    init="$(profile_value "${profile}" init)"
    priv="$(profile_value "${profile}" privileged)"
    groups="$(profile_value "${profile}" group_add)"
    seopts="$(profile_value "${profile}" security_opt)"
    capadds="$(profile_value "${profile}" cap_add)"
    capdrops="$(profile_value "${profile}" cap_drop)"
    tmpfs="$(profile_value "${profile}" tmpfs)"
    ulimits="$(profile_value "${profile}" ulimit)"
    devices="$(profile_value "${profile}" devices)"
    shm="$(profile_value "${profile}" shm_size)"
    domain="$(profile_value "${profile}" domainname)"
    stopsig="$(profile_value "${profile}" stop_signal)"
    stoptimeout="$(profile_value "${profile}" stop_timeout)"
    oomkill="$(profile_value "${profile}" oom_kill_disable)"
    oomkill_b=false; [ "${oomkill}" = "true" ] && oomkill_b=true
    cgroupns="$(profile_value "${profile}" cgroupns)"
    case "${mem}" in ''|*[!0-9]*) mem=0 ;; esac
    case "${memswap}" in ''|*[!0-9-]*) memswap=0 ;; esac
    case "${cpushares}" in ''|*[!0-9]*) cpushares=0 ;; esac
    case "${pids}" in ''|*[!0-9]*) pids=0 ;; esac
    local ro_b init_b priv_b
    [ "${ro}" = "true" ] && ro_b="true" || ro_b="false"
    [ "${init}" = "true" ] && init_b="true" || init_b="false"
    [ "${priv}" = "true" ] && priv_b="true" || priv_b="false"
    local groups_json seopts_json capadds_json capdrops_json ulimits_json devices_json
    groups_json="$(us_to_json_list "${groups}")"
    seopts_json="$(us_to_json_list "${seopts}")"
    capadds_json="$(us_to_json_list "${capadds}")"
    capdrops_json="$(us_to_json_list "${capdrops}")"
    ulimits_json="$(us_to_json_list "${ulimits}")"
    devices_json="$(us_to_json_list "${devices}")"
    out=""
    while IFS= read -r item; do
        [ -n "${item}" ] || continue
        k="${item%%:*}"
        v=""
        case "${item}" in *:*) v="${item#*:}" ;; esac
        out="${out}${out:+,}\"$(json_escape "${k}")\":\"$(json_escape "${v}")\""
    done < <(us_split "${tmpfs}")
    printf '{"user":"%s","workdir":"%s","readonly_rootfs":%s,"memory":%s,"memory_swap":%s,"cpus":"%s","cpu_shares":%s,"cpuset_cpus":"%s","pids_limit":%s,"init":%s,"privileged":%s,"group_add":%s,"security_opt":%s,"cap_add":%s,"cap_drop":%s,"tmpfs":{%s},"ulimit":%s,"devices":%s,"shm_size":%s,"domainname":"%s","stop_signal":"%s","stop_timeout":"%s","oom_kill_disable":%s,"cgroupns":"%s"}' \
        "$(json_escape "${user}")" "$(json_escape "${workdir}")" "${ro_b}" "${mem}" "${memswap}" \
        "$(json_escape "${cpus}")" "${cpushares}" "$(json_escape "${cpuset}")" "${pids}" \
        "${init_b}" "${priv_b}" "${groups_json}" "${seopts_json}" "${capadds_json}" "${capdrops_json}" \
        "${out}" "${ulimits_json}" "${devices_json}" "${shm}" "$(json_escape "${domain}")" "$(json_escape "${stopsig}")" "$(json_escape "${stoptimeout}")" "${oomkill_b}" "$(json_escape "${cgroupns}")"
}

us_to_json_list() {
    local val="$1" out="" first=1 item
    [ -n "${val}" ] || { printf '[]'; return 0; }
    while IFS= read -r item; do
        [ -n "${item}" ] || continue
        [ "${first}" = "1" ] || out="${out},"
        first=0
        out="${out}\"$(json_escape "${item}")\""
    done < <(us_split "${val}")
    printf '[%s]' "${out}"
}

# ---------------------------------------------------------------------------
# preflight
# ---------------------------------------------------------------------------
cmd_preflight() {
    detect_docker
    resolve_paths

    local data_env data_mount_val data_dir data_source
    data_env="$(read_env AGENTTEAMS_DATA_DIR)"
    data_mount_val="$(data_mount)"

    if [ ! -f "${ENV_FILE}" ]; then
        err "env file not found: ${ENV_FILE}"
    fi

    if [ -n "${data_env}" ] && [ -n "${data_mount_val}" ] && [ "${data_env}" != "${data_mount_val}" ]; then
        err "data dir mismatch: env=${data_env} mounted=${data_mount_val}"
    fi
    if [ -n "${data_env}" ]; then
        data_dir="${data_env}"; data_source="env"
    elif [ -n "${data_mount_val}" ]; then
        data_dir="${data_mount_val}"; data_source="mounted"
    else
        data_dir="agentteams-data"; data_source="default"
        warn "cannot read AGENTTEAMS_DATA_DIR from env or container; defaulting to agentteams-data"
    fi

    local ctrl_exists="false" running="false" image="" ports=0 mounts=0 entry="" net="" restart=""
    if container_exists "${CONTROLLER_NAME}"; then
        ctrl_exists="true"
        image="$(inspect_fmt '{{.Config.Image}}' "${CONTROLLER_NAME}")"
        ports="$(ports_count)"
        mounts="$(mounts_count)"
        entry="$(inspect_fmt '{{json .Config.Entrypoint}}' "${CONTROLLER_NAME}")"
        net="$(inspect_fmt '{{.HostConfig.NetworkMode}}' "${CONTROLLER_NAME}")"
        restart="$(inspect_fmt '{{.HostConfig.RestartPolicy.Name}}' "${CONTROLLER_NAME}")"
        container_running && running="true"
    else
        err "controller container not found: ${CONTROLLER_NAME}"
    fi

    local old_env_count=0 file_env_count=0 env_drift="false"
    if [ "${ctrl_exists}" = "true" ]; then
        old_env_count="$(inspect_fmt '{{len .Config.Env}}' "${CONTROLLER_NAME}")"
        case "${old_env_count}" in ''|*[!0-9]*) old_env_count=0 ;; esac
        file_env_count="$(grep -c '^[A-Za-z_][A-Za-z0-9_]*=' "${ENV_FILE}" 2>/dev/null || true)"
        case "${file_env_count}" in ''|*[!0-9]*) file_env_count=0 ;; esac
        if [ "${old_env_count}" -gt 0 ] && [ "${file_env_count}" -gt 0 ] && [ "${old_env_count}" -ne "${file_env_count}" ]; then
            env_drift="true"
            warn "env drift: container=${old_env_count} env-file=${file_env_count}; use --env-from-container (recommended) or --allow-env-drift"
        fi
    fi

    # Boundary: the settings a rebuild must preserve, and the non-default
    # runtime settings it refuses to drop silently. Refusing here (read-only)
    # happens before any step stops or renames the controller.
    local boundary_json="{}" unsupported_runtime_json="[]" unsupported_names=""
    if [ "${ctrl_exists}" = "true" ]; then
        boundary_json="$(boundary_json "$(boundary_profile "${CONTROLLER_NAME}")")"
        unsupported_names="$(unsupported_boundary "${CONTROLLER_NAME}")"
        if [ -n "${unsupported_names}" ]; then
            local -a unsupported_arr=(${unsupported_names})
            unsupported_runtime_json="$(json_list "${unsupported_arr[@]}")"
            err "unsupported non-default runtime settings: ${unsupported_names}; refusing to upgrade (they would be dropped) - preserve them manually or clear them first"
        fi
    fi

    local mount_items="" mounts_json="[]" data_model="volume"
    local has_volume=0 has_bind=0 has_remote=0
    local mtype mname msrc mdst mrw mprop mdriver mfs mremote
    while IFS='|' read -r mtype mname msrc mdst mrw mprop mdriver; do
        [ -n "${mdst}" ] || continue
        mfs=""
        mremote="false"
        if [ "${mtype}" = "bind" ]; then
            mfs="$(fs_type_of "${msrc}")"
        elif [ "${mtype}" = "volume" ] && [ -d "${msrc}" ]; then
            mfs="$(fs_type_of "${msrc}")"
        fi
        if [ -n "${mfs}" ] && is_remote_fs "${mfs}"; then
            mremote="true"
            warn "mount ${mdst} uses remote fs ${mfs}; preserved as-is (latency/locking may differ)"
        fi
        case "${mtype}" in
            volume) has_volume=1 ;;
            bind) has_bind=1 ;;
            tmpfs) ;;
            *) warn "unknown mount type ${mtype} at ${mdst}" ;;
        esac
        [ "${mremote}" = "true" ] && has_remote=1
        mount_items="${mount_items}${mount_items:+,}$(mount_json "${mtype}" "${mname}" "${msrc}" "${mdst}" "${mrw}" "${mprop}" "${mdriver}" "${mfs}" "${mremote}")"
    done < <(mount_lines)
    mounts_json="[${mount_items}]"
    if [ "${has_remote}" = "1" ]; then
        data_model="remote"
    elif [ "${has_volume}" = "1" ] && [ "${has_bind}" = "1" ]; then
        data_model="mixed"
    elif [ "${has_bind}" = "1" ]; then
        data_model="bind"
    else
        data_model="volume"
    fi

    local s3_configured="false" s3_bucket="" s3_endpoint="" s3_backend="unknown" has_data_minio=0
    s3_bucket="$(read_env AGENTTEAMS_FS_BUCKET)"
    [ -n "${s3_bucket}" ] || s3_bucket="$(read_env AGENTTEAMS_MINIO_BUCKET)"
    [ -n "${s3_bucket}" ] && s3_configured="true"
    s3_endpoint="$(read_env AGENTTEAMS_FS_ENDPOINT)"
    [ -n "${s3_endpoint}" ] || s3_endpoint="$(read_env AGENTTEAMS_MINIO_ENDPOINT)"
    [ -n "${s3_endpoint}" ] || s3_endpoint="$(read_env AGENTTEAMS_FS_DOMAIN)"
    if mount_lines | cut -d'|' -f4 | grep -qx "/data/minio"; then
        has_data_minio=1
    fi
    case "${s3_endpoint}" in
        *"127.0.0.1:9000"*|*"localhost:9000"*|*"agentteams-controller:9000"*) s3_backend="embedded-minio" ;;
        "")
            if [ "${has_data_minio}" = "1" ]; then s3_backend="embedded-minio"; else s3_backend="unknown"; fi
            ;;
        *) s3_backend="external-s3" ;;
    esac
    if [ "${s3_backend}" = "external-s3" ] && [ "${has_data_minio}" = "1" ]; then
        warn "external S3 endpoint but /data/minio mount is present; verify the storage migration state"
    fi
    if [ "${s3_backend}" = "embedded-minio" ] && [ "${has_data_minio}" = "0" ]; then
        warn "embedded MinIO endpoint but no /data/minio mount; verify the data model"
    fi
    [ "${s3_backend}" = "unknown" ] && warn "storage backend unknown; set AGENTTEAMS_FS_ENDPOINT or check /data/minio"
    [ -n "${s3_endpoint}" ] && s3_configured="true"
    [ "${s3_configured}" = "true" ] || warn "S3 endpoint/bucket not found in env; worker state may rely on local mounts"
    [ -z "${s3_bucket}" ] && [ -n "${s3_endpoint}" ] && warn "S3 bucket not in env; verify AGENTTEAMS_FS_BUCKET (default may be agentteams-storage)"

    # The env file describes the intended backend; it cannot prove what the
    # running components actually use. Compare the live endpoint/provider/
    # bucket across the controller, Manager and Workers. A split here means
    # one component still writes to the old engine, which is exactly the
    # state an upgrade/migration must not silently accept.
    local storage_components="" storage_consistent="true" storage_ref="" storage_bucket_ref="" c ep provider bucket comp ckey
    local storage_ps_args=(ps --format '{{.Names}}')
    case "${net}" in
        ""|default|bridge|host|none|container:*) ;;
        *) storage_ps_args+=(--filter "network=${net}") ;;
    esac
    while IFS= read -r c; do
        [ -n "${c}" ] || continue
        case "${c}" in rustfs*|minio*|*minio*|agentteams-dashboard|agentteams-docker-proxy|*dashboard*|*proxy*) continue ;; esac
        ep="$("${DOCKER_CMD}" exec "${c}" printenv AGENTTEAMS_FS_ENDPOINT 2>/dev/null || true)"
        [ -n "${ep}" ] || continue
        provider="$("${DOCKER_CMD}" exec "${c}" printenv AGENTTEAMS_STORAGE_PROVIDER 2>/dev/null || true)"
        bucket="$("${DOCKER_CMD}" exec "${c}" printenv AGENTTEAMS_FS_BUCKET 2>/dev/null || true)"
        ep="${ep%/}"
        comp="{\"name\":\"$(json_escape "${c}")\",\"endpoint\":\"$(json_escape "${ep}")\",\"provider\":\"$(json_escape "${provider}")\",\"bucket\":\"$(json_escape "${bucket}")\"}"
        storage_components="${storage_components}${storage_components:+,}${comp}"
        # The controller may expose the embedded MinIO as 127.0.0.1:9000
        # while the Manager reaches the same engine as agentteams-controller:9000.
        # Normalize only the embedded aliases; an explicit external provider
        # (s3/external-s3) is never folded into embedded-minio.
        ckey="${ep}|${provider}"
        case "${provider}" in
            s3|external-s3) ;;
            *)
                case "${ep}" in
                    *"127.0.0.1:9000"*|*"localhost:9000"*|"http://${CONTROLLER_NAME}:9000")
                        ckey="embedded-minio"
                        ;;
                esac
                ;;
        esac
        if [ -z "${storage_ref}" ]; then
            storage_ref="${ckey}"
        elif [ "${ckey}" != "${storage_ref}" ]; then
            storage_consistent="false"
        fi
        # An empty bucket means the component did not expose the env name;
        # compare only when both sides actually name a bucket.
        if [ -n "${bucket}" ]; then
            if [ -z "${storage_bucket_ref}" ]; then
                storage_bucket_ref="${bucket}"
            elif [ "${bucket}" != "${storage_bucket_ref}" ]; then
                storage_consistent="false"
            fi
        fi
    done < <("${DOCKER_CMD}" "${storage_ps_args[@]}" 2>/dev/null || true)
    storage_components="[${storage_components}]"
    if [ "${storage_components}" = "[]" ]; then
        warn "no live component storage env found; storage consistency not verified"
    fi
    if [ "${storage_consistent}" = "false" ]; then
        if [ "${ALLOW_STORAGE_SPLIT}" = "1" ]; then
            warn "storage split-brain: live components use different endpoints/providers; continuing because --allow-storage-split"
        else
            err "storage split-brain: live components use different storage endpoints/providers; complete the migration or pass --allow-storage-split"
        fi
    fi

    local gw_code gw_ok="false"
    gw_code="$(gateway_http)"
    if [ "${gw_code}" != "000" ]; then
        gw_ok="true"
    else
        warn "gateway data plane 8080/v1/models=000; Higress plugin/data-plane may be down"
    fi

    local plugin_missing
    plugin_missing="$(higress_plugin_check)"
    [ "${plugin_missing}" -gt 0 ] && warn "Higress plugin refs missing from image: ${plugin_missing} (backfill may be needed)"

    local free_kb=0 kine_kb=0 free_bytes=0 kine_bytes=0
    local check_dir="${BACKUP_DIR}"
    while [ ! -d "${check_dir}" ] && [ "${check_dir}" != "/" ]; do
        check_dir="$(dirname "${check_dir}")"
    done
    free_kb="$(df -Pk "${check_dir}" 2>/dev/null | awk 'NR==2 {print $4}' || true)"
    case "${free_kb}" in ''|*[!0-9]*) free_kb=0 ;; esac
    free_bytes=$((free_kb * 1024))
    local backup_fs
    backup_fs="$(fs_type_of "${check_dir}")"
    if [ "${backup_fs}" = "tmpfs" ]; then
        warn "backup dir is on tmpfs (${check_dir}); choose a persistent filesystem for kine backups"
    fi
    if [ "${running}" = "true" ]; then
        kine_kb="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" du -sk /data/agentteams-controller 2>/dev/null | awk '{print $1}' || true)"
        case "${kine_kb}" in ''|*[!0-9]*) kine_kb=0 ;; esac
        kine_bytes=$((kine_kb * 1024))
        if [ "${kine_kb}" -gt 0 ] && [ "${free_kb}" -lt $((kine_kb * 2)) ]; then
            err "insufficient disk for kine backup: free=${free_kb}KB need>=${kine_kb}KB*2"
        fi
    else
        warn "controller is not running; kine size and agt checks are skipped"
    fi

    local teams=0 workers=0 teams_out="" workers_out=""
    if [ "${running}" = "true" ]; then
        if ! teams_out="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get teams 2>/dev/null)"; then
            err "agt get teams failed"
            teams_out=""
        fi
        if ! workers_out="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get workers 2>/dev/null)"; then
            err "agt get workers failed"
            workers_out=""
        fi
        # A fresh install has no teams/workers yet; the CLI prints a
        # human-readable sentinel instead of an empty list. Count real rows,
        # and treat zero as a valid fresh-install state (warn, not fail).
        if [ -z "${teams_out}" ] || printf '%s\n' "${teams_out}" | grep -qx 'No teams found\.'; then
            teams=0
        else
            teams="$(printf '%s\n' "${teams_out}" | wc -l | tr -d ' ')"
        fi
        if [ -z "${workers_out}" ] || printf '%s\n' "${workers_out}" | grep -qx 'No workers found\.'; then
            workers=0
        else
            workers="$(printf '%s\n' "${workers_out}" | wc -l | tr -d ' ')"
        fi
        case "${teams}" in ''|*[!0-9]*) teams=0 ;; esac
        case "${workers}" in ''|*[!0-9]*) workers=0 ;; esac
        [ "${teams}" -gt 0 ] || warn "agt get teams returned no rows (fresh install?)"
        [ "${workers}" -gt 0 ] || warn "agt get workers returned no rows (fresh install?)"
    fi

    local soul_set=-1 soul_missing=-1 workers_json=""
    workers_json="$("${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agt get workers -o json 2>/dev/null || true)"
    if [ -n "${workers_json}" ] && printf '%s' "${workers_json}" | grep -q '"soul"'; then
        soul_set="$(printf '%s' "${workers_json}" | grep -o '"soul"' | wc -l | tr -d ' ')"
        soul_missing="$(printf '%s' "${workers_json}" | grep -o '"soul"[[:space:]]*:[[:space:]]*""' | wc -l | tr -d ' ')"
    else
        warn "spec.soul audit skipped: agt does not expose the soul field"
    fi

    local ok="true"
    [ "${#ERR_LIST[@]}" -gt 0 ] && ok="false"

    if [ "${JSON}" = "1" ]; then
        local warnings_json errors_json
        if [ "${#WARN_LIST[@]}" -gt 0 ]; then warnings_json="$(json_list "${WARN_LIST[@]}")"; else warnings_json="[]"; fi
        if [ "${#ERR_LIST[@]}" -gt 0 ]; then errors_json="$(json_list "${ERR_LIST[@]}")"; else errors_json="[]"; fi
        printf '{"ok":%s,"env_file":"%s","data_dir":"%s","data_dir_source":"%s","controller":{"name":"%s","exists":%s,"image":"%s","ports":%s,"mounts":%s,"entrypoint":"%s","network":"%s","restart":"%s","running":%s,"boundary":%s,"unsupported_runtime":%s},"env_drift":%s,"data_model":"%s","mounts":%s,"s3":{"backend":"%s","configured":%s,"bucket":"%s","data_minio_mount":%s,"components":%s,"consistent":%s},"gateway":{"http_code":"%s","ok":%s,"plugin_missing":%s},"docker":{"cmd":"%s"},"disk_free_bytes":%s,"kine_bytes":%s,"workers":{"total":%s,"soul_set":%s,"soul_missing":%s},"teams":%s,"warnings":%s,"errors":%s}\n' \
            "${ok}" "$(json_escape "${ENV_FILE}")" "$(json_escape "${data_dir}")" "${data_source}" \
            "${CONTROLLER_NAME}" "${ctrl_exists}" "$(json_escape "${image}")" "${ports}" "${mounts}" \
            "$(json_escape "${entry}")" "$(json_escape "${net}")" "$(json_escape "${restart}")" "${running}" \
            "${boundary_json}" "${unsupported_runtime_json}" "${env_drift}" \
            "${data_model}" "${mounts_json}" "${s3_backend}" "${s3_configured}" "$(json_escape "${s3_bucket}")" "$([ "${has_data_minio}" = "1" ] && echo true || echo false)" \
            "${storage_components}" "${storage_consistent}" \
            "${gw_code}" "${gw_ok}" "${plugin_missing}" "${DOCKER_CMD}" "${free_bytes}" "${kine_bytes}" "${workers}" "${soul_set}" "${soul_missing}" "${teams}" \
            "${warnings_json}" "${errors_json}"
    else
        log "preflight: env=${ENV_FILE} data_dir=${data_dir} (${data_source})"
        log "controller: exists=${ctrl_exists} running=${running} image=${image} ports=${ports} mounts=${mounts}"
        log "storage: backend=${s3_backend} consistent=${storage_consistent} components=${storage_components}"
        log "docker: ${DOCKER_CMD}; teams=${teams} workers=${workers}"
    fi

    [ "${ok}" = "true" ] && return "${EXIT_OK}"
    return "${EXIT_GATE}"
}

# ---------------------------------------------------------------------------
# plan
# ---------------------------------------------------------------------------
cmd_plan() {
    resolve_paths
    log "AgentTeams safe upgrade plan (P1)"
    log "  env file       : ${ENV_FILE}"
    log "  backup dir     : ${BACKUP_DIR}"
    log "  target version : ${TARGET:-<current>}"
    log "  controller img : ${CONTROLLER_IMAGE:-<current>}"
    log "  1. preflight (read-only)"
    log "  2. backup (kine cold copy + env + image record)"
    log "  3. controller (rename/create/verify + health gate; old container retained)"
    log "  P2: workers (canary) / P3: manager, dashboard, memory"
}

# ---------------------------------------------------------------------------
# backup
# ---------------------------------------------------------------------------
# record_images writes the image inventory used to restore a container later.
#
# The container carries two different image facts:
#   .Config.Image - the reference the container was created with (a tag or a
#                   digest). A tag is mutable: moving it to another cached
#                   image would make an inventory built from it record the
#                   wrong ID/digests.
#   .Image        - the immutable image ID the container actually runs, even
#                   after the tag moved.
# The ID and the digests are therefore resolved from .Image; .Config.Image is
# kept only as the original reference. (Asking a container for .RepoDigests is
# an error, and a container .Id is the container ID, not the image.) Failures
# are propagated: an inventory that silently records an empty reference is
# worse than a failed backup.
record_images() {
    local out="${BACKUP_DIR}/images.txt" name ref imgid inspected digests
    : > "${out}"
    for name in "${CONTROLLER_NAME}" agentteams-manager agentteams-dashboard; do
        container_exists "${name}" || continue
        if ! ref="$("${DOCKER_CMD}" inspect --format '{{.Config.Image}}' "${name}" 2>/dev/null)"; then
            err "cannot read the image reference of container ${name}"
            return 1
        fi
        if [ -z "${ref}" ]; then
            err "container ${name} reports an empty image reference"
            return 1
        fi
        if ! imgid="$("${DOCKER_CMD}" inspect --format '{{.Image}}' "${name}" 2>/dev/null)"; then
            err "cannot read the image ID of container ${name}"
            return 1
        fi
        if [ -z "${imgid}" ]; then
            err "container ${name} reports an empty image ID"
            return 1
        fi
        if ! inspected="$("${DOCKER_CMD}" image inspect --format '{{.Id}}' "${imgid}" 2>/dev/null)"; then
            err "cannot inspect image ${imgid} (ID of ${name})"
            return 1
        fi
        if [ "${inspected}" != "${imgid}" ]; then
            err "image ID mismatch for ${name}: the container reports ${imgid}, image inspect returns ${inspected}"
            return 1
        fi
        if ! digests="$("${DOCKER_CMD}" image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "${imgid}" 2>/dev/null)"; then
            err "cannot read the repository digests of image ${imgid} (ID of ${name})"
            return 1
        fi
        digests="$(printf '%s' "${digests}" | paste -sd, - 2>/dev/null)"
        # A locally built image legitimately has no repository digest.
        [ -n "${digests}" ] || digests="none"
        printf '%s: image=%s id=%s digests=%s\n' "${name}" "${ref}" "${imgid}" "${digests}" >> "${out}"
    done
}

cmd_backup() {
    detect_docker
    resolve_paths

    if [ ! -f "${ENV_FILE}" ]; then
        die "env file not found: ${ENV_FILE}" "${EXIT_GATE}"
    fi
    if ! container_exists "${CONTROLLER_NAME}"; then
        die "controller container not found: ${CONTROLLER_NAME}" "${EXIT_GATE}"
    fi

    if [ "${DRY_RUN}" = "1" ]; then
        log "[dry-run] mkdir -p ${BACKUP_DIR} && chmod 700 ${BACKUP_DIR}"
        log "[dry-run] cp ${ENV_FILE} ${BACKUP_DIR}/agentteams-manager.env"
        log "[dry-run] export container env -> ${BACKUP_DIR}/controller.env (0600)"
        log "[dry-run] ${DOCKER_CMD} stop ${CONTROLLER_NAME}"
        log "[dry-run] ${DOCKER_CMD} cp ${CONTROLLER_NAME}:/data/agentteams-controller/. ${BACKUP_DIR}/kine/"
        log "[dry-run] record image IDs/digests to ${BACKUP_DIR}/images.txt"
        log "[dry-run] ${DOCKER_CMD} start ${CONTROLLER_NAME}"
        log "[dry-run] write state ${STATE_FILE}"
        return "${EXIT_OK}"
    fi
    [ "${YES}" = "1" ] || die "backup requires --yes (or use --dry-run)" "${EXIT_USAGE}"

    mkdir -p "${BACKUP_DIR}" && chmod 700 "${BACKUP_DIR}" || die "cannot create ${BACKUP_DIR}" "${EXIT_GATE}"
    cp "${ENV_FILE}" "${BACKUP_DIR}/agentteams-manager.env" 2>/dev/null || warn "could not copy env file"
    umask 077
    if "${DOCKER_CMD}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${CONTROLLER_NAME}" > "${BACKUP_DIR}/controller.env" 2>/dev/null; then
        chmod 600 "${BACKUP_DIR}/controller.env"
    else
        warn "could not export the controller env to ${BACKUP_DIR}/controller.env"
    fi

    local stopped=0
    if container_running; then
        if ! "${DOCKER_CMD}" stop "${CONTROLLER_NAME}" >/dev/null 2>&1; then
            write_state "backup" "failed" "docker stop failed; the controller was not stopped"
            die "docker stop ${CONTROLLER_NAME} failed; refusing to copy a live kine database" "${EXIT_GATE}"
        fi
        if container_running; then
            write_state "backup" "failed" "controller still running after docker stop"
            die "controller is still running after stop; a cold backup requires a stopped controller - refusing to copy" "${EXIT_GATE}"
        fi
        stopped=1
    fi

    # Once the controller is stopped, any failure below must still try to bring it back.
    recover_after_backup_failure() {
        [ "${stopped}" = "1" ] || return 0
        if ! "${DOCKER_CMD}" start "${CONTROLLER_NAME}" >/dev/null 2>&1; then
            err "controller start FAILED after the aborted backup; start it manually: ${DOCKER_CMD} start ${CONTROLLER_NAME}"
            return 1
        fi
        if ! wait_health; then
            err "controller restarted after the aborted backup but failed the health gate; inspect: ${DOCKER_CMD} logs ${CONTROLLER_NAME}"
            return 1
        fi
        return 0
    }

    mkdir -p "${BACKUP_DIR}/kine"
    if ! "${DOCKER_CMD}" cp "${CONTROLLER_NAME}:/data/agentteams-controller/." "${BACKUP_DIR}/kine/" >/dev/null 2>&1; then
        local rec="recovery ok"
        recover_after_backup_failure || rec="recovery FAILED"
        write_state "backup" "failed" "docker cp kine failed; ${rec}"
        die "docker cp kine failed" "${EXIT_GATE}"
    fi
    if ! record_images; then
        # The controller may already be stopped (a running controller is
        # stopped for the cold copy above). A failed inventory is not a reason
        # to leave it down: run the same recovery/health gate as the cp
        # failure path, then keep the backup status failed.
        local rec="recovery not needed (the controller was not running)"
        if [ "${stopped}" = "1" ]; then
            rec="recovery ok"
            recover_after_backup_failure || rec="recovery FAILED"
        fi
        write_state "backup" "failed" "image inventory failed; ${rec}"
        die "image inventory failed; the kine copy is complete but the recorded images are incomplete" "${EXIT_GATE}"
    fi

    if [ "${stopped}" = "1" ]; then
        if ! "${DOCKER_CMD}" start "${CONTROLLER_NAME}" >/dev/null 2>&1; then
            write_state "backup" "failed" "controller restart failed after backup; controller is DOWN"
            die "controller restart failed after backup; the controller is DOWN - start it manually: ${DOCKER_CMD} start ${CONTROLLER_NAME}" "${EXIT_GATE}"
        fi
        if ! wait_health; then
            write_state "backup" "failed" "controller failed the health gate after backup"
            die "controller did not pass the health gate after backup (kine backup is complete at ${BACKUP_DIR}/kine); inspect: ${DOCKER_CMD} logs ${CONTROLLER_NAME}" "${EXIT_GATE}"
        fi
    fi

    write_state "backup" "done"
    log "backup done: ${BACKUP_DIR}"
    return "${EXIT_OK}"
}

# ---------------------------------------------------------------------------
# controller
# ---------------------------------------------------------------------------
build_run_args() {
    # docker create (no -d); the container is started only after the
    # boundary verify passes.
    RUN_ARGS=(--name "${CONTROLLER_NAME}")
    local net restart
    net="$(inspect_fmt '{{.HostConfig.NetworkMode}}' "${CONTROLLER_NAME}")"
    restart="$(inspect_fmt '{{.HostConfig.RestartPolicy.Name}}' "${CONTROLLER_NAME}")"
    [ -n "${net}" ] && RUN_ARGS+=(--network "${net}")
    [ -n "${restart}" ] && RUN_ARGS+=(--restart "${restart}")
    if [ -n "${EFFECTIVE_ENV_FILE}" ] && { [ -f "${EFFECTIVE_ENV_FILE}" ] || [ "${ENV_FROM_CONTAINER}" = "1" ]; }; then
        RUN_ARGS+=(--env-file "${EFFECTIVE_ENV_FILE}")
    fi

    local p hostip hostport
    # Delimit the fields: an empty HostIp collapsed under whitespace read
    # and shifted the host port into $hostip ("6868::8001"), while println
    # inserts spaces and left a trailing space in $p ("8001/tcp " -> invalid
    # proto). printf + IFS='|' keeps empty fields and exact values.
    while IFS='|' read -r p hostip hostport; do
        [ -n "${p}" ] || continue
        if [ -n "${hostip}" ]; then
            # Keep explicit IPv4/IPv6 wildcards and both dual-stack bindings.
            case "${hostip}" in *:*) hostip="[${hostip}]" ;; esac
            RUN_ARGS+=(-p "${hostip}:${hostport}:${p}")
        elif [ -n "${hostport}" ]; then
            RUN_ARGS+=(-p "${hostport}:${p}")
        else
            RUN_ARGS+=(-p "${p}")
        fi
    done < <(inspect_fmt '{{range $p, $conf := .HostConfig.PortBindings}}{{range $conf}}{{printf "%s|%s|%s\n" $p .HostIp .HostPort}}{{end}}{{end}}' "${CONTROLLER_NAME}")

    local mtype mname msrc mdst mrw mprop mdriver spec
    local tmpfs_keys
    tmpfs_keys="$(inspect_fmt '{{range $k, $v := .HostConfig.Tmpfs}}{{println $k}}{{end}}' "${CONTROLLER_NAME}")"
    while IFS='|' read -r mtype mname msrc mdst mrw mprop mdriver; do
        [ -n "${mdst}" ] || continue
        case "${mtype}" in
            volume)
                spec="type=volume,src=${mname},dst=${mdst}"
                [ "${mrw}" = "false" ] && spec="${spec},readonly"
                [ -n "${mdriver}" ] && spec="${spec},volume-driver=${mdriver}"
                RUN_ARGS+=(--mount "${spec}")
                ;;
            bind)
                case "${msrc}" in
                    *,*) die "bind mount source contains a comma; run the controller step manually: ${msrc}" "${EXIT_GATE}" ;;
                esac
                spec="type=bind,src=${msrc},dst=${mdst}"
                [ "${mrw}" = "false" ] && spec="${spec},readonly"
                [ -n "${mprop}" ] && spec="${spec},bind-propagation=${mprop}"
                RUN_ARGS+=(--mount "${spec}")
                ;;
            tmpfs)
                if printf '%s\n' "${tmpfs_keys}" | grep -qxF -- "${mdst}"; then
                    # re-applied by boundary_run_args from HostConfig.Tmpfs,
                    # which also carries the mount options
                    :
                else
                    # in Mounts but not in HostConfig.Tmpfs: keep the mount
                    # instead of dropping it (no duplicate - boundary_run_args
                    # only emits the Tmpfs entries)
                    RUN_ARGS+=(--mount "type=tmpfs,dst=${mdst}")
                fi
                ;;
            *)
                die "unsupported mount type: ${mtype} at ${mdst}" "${EXIT_GATE}"
                ;;
        esac
    done < <(mount_lines)

    # Security/resource boundary of the current container. Must be computed
    # before the old container is renamed away (it is the inspect source).
    boundary_run_args "${CONTROLLER_NAME}"

    local ep_first="" ep_item
    local ep_rest=()
    local cmd_args=()
    while IFS= read -r ep_item; do
        [ -n "${ep_item}" ] || continue
        if [ -z "${ep_first}" ]; then
            ep_first="${ep_item}"
        else
            ep_rest+=("${ep_item}")
        fi
    done < <(inspect_fmt '{{range .Config.Entrypoint}}{{println .}}{{end}}' "${CONTROLLER_NAME}")
    while IFS= read -r ep_item; do
        [ -n "${ep_item}" ] && cmd_args+=("${ep_item}")
    done < <(inspect_fmt '{{range .Config.Cmd}}{{println .}}{{end}}' "${CONTROLLER_NAME}")

    if [ -n "${ep_first}" ]; then
        RUN_ARGS+=(--entrypoint "${ep_first}")
    fi
    RUN_ARGS+=("${CONTROLLER_IMAGE}")
    if [ "${#ep_rest[@]}" -gt 0 ]; then
        RUN_ARGS+=("${ep_rest[@]}")
    fi
    if [ "${#cmd_args[@]}" -gt 0 ]; then
        RUN_ARGS+=("${cmd_args[@]}")
    fi
}

rollback_controller() {
    log "rolling back controller"
    if [ "${KEEP_FAILED}" = "1" ]; then
        "${DOCKER_CMD}" stop "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        local failed="${CONTROLLER_NAME}-failed-$(date -u +%Y%m%dT%H%M%SZ)"
        if "${DOCKER_CMD}" rename "${CONTROLLER_NAME}" "${failed}" >/dev/null 2>&1; then
            log "kept failed controller as ${failed}"
        else
            "${DOCKER_CMD}" rm "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        fi
    else
        "${DOCKER_CMD}" stop "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        "${DOCKER_CMD}" rm "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
    fi
    if ! "${DOCKER_CMD}" rename "${OLD_NAME}" "${CONTROLLER_NAME}" >/dev/null 2>&1; then
        CONTROLLER_IMAGE="${OLD_IMAGE:-${CONTROLLER_IMAGE}}"
        write_state "controller" "rollback_failed"
        die "rollback failed: cannot rename ${OLD_NAME} back" "${EXIT_ROLLBACK}"
    fi
    "${DOCKER_CMD}" start "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
    if wait_health; then
        CONTROLLER_IMAGE="${OLD_IMAGE:-${CONTROLLER_IMAGE}}"
        write_state "controller" "rolled_back"
        log "rollback done: old controller is healthy"
        exit "${EXIT_GATE}"
    fi
    CONTROLLER_IMAGE="${OLD_IMAGE:-${CONTROLLER_IMAGE}}"
    write_state "controller" "rollback_failed"
    die "rollback failed: old controller did not pass the health gate" "${EXIT_ROLLBACK}"
}

cmd_controller() {
    detect_docker
    resolve_paths

    [ -n "${CONTROLLER_IMAGE}" ] || die "--controller-image is required" "${EXIT_USAGE}"
    if [ -n "${HIGRESS_BACKFILL_DIR}" ]; then
        [ -d "${HIGRESS_BACKFILL_DIR}" ] || die "higress backfill dir not found: ${HIGRESS_BACKFILL_DIR}" "${EXIT_GATE}"
        if ! find "${HIGRESS_BACKFILL_DIR}" -name plugin.wasm 2>/dev/null | grep -q .; then
            die "higress backfill dir contains no plugin.wasm: ${HIGRESS_BACKFILL_DIR}" "${EXIT_GATE}"
        fi
    fi
    if [ "${ENV_FROM_CONTAINER}" = "1" ]; then
        EFFECTIVE_ENV_FILE="${BACKUP_DIR}/controller.env"
        ENV_SOURCE="container"
    else
        EFFECTIVE_ENV_FILE="${ENV_FILE}"
        ENV_SOURCE="file"
        OLD_IMAGE=""
        [ -f "${ENV_FILE}" ] || die "env file not found: ${ENV_FILE}" "${EXIT_GATE}"
    fi
    container_exists "${CONTROLLER_NAME}" || die "controller container not found: ${CONTROLLER_NAME}" "${EXIT_GATE}"

    local old_image ports mounts
    old_image="$(inspect_fmt '{{.Config.Image}}' "${CONTROLLER_NAME}")"
    OLD_IMAGE="${old_image}"
    ports="$(ports_count)"
    mounts="$(mounts_count)"
    case "${ports}" in ''|*[!0-9]*) ports=0 ;; esac
    case "${mounts}" in ''|*[!0-9]*) mounts=0 ;; esac
    # prepare-only creates the container just to verify the boundary, so the
    # shape guards do not apply to containers without ports/mounts
    if [ "${PREPARE_ONLY}" != "1" ]; then
        if [ "${ports}" -eq 0 ]; then
            die "unsupported controller shape: no published ports; run the controller step manually" "${EXIT_GATE}"
        fi
        if [ "${mounts}" -eq 0 ]; then
            die "unsupported controller shape: no mounts; run the controller step manually" "${EXIT_GATE}"
        fi
    fi

    if [ "${ENV_FROM_CONTAINER}" = "1" ]; then
        if [ "${DRY_RUN}" = "1" ]; then
            log "[dry-run] export container env -> ${EFFECTIVE_ENV_FILE} (0600)"
        else
            mkdir -p "${BACKUP_DIR}" && chmod 700 "${BACKUP_DIR}" || die "cannot create ${BACKUP_DIR}" "${EXIT_GATE}"
            umask 077
            "${DOCKER_CMD}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${CONTROLLER_NAME}" > "${EFFECTIVE_ENV_FILE}" 2>/dev/null \
                || die "cannot export the controller env" "${EXIT_GATE}"
            chmod 600 "${EFFECTIVE_ENV_FILE}"
        fi
    elif [ "${ALLOW_ENV_DRIFT}" != "1" ]; then
        local ck fk
        ck="$(inspect_fmt '{{len .Config.Env}}' "${CONTROLLER_NAME}")"
        case "${ck}" in ''|*[!0-9]*) ck=0 ;; esac
        fk="$(grep -c '^[A-Za-z_][A-Za-z0-9_]*=' "${ENV_FILE}" 2>/dev/null || true)"
        case "${fk}" in ''|*[!0-9]*) fk=0 ;; esac
        if [ "${ck}" -gt 0 ] && [ "${fk}" -gt 0 ] && [ "${ck}" -ne "${fk}" ]; then
            die "env drift: container=${ck} env-file=${fk}; use --env-from-container (recommended) or --allow-env-drift" "${EXIT_GATE}"
        fi
    fi

    # Refuse before anything is renamed or stopped: a rebuild would silently
    # drop these non-default runtime settings.
    local unsupported_names
    unsupported_names="$(unsupported_boundary "${CONTROLLER_NAME}")"
    if [ -n "${unsupported_names}" ]; then
        die "unsupported non-default runtime settings: ${unsupported_names}; refusing to upgrade (they would be dropped) - preserve them manually or clear them first" "${EXIT_GATE}"
    fi

    OLD_NAME="${CONTROLLER_NAME}-$(printf '%s' "${old_image}" | tr '/:' '__')-old"
    if container_exists "${OLD_NAME}"; then
        OLD_NAME="${OLD_NAME}-$(date -u +%Y%m%dT%H%M%SZ)"
    fi

    build_run_args

    if [ "${DRY_RUN}" = "1" ]; then
        log "[dry-run] ${DOCKER_CMD} rename ${CONTROLLER_NAME} ${OLD_NAME}"
        log "[dry-run] ${DOCKER_CMD} create ${RUN_ARGS[*]}"
        log "[dry-run] boundary verify ${OLD_NAME} ${CONTROLLER_NAME}"
        if [ "${PREPARE_ONLY}" = "1" ]; then
            log "[dry-run] ${DOCKER_CMD} rm -f ${CONTROLLER_NAME}"
            log "[dry-run] ${DOCKER_CMD} rename ${OLD_NAME} ${CONTROLLER_NAME}"
        else
            log "[dry-run] ${DOCKER_CMD} stop ${OLD_NAME}"
            log "[dry-run] ${DOCKER_CMD} start ${CONTROLLER_NAME}"
        fi
        if [ -n "${HIGRESS_BACKFILL_DIR}" ]; then
            log "[dry-run] docker cp ${HIGRESS_BACKFILL_DIR}/. ${CONTROLLER_NAME}:/usr/share/nginx/html/plugins/"
            log "[dry-run] docker exec ${CONTROLLER_NAME} pkill envoy; docker restart ${CONTROLLER_NAME}"
        fi
        log "[dry-run] health gate: healthz + agt get teams/workers + logs panic|fatal=0"
        log "[dry-run] on failure: stop/rm new, rename old back, start, health-gate old"
        return "${EXIT_OK}"
    fi
    [ "${YES}" = "1" ] || die "controller requires --yes (or use --dry-run)" "${EXIT_USAGE}"

    # Rename first and let the old container keep running until the new one
    # is created and boundary-verified: a create/verify failure then costs no
    # downtime and the recovery is just a rename back.
    if ! "${DOCKER_CMD}" rename "${CONTROLLER_NAME}" "${OLD_NAME}" >/dev/null 2>&1; then
        die "cannot rename the old controller; nothing changed" "${EXIT_GATE}"
    fi

    local create_log="${BACKUP_DIR}/controller-create.log"
    mkdir -p "$(dirname "${create_log}")" 2>/dev/null || true
    if ! "${DOCKER_CMD}" create "${RUN_ARGS[@]}" >"${create_log}" 2>&1; then
        cat "${create_log}" >&2
        "${DOCKER_CMD}" rename "${OLD_NAME}" "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        die "cannot create the new controller container; old controller restored as ${CONTROLLER_NAME} (create log: ${create_log})" "${EXIT_GATE}"
    fi

    if ! boundary_verify "${OLD_NAME}" "${CONTROLLER_NAME}"; then
        "${DOCKER_CMD}" rm -f "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        "${DOCKER_CMD}" rename "${OLD_NAME}" "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        die "boundary verify failed (mismatches logged above); old controller restored as ${CONTROLLER_NAME}" "${EXIT_GATE}"
    fi

    if [ "${PREPARE_ONLY}" = "1" ]; then
        log "boundary preserved: $(boundary_summary_keys "${CONTROLLER_NAME}")"
        "${DOCKER_CMD}" rm -f "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        if ! "${DOCKER_CMD}" rename "${OLD_NAME}" "${CONTROLLER_NAME}" >/dev/null 2>&1; then
            die "prepare-only: cannot rename the old controller back" "${EXIT_ROLLBACK}"
        fi
        exit "${EXIT_OK}"
    fi

    "${DOCKER_CMD}" stop "${OLD_NAME}" >/dev/null 2>&1 || true
    if ! "${DOCKER_CMD}" start "${CONTROLLER_NAME}" >/dev/null 2>&1; then
        rollback_controller
    fi
    if [ -n "${HIGRESS_BACKFILL_DIR}" ]; then
        if ! "${DOCKER_CMD}" cp "${HIGRESS_BACKFILL_DIR}/." "${CONTROLLER_NAME}:/usr/share/nginx/html/plugins/" >/dev/null 2>&1; then
            warn "Higress plugin backfill copy failed"
            rollback_controller
        fi
        "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" pkill envoy >/dev/null 2>&1 || true
        "${DOCKER_CMD}" restart "${CONTROLLER_NAME}" >/dev/null 2>&1 || true
        log "Higress plugin backfill applied from ${HIGRESS_BACKFILL_DIR}; controller restarted"
    fi
    if wait_health; then
        if [ "${ALLOW_GATEWAY_DOWN}" = "1" ]; then
            local gw_code
            gw_code="$(gateway_http)"
            [ "${gw_code}" = "000" ] && warn "gateway data plane 8080/v1/models=000; continuing because --allow-gateway-down"
            write_state "controller" "done"
            log "controller upgraded: ${CONTROLLER_IMAGE}; old container kept as ${OLD_NAME}"
            log "after the upgrade, the first console open from a non-localhost entry may need a one-time device approval: run 'docker exec agentteams-manager openclaw devices list' to read the pending requestId, then 'docker exec agentteams-manager openclaw devices approve <requestId>' (--latest only previews and exits 1); the localhost entry is unaffected"
            log "升级后首次从非 localhost 入口打开控制台可能需要一次性设备审批：先 'docker exec agentteams-manager openclaw devices list' 取得待批 requestId，再 'docker exec agentteams-manager openclaw devices approve <requestId>'（--latest 仅预览且退出 1）；localhost 入口不受影响"
            return "${EXIT_OK}"
        fi
        if wait_gateway; then
            write_state "controller" "done"
            log "controller upgraded: ${CONTROLLER_IMAGE}; old container kept as ${OLD_NAME}"
            log "after the upgrade, the first console open from a non-localhost entry may need a one-time device approval: run 'docker exec agentteams-manager openclaw devices list' to read the pending requestId, then 'docker exec agentteams-manager openclaw devices approve <requestId>' (--latest only previews and exits 1); the localhost entry is unaffected"
            log "升级后首次从非 localhost 入口打开控制台可能需要一次性设备审批：先 'docker exec agentteams-manager openclaw devices list' 取得待批 requestId，再 'docker exec agentteams-manager openclaw devices approve <requestId>'（--latest 仅预览且退出 1）；localhost 入口不受影响"
            return "${EXIT_OK}"
        fi
        warn "gateway data plane 8080/v1/models=000; rolling back (use --allow-gateway-down to override)"
        rollback_controller
    fi
    rollback_controller
}

# ---------------------------------------------------------------------------
# explicit migration mode (command: migrate)
#
# Read-only preflight + report hashes + JSON run state. Tools run inside the
# service container so its environment supplies the DSNs/Matrix settings; no
# env value is ever printed or written to the host reports. Nothing here is
# called by the normal upgrade commands.
# ---------------------------------------------------------------------------
migrate_now() {
    date -u +%Y-%m-%dT%H:%M:%SZ
}

migrate_sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" 2>/dev/null | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" 2>/dev/null | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
        openssl dgst -sha256 "$1" 2>/dev/null | sed 's/^.*= //'
    else
        return 1
    fi
}

migrate_sha256_text() {
    if command -v sha256sum >/dev/null 2>&1; then
        printf '%s' "$1" | sha256sum | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        printf '%s' "$1" | shasum -a 256 | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
        printf '%s' "$1" | openssl dgst -sha256 | sed 's/^.*= //'
    else
        return 1
    fi
}

migrate_json_int() {
    sed -n 's/.*"'"$2"'": *\([0-9][0-9]*\).*/\1/p' "$1" 2>/dev/null | head -n 1
}

migrate_json_bool() {
    sed -n 's/.*"'"$2"'": *\(true\|false\).*/\1/p' "$1" 2>/dev/null | head -n 1
}

migrate_state_str() {
    sed -n 's/.*"'"$2"'": *"\([^"]*\)".*/\1/p' "$1" 2>/dev/null | head -n 1
}

migrate_state_int() {
    sed -n 's/.*"'"$2"'": *\([0-9][0-9]*\).*/\1/p' "$1" 2>/dev/null | head -n 1
}

migrate_container_running() {
    [ "$(inspect_fmt '{{.State.Running}}' "$1")" = "true" ]
}

# Read one container environment value. The caller must only use this for
# non-secret values (URLs and boolean switches); DSN/token presence is checked
# with migrate_env_nonempty, which never stores the value.
migrate_container_env_value() {
    inspect_fmt '{{range .Config.Env}}{{println .}}{{end}}' "$1" \
        | grep "^$2=" 2>/dev/null | head -n 1 | cut -d= -f2-
}

migrate_env_nonempty() {
    inspect_fmt '{{range .Config.Env}}{{println .}}{{end}}' "$1" \
        | grep -q "^$2=." 2>/dev/null
}

migrate_url_host() {
    local u="$1"
    u="${u#*://}"
    u="${u%%/*}"
    u="${u##*@}"
    case "${u}" in
        \[*\]:*) u="${u%%]:*}"; u="${u#[}" ;;
        \[*\]) u="${u#[}"; u="${u%]}" ;;
        *:*) u="${u%%:*}" ;;
    esac
    printf '%s' "${u}"
}

migrate_is_truthy() {
    case "$(printf '%s' "$1" | tr 'A-Z' 'a-z')" in
        1|true|yes|on) return 0 ;;
        *) return 1 ;;
    esac
}

migrate_valid_name() {
    case "$1" in
        ''|-*|.*|*[!A-Za-z0-9_.-]*) return 1 ;;
        *) return 0 ;;
    esac
}

migrate_binary_present() {
    "${DOCKER_CMD}" exec "$1" test -x "/usr/local/bin/$2" >/dev/null 2>&1
}

migrate_add_tmp() {
    case " ${MIGRATE_CONTAINER_TMP} " in
        *" $1 "*) ;;
        *) MIGRATE_CONTAINER_TMP="${MIGRATE_CONTAINER_TMP}${MIGRATE_CONTAINER_TMP:+ }$1" ;;
    esac
}

migrate_cleanup_container_temps() {
    [ -n "${MIGRATE_CONTAINER_TMP:-}" ] || return 0
    [ -n "${DOCKER_CMD:-}" ] || return 0
    local p
    for p in ${MIGRATE_CONTAINER_TMP}; do
        "${DOCKER_CMD}" exec "${MIGRATE_SERVICE_CONTAINER}" rm -f "$p" >/dev/null 2>&1 || true
    done
    MIGRATE_CONTAINER_TMP=""
}

migrate_write_state() {
    [ -n "${MIGRATE_STATE_FILE}" ] || return 0
    MIGRATE_UPDATED_AT="$(migrate_now)"
    local tmp="${MIGRATE_STATE_FILE}.tmp.$$"
    local skip_b="false" create_b="false" accept_b="false"
    local allow_b="false" maint_b="false" backup_b="false"
    if [ "${MIGRATE_SKIP_ROOMS}" = "1" ]; then skip_b="true"; fi
    if [ "${MIGRATE_CREATE_ROOMS}" = "1" ]; then create_b="true"; fi
    if [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" = "1" ]; then accept_b="true"; fi
    if [ "${MIGRATE_ALLOW_CUTOVER}" = "1" ]; then allow_b="true"; fi
    if [ "${MIGRATE_MAINTENANCE_ACK}" = "1" ]; then maint_b="true"; fi
    if [ "${MIGRATE_BACKUP_ACK}" = "1" ]; then backup_b="true"; fi
    {
        printf '{\n'
        printf '  "schema": 1,\n'
        printf '  "run_id": "%s",\n' "$(json_escape "${MIGRATE_RUN_ID}")"
        printf '  "command": "migrate",\n'
        printf '  "attempt": %s,\n' "${MIGRATE_ATTEMPT}"
        printf '  "mode": "%s",\n' "$(json_escape "${MIGRATE_MODE}")"
        printf '  "status": "%s",\n' "$(json_escape "${MIGRATE_STATUS}")"
        printf '  "phase": "%s",\n' "$(json_escape "${MIGRATE_PHASE}")"
        printf '  "detail": "%s",\n' "$(json_escape "${MIGRATE_DETAIL}")"
        printf '  "input_fingerprint": "%s",\n' "$(json_escape "${MIGRATE_INPUT_FINGERPRINT}")"
        printf '  "service_container": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_CONTAINER}")"
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "service_image": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_IMAGE}")"
        printf '  "service_image_id": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_IMAGE_ID}")"
        printf '  "controller_image": "%s",\n' "$(json_escape "${MIGRATE_CONTROLLER_IMAGE}")"
        printf '  "service_running": %s,\n' "${MIGRATE_SERVICE_RUNNING}"
        printf '  "controller_running": %s,\n' "${MIGRATE_CONTROLLER_RUNNING}"
        printf '  "started_at": "%s",\n' "$(json_escape "${MIGRATE_STARTED_AT}")"
        printf '  "first_started_at": "%s",\n' "$(json_escape "${MIGRATE_FIRST_STARTED_AT}")"
        printf '  "updated_at": "%s",\n' "$(json_escape "${MIGRATE_UPDATED_AT}")"
        printf '  "backup_path": "%s",\n' "$(json_escape "${MIGRATE_BACKUP_PATH}")"
        printf '  "maintenance_ack": %s,\n' "${maint_b}"
        printf '  "backup_ack": %s,\n' "${backup_b}"
        printf '  "allow_cutover": %s,\n' "${allow_b}"
        printf '  "skip_rooms": %s,\n' "${skip_b}"
        printf '  "create_rooms": %s,\n' "${create_b}"
        printf '  "accept_needs_owner": %s,\n' "${accept_b}"
        printf '  "cutover_enabled": %s,\n' "${MIGRATE_CUTOVER}"
        printf '  "owner_map": "%s",\n' "$(json_escape "${MIGRATE_OWNER_MAP}")"
        printf '  "owner_map_sha256": "%s",\n' "$(json_escape "${MIGRATE_OWNER_MAP_SHA}")"
        printf '  "exclude_projects": "%s",\n' "$(json_escape "${MIGRATE_EXCLUDE_PROJECTS}")"
        printf '  "phases": {\n'
        printf '    "preflight": {"status": "%s", "report": "%s", "sha256": "%s"},\n' \
            "$(json_escape "${MIGRATE_PREFLIGHT_STATUS}")" "$(json_escape "${MIGRATE_PREFLIGHT_REPORT}")" "$(json_escape "${MIGRATE_PREFLIGHT_SHA}")"
        printf '    "room_dryrun": {"status": "%s", "report": "%s", "sha256": "%s"},\n' \
            "$(json_escape "${MIGRATE_ROOM_DRYRUN_STATUS}")" "$(json_escape "${MIGRATE_ROOM_DRYRUN_REPORT}")" "$(json_escape "${MIGRATE_ROOM_DRYRUN_SHA}")"
        printf '    "room_apply": {"status": "%s", "report": "%s", "sha256": "%s"},\n' \
            "$(json_escape "${MIGRATE_ROOM_APPLY_STATUS}")" "$(json_escape "${MIGRATE_ROOM_APPLY_REPORT}")" "$(json_escape "${MIGRATE_ROOM_APPLY_SHA}")"
        printf '    "acl_dryrun": {"status": "%s", "report": "%s", "sha256": "%s"},\n' \
            "$(json_escape "${MIGRATE_ACL_DRYRUN_STATUS}")" "$(json_escape "${MIGRATE_ACL_DRYRUN_REPORT}")" "$(json_escape "${MIGRATE_ACL_DRYRUN_SHA}")"
        printf '    "acl_apply": {"status": "%s", "report": "%s", "sha256": "%s"}\n' \
            "$(json_escape "${MIGRATE_ACL_APPLY_STATUS}")" "$(json_escape "${MIGRATE_ACL_APPLY_REPORT}")" "$(json_escape "${MIGRATE_ACL_APPLY_SHA}")"
        printf '  },\n'
        printf '  "summary": {\n'
        printf '    "room": {"dryrun_projects": %s, "dryrun_tasks": %s, "dryrun_bindings": %s, "dryrun_orphan_tasks": %s, "dryrun_actions": %s, "apply_created_rooms": %s},\n' \
            "${MIGRATE_ROOM_DRYRUN_PROJECTS}" "${MIGRATE_ROOM_DRYRUN_TASKS}" "${MIGRATE_ROOM_DRYRUN_BINDINGS}" \
            "${MIGRATE_ROOM_DRYRUN_ORPHANS}" "${MIGRATE_ROOM_DRYRUN_ACTIONS}" "${MIGRATE_ROOM_APPLY_CREATED}"
        printf '    "acl": {"dryrun_projects": %s, "dryrun_actions": %s, "dryrun_needs_owner": %s, "dryrun_needs_team": %s, "apply_needs_owner": %s, "apply_needs_team": %s}\n' \
            "${MIGRATE_ACL_DRYRUN_PROJECTS}" "${MIGRATE_ACL_DRYRUN_ACTIONS}" "${MIGRATE_ACL_DRYRUN_NEEDS_OWNER}" \
            "${MIGRATE_ACL_DRYRUN_NEEDS_TEAM}" "${MIGRATE_ACL_APPLY_NEEDS_OWNER}" "${MIGRATE_ACL_APPLY_NEEDS_TEAM}"
        printf '  }\n'
        printf '}\n'
    } > "${tmp}" || return 1
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${MIGRATE_STATE_FILE}" || return 1
}

migrate_finish_fail() {
    local status="$1" detail="$2" code="${3:-$EXIT_GATE}"
    MIGRATE_STATUS="${status}"
    MIGRATE_DETAIL="${detail}"
    migrate_write_state || true
    log "ERROR: ${detail}"
    if [ "${JSON}" = "1" ] && [ -f "${MIGRATE_STATE_FILE}" ]; then
        cat "${MIGRATE_STATE_FILE}"
    fi
    exit "${code}"
}

migrate_fail() {
    migrate_finish_fail "failed" "$1" "${2:-$EXIT_GATE}"
}

migrate_gate_fail() {
    migrate_finish_fail "blocked" "$1" "${2:-$EXIT_GATE}"
}

migrate_validate_flags() {
    if [ "${MIGRATE_APPLY}" = "1" ]; then
        if [ "${DRY_RUN}" = "1" ]; then
            die "usage: --apply and --dry-run are mutually exclusive" "${EXIT_USAGE}"
        fi
        if [ "${YES}" != "1" ]; then
            die "usage: --apply requires explicit --yes" "${EXIT_USAGE}"
        fi
        if [ "${MIGRATE_MAINTENANCE_ACK}" != "1" ]; then
            die "usage: --apply requires --maintenance-ack (Manager/Workers/legacy writers frozen)" "${EXIT_USAGE}"
        fi
        if [ "${MIGRATE_BACKUP_ACK}" != "1" ]; then
            die "usage: --apply requires --backup-ack (S3/Controller/Matrix/Service-DB backups complete)" "${EXIT_USAGE}"
        fi
        if [ -z "${MIGRATE_BACKUP_PATH}" ]; then
            die "usage: --apply requires --backup-path DIR" "${EXIT_USAGE}"
        fi
    fi
    if [ "${MIGRATE_SKIP_ROOMS}" = "1" ] && [ "${MIGRATE_CREATE_ROOMS}" = "1" ]; then
        die "usage: --skip-rooms cannot be combined with --create-rooms" "${EXIT_USAGE}"
    fi
    if ! migrate_valid_name "${MIGRATE_SERVICE_CONTAINER}"; then
        die "usage: invalid --service-container name" "${EXIT_USAGE}"
    fi
    if ! migrate_valid_name "${CONTROLLER_NAME}"; then
        die "usage: invalid --controller-name" "${EXIT_USAGE}"
    fi
    if [ -n "${MIGRATE_OWNER_MAP}" ]; then
        if [ ! -f "${MIGRATE_OWNER_MAP}" ] || [ ! -r "${MIGRATE_OWNER_MAP}" ]; then
            die "usage: --owner-map file not found or unreadable: ${MIGRATE_OWNER_MAP}" "${EXIT_USAGE}"
        fi
        local mapdir mapbase
        mapdir="$(dirname "${MIGRATE_OWNER_MAP}")"
        mapbase="$(basename "${MIGRATE_OWNER_MAP}")"
        if ! MIGRATE_OWNER_MAP="$(cd "${mapdir}" 2>/dev/null && pwd)/${mapbase}"; then
            die "usage: cannot resolve --owner-map path: ${MIGRATE_OWNER_MAP}" "${EXIT_USAGE}"
        fi
    fi
    if [ -n "${MIGRATE_EXCLUDE_PROJECTS}" ]; then
        case "${MIGRATE_EXCLUDE_PROJECTS}" in
            *$'\n'*) die "usage: --exclude-projects must be a single comma-separated value" "${EXIT_USAGE}" ;;
        esac
    fi
    if [ -n "${MIGRATE_BACKUP_PATH}" ]; then
        if [ ! -d "${MIGRATE_BACKUP_PATH}" ]; then
            die "usage: --backup-path is not an existing directory: ${MIGRATE_BACKUP_PATH}" "${EXIT_USAGE}"
        fi
    fi
}

migrate_prepare_paths() {
    umask 077
    if [ -z "${MIGRATE_REPORT_DIR}" ]; then
        MIGRATE_REPORT_DIR="${HOME:-${TMPDIR:-/tmp}}/agentteams-migration-runs/$(date -u +%Y%m%dT%H%M%SZ)-$$"
    fi
    mkdir -p "${MIGRATE_REPORT_DIR}" || die "cannot create report dir: ${MIGRATE_REPORT_DIR}" "${EXIT_GATE}"
    chmod 700 "${MIGRATE_REPORT_DIR}" 2>/dev/null || true
    if ! MIGRATE_REPORT_DIR="$(cd "${MIGRATE_REPORT_DIR}" && pwd)"; then
        die "cannot resolve report dir: ${MIGRATE_REPORT_DIR}" "${EXIT_GATE}"
    fi
    MIGRATE_STATE_FILE="${MIGRATE_REPORT_DIR}/state.json"
    if [ -z "${LOG_FILE}" ]; then
        LOG_FILE="${MIGRATE_REPORT_DIR}/migrate.log"
    fi
    if [ -n "${MIGRATE_BACKUP_PATH}" ]; then
        if ! MIGRATE_BACKUP_PATH="$(cd "${MIGRATE_BACKUP_PATH}" && pwd)"; then
            die "cannot resolve --backup-path: ${MIGRATE_BACKUP_PATH}" "${EXIT_USAGE}"
        fi
    fi
}

migrate_compute_fingerprint() {
    local owner_hash=""
    if [ -n "${MIGRATE_OWNER_MAP}" ]; then
        owner_hash="$(migrate_sha256_file "${MIGRATE_OWNER_MAP}")" || die "cannot hash --owner-map" "${EXIT_GATE}"
    fi
    MIGRATE_OWNER_MAP_SHA="${owner_hash}"
    local text="schema=1|service=${MIGRATE_SERVICE_CONTAINER}|controller=${CONTROLLER_NAME}|skip_rooms=${MIGRATE_SKIP_ROOMS}|create_rooms=${MIGRATE_CREATE_ROOMS}|owner_map_sha=${owner_hash}|exclude_projects=${MIGRATE_EXCLUDE_PROJECTS}"
    MIGRATE_INPUT_FINGERPRINT="$(migrate_sha256_text "${text}")" || die "cannot compute input fingerprint" "${EXIT_GATE}"
}

migrate_check_existing_state() {
    [ -f "${MIGRATE_STATE_FILE}" ] || return 0
    local prev_fp prev_mode prev_attempt prev_run prev_started
    prev_fp="$(migrate_state_str "${MIGRATE_STATE_FILE}" input_fingerprint)"
    case "${prev_fp}" in
        ''|*[!0-9a-f]*) die "refusing to reuse ${MIGRATE_STATE_FILE}: not a migration run state; use a new --report-dir" "${EXIT_GATE}" ;;
    esac
    if [ "${prev_fp}" != "${MIGRATE_INPUT_FINGERPRINT}" ]; then
        die "refusing to reuse ${MIGRATE_STATE_FILE}: migration inputs changed; use a new --report-dir" "${EXIT_GATE}"
    fi
    prev_mode="$(migrate_state_str "${MIGRATE_STATE_FILE}" mode)"
    case "${prev_mode}" in
        dry-run|apply) ;;
        *) die "refusing to reuse ${MIGRATE_STATE_FILE}: missing run mode; use a new --report-dir" "${EXIT_GATE}" ;;
    esac
    if [ "${prev_mode}" = "apply" ] && [ "${MIGRATE_APPLY}" != "1" ]; then
        die "report dir already contains an apply run: ${MIGRATE_REPORT_DIR}; use a new --report-dir for read-only review" "${EXIT_GATE}"
    fi
    prev_attempt="$(migrate_state_int "${MIGRATE_STATE_FILE}" attempt)"
    case "${prev_attempt}" in ''|*[!0-9]*) prev_attempt=1 ;; esac
    MIGRATE_ATTEMPT=$((prev_attempt + 1))
    prev_run="$(migrate_state_str "${MIGRATE_STATE_FILE}" run_id)"
    [ -n "${prev_run}" ] && MIGRATE_RUN_ID="${prev_run}"
    prev_started="$(migrate_state_str "${MIGRATE_STATE_FILE}" started_at)"
    [ -n "${prev_started}" ] && MIGRATE_FIRST_STARTED_AT="${prev_started}"
}

migrate_init_state() {
    local now
    now="$(migrate_now)"
    MIGRATE_STARTED_AT="${now}"
    [ -n "${MIGRATE_FIRST_STARTED_AT}" ] || MIGRATE_FIRST_STARTED_AT="${now}"
    if [ -z "${MIGRATE_RUN_ID}" ]; then
        MIGRATE_RUN_ID="$(date -u +%Y%m%dT%H%M%SZ)-$$"
    fi
    if [ "${MIGRATE_APPLY}" = "1" ]; then MIGRATE_MODE="apply"; else MIGRATE_MODE="dry-run"; fi
    MIGRATE_STATUS="running"
    MIGRATE_PHASE="init"
    MIGRATE_DETAIL=""
    if [ "${MIGRATE_APPLY}" != "1" ]; then
        MIGRATE_ROOM_APPLY_STATUS="skipped"
        MIGRATE_ACL_APPLY_STATUS="skipped"
    fi
    if [ "${MIGRATE_SKIP_ROOMS}" = "1" ]; then
        MIGRATE_ROOM_DRYRUN_STATUS="skipped"
        MIGRATE_ROOM_APPLY_STATUS="skipped"
    fi
    migrate_write_state || die "cannot write migration run state: ${MIGRATE_STATE_FILE}" "${EXIT_GATE}"
}

migrate_detect_runtime() {
    if [ -n "${AGENTTEAMS_CONTAINER_CMD:-}" ]; then
        if ! command -v "${AGENTTEAMS_CONTAINER_CMD}" >/dev/null 2>&1; then
            migrate_fail "AGENTTEAMS_CONTAINER_CMD not found: ${AGENTTEAMS_CONTAINER_CMD}"
        fi
        DOCKER_CMD="${AGENTTEAMS_CONTAINER_CMD}"
    elif command -v docker >/dev/null 2>&1; then
        DOCKER_CMD="docker"
    elif command -v podman >/dev/null 2>&1; then
        DOCKER_CMD="podman"
    else
        migrate_fail "neither docker nor podman found"
    fi
    if ! "${DOCKER_CMD}" info >/dev/null 2>&1; then
        migrate_fail "container runtime is not running: ${DOCKER_CMD}"
    fi
}

migrate_write_preflight_report() {
    local report="${MIGRATE_REPORT_DIR}/preflight.json"
    local tmp="${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(migrate_now)"
        printf '  "mode": "%s",\n' "$(json_escape "${MIGRATE_MODE}")"
        printf '  "service_container": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_CONTAINER}")"
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "service_image": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_IMAGE}")"
        printf '  "service_image_id": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_IMAGE_ID}")"
        printf '  "controller_image": "%s",\n' "$(json_escape "${MIGRATE_CONTROLLER_IMAGE}")"
        printf '  "service_running": %s,\n' "${MIGRATE_SERVICE_RUNNING}"
        printf '  "controller_running": %s,\n' "${MIGRATE_CONTROLLER_RUNNING}"
        printf '  "binaries": {"project_room_migrate": %s, "project_acl_migrate": %s, "legacy_corpus_merge": %s, "agentteams_import": %s},\n' \
            "${MIGRATE_BIN_ROOM}" "${MIGRATE_BIN_ACL}" "${MIGRATE_BIN_LEGACY}" "${MIGRATE_BIN_IMPORT}"
        printf '  "env_present": {"work_dsn": %s, "res_dsn": %s, "matrix_url": %s, "matrix_admin_token": %s},\n' \
            "${MIGRATE_ENV_WORK}" "${MIGRATE_ENV_RES}" "${MIGRATE_ENV_MATRIX_URL}" "${MIGRATE_ENV_MATRIX_TOKEN}"
        printf '  "service_controller_url_host": "%s",\n' "$(json_escape "${MIGRATE_CONTROLLER_URL_HOST}")"
        printf '  "controller_service_url_host": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_URL_HOST}")"
        printf '  "cutover_enabled": %s,\n' "${MIGRATE_CUTOVER}"
        printf '  "allow_cutover": %s,\n' "$([ "${MIGRATE_ALLOW_CUTOVER}" = "1" ] && printf true || printf false)"
        printf '  "skip_rooms": %s,\n' "$([ "${MIGRATE_SKIP_ROOMS}" = "1" ] && printf true || printf false)"
        printf '  "create_rooms": %s,\n' "$([ "${MIGRATE_CREATE_ROOMS}" = "1" ] && printf true || printf false)"
        printf '  "accept_needs_owner": %s,\n' "$([ "${MIGRATE_ACCEPT_NEEDS_OWNER}" = "1" ] && printf true || printf false)"
        printf '  "maintenance_ack": %s,\n' "$([ "${MIGRATE_MAINTENANCE_ACK}" = "1" ] && printf true || printf false)"
        printf '  "backup_ack": %s,\n' "$([ "${MIGRATE_BACKUP_ACK}" = "1" ] && printf true || printf false)"
        printf '  "backup_path": "%s",\n' "$(json_escape "${MIGRATE_BACKUP_PATH}")"
        printf '  "owner_map": "%s",\n' "$(json_escape "${MIGRATE_OWNER_MAP}")"
        printf '  "owner_map_sha256": "%s",\n' "$(json_escape "${MIGRATE_OWNER_MAP_SHA}")"
        printf '  "exclude_projects": "%s"\n' "$(json_escape "${MIGRATE_EXCLUDE_PROJECTS}")"
        printf '}\n'
    } > "${tmp}" || return 1
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${report}" || return 1
    MIGRATE_PREFLIGHT_REPORT="preflight.json"
    MIGRATE_PREFLIGHT_SHA="$(migrate_sha256_file "${report}")" || return 1
    case "${MIGRATE_PREFLIGHT_SHA}" in ''|*[!0-9a-f]*) return 1 ;; esac
}

migrate_preflight() {
    MIGRATE_PHASE="preflight"
    local svc="${MIGRATE_SERVICE_CONTAINER}" ctrl="${CONTROLLER_NAME}"
    if ! container_exists "${svc}"; then
        migrate_fail "service container not found: ${svc}"
    fi
    if ! container_exists "${ctrl}"; then
        migrate_fail "controller container not found: ${ctrl}"
    fi
    if migrate_container_running "${svc}"; then
        MIGRATE_SERVICE_RUNNING="true"
    else
        migrate_fail "service container is not running: ${svc}"
    fi
    if migrate_container_running "${ctrl}"; then
        MIGRATE_CONTROLLER_RUNNING="true"
    else
        MIGRATE_CONTROLLER_RUNNING="false"
    fi
    MIGRATE_SERVICE_IMAGE="$(inspect_fmt '{{.Config.Image}}' "${svc}")"
    MIGRATE_SERVICE_IMAGE_ID="$(inspect_fmt '{{.Image}}' "${svc}")"
    MIGRATE_CONTROLLER_IMAGE="$(inspect_fmt '{{.Config.Image}}' "${ctrl}")"
    if [ -z "${MIGRATE_SERVICE_IMAGE}" ]; then
        migrate_fail "cannot read the service image from ${svc}"
    fi

    if migrate_binary_present "${svc}" project-room-migrate; then
        MIGRATE_BIN_ROOM="true"
    fi
    if migrate_binary_present "${svc}" project-acl-migrate; then
        MIGRATE_BIN_ACL="true"
    fi
    if migrate_binary_present "${svc}" legacy-corpus-merge; then
        MIGRATE_BIN_LEGACY="true"
    fi
    if migrate_binary_present "${svc}" agentteams-import; then
        MIGRATE_BIN_IMPORT="true"
    fi
    if [ "${MIGRATE_SKIP_ROOMS}" != "1" ] && [ "${MIGRATE_BIN_ROOM}" != "true" ]; then
        migrate_fail "service image is missing /usr/local/bin/project-room-migrate (use a release image with migration tools)"
    fi
    if [ "${MIGRATE_BIN_ACL}" != "true" ]; then
        migrate_fail "service image is missing /usr/local/bin/project-acl-migrate (use a release image with migration tools)"
    fi

    local missing=""
    if migrate_env_nonempty "${svc}" AGENTTEAMS_SERVICE_WORK_DSN; then
        MIGRATE_ENV_WORK="true"
    else
        missing="${missing:+${missing}, }AGENTTEAMS_SERVICE_WORK_DSN"
    fi
    if migrate_env_nonempty "${svc}" AGENTTEAMS_SERVICE_RES_DSN; then
        MIGRATE_ENV_RES="true"
    else
        missing="${missing:+${missing}, }AGENTTEAMS_SERVICE_RES_DSN"
    fi
    if [ "${MIGRATE_SKIP_ROOMS}" != "1" ]; then
        if migrate_env_nonempty "${svc}" AGENTTEAMS_MATRIX_URL; then
            MIGRATE_ENV_MATRIX_URL="true"
        else
            missing="${missing:+${missing}, }AGENTTEAMS_MATRIX_URL"
        fi
        if migrate_env_nonempty "${svc}" AGENTTEAMS_MATRIX_ADMIN_TOKEN; then
            MIGRATE_ENV_MATRIX_TOKEN="true"
        else
            missing="${missing:+${missing}, }AGENTTEAMS_MATRIX_ADMIN_TOKEN"
        fi
    fi
    if [ -n "${missing}" ]; then
        migrate_fail "service container is missing required environment: ${missing}"
    fi

    local svc_ctrl_url ctrl_svc_url
    svc_ctrl_url="$(migrate_container_env_value "${svc}" AGENTTEAMS_SERVICE_CONTROLLER_URL)"
    ctrl_svc_url="$(migrate_container_env_value "${ctrl}" AGENTTEAMS_SERVICE_URL)"
    if [ -z "${svc_ctrl_url}" ] || [ -z "${ctrl_svc_url}" ]; then
        migrate_fail "service/controller relationship is not configured: need AGENTTEAMS_SERVICE_CONTROLLER_URL on the service and AGENTTEAMS_SERVICE_URL on the controller"
    fi
    MIGRATE_CONTROLLER_URL_HOST="$(migrate_url_host "${svc_ctrl_url}")"
    MIGRATE_SERVICE_URL_HOST="$(migrate_url_host "${ctrl_svc_url}")"
    if [ "${MIGRATE_CONTROLLER_URL_HOST}" != "${ctrl}" ]; then
        migrate_fail "service/controller relationship mismatch: AGENTTEAMS_SERVICE_CONTROLLER_URL host does not match controller container ${ctrl}"
    fi
    if [ "${MIGRATE_SERVICE_URL_HOST}" != "${svc}" ]; then
        migrate_fail "service/controller relationship mismatch: AGENTTEAMS_SERVICE_URL host does not match service container ${svc}"
    fi

    local cutover_ctrl cutover_svc
    cutover_ctrl="$(migrate_container_env_value "${ctrl}" AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER)"
    cutover_svc="$(migrate_container_env_value "${svc}" AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER)"
    if migrate_is_truthy "${cutover_ctrl}" || migrate_is_truthy "${cutover_svc}"; then
        MIGRATE_CUTOVER="true"
    else
        MIGRATE_CUTOVER="false"
    fi
    if [ "${MIGRATE_CUTOVER}" = "true" ]; then
        if [ "${MIGRATE_ALLOW_CUTOVER}" = "1" ]; then
            warn "routes cutover is enabled; continuing because --allow-cutover was explicitly passed (emergency path)"
        else
            migrate_gate_fail "refusing migration while AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER is enabled (use --allow-cutover only for a documented emergency)"
        fi
    fi

    if [ "${MIGRATE_APPLY}" = "1" ]; then
        log "migration apply preconditions acknowledged: maintenance freeze, backups and backup path recorded"
    else
        log "migration preflight: read-only mode (no writes)"
    fi
    if [ "${MIGRATE_BIN_LEGACY}" != "true" ] || [ "${MIGRATE_BIN_IMPORT}" != "true" ]; then
        warn "service image does not contain all auxiliary tools (legacy-corpus-merge/agentteams-import); not used by this command"
    fi
    migrate_write_preflight_report || migrate_fail "cannot write preflight report"
    MIGRATE_PREFLIGHT_STATUS="done"
    migrate_write_state || migrate_fail "cannot write migration run state"
    log "migration preflight passed: service=${svc} image=${MIGRATE_SERVICE_IMAGE} controller=${ctrl} cutover=${MIGRATE_CUTOVER}"
}

migrate_exec_tool() {
    local phase="$1" bin="$2"
    shift 2
    local cpath="/tmp/agentteams-migration-${MIGRATE_RUN_ID}-${phase}.json"
    local hpath="${MIGRATE_REPORT_DIR}/${phase}.json"
    local htmp="${hpath}.tmp.$$"
    migrate_add_tmp "${cpath}"
    rm -f "${hpath}" "${htmp}" 2>/dev/null || true
    if [ -n "${MIGRATE_TOOL_STDIN_FILE:-}" ]; then
        "${DOCKER_CMD}" exec -i "${MIGRATE_SERVICE_CONTAINER}" "${bin}" "$@" -report "${cpath}" < "${MIGRATE_TOOL_STDIN_FILE}" >/dev/null 2>&1
    else
        "${DOCKER_CMD}" exec "${MIGRATE_SERVICE_CONTAINER}" "${bin}" "$@" -report "${cpath}" >/dev/null 2>&1
    fi
    MIGRATE_STEP_RC=$?
    if [ "${MIGRATE_STEP_RC}" -ne 0 ]; then
        rm -f "${htmp}" 2>/dev/null || true
        return 1
    fi
    if ! "${DOCKER_CMD}" cp "${MIGRATE_SERVICE_CONTAINER}:${cpath}" "${htmp}" >/dev/null 2>&1; then
        rm -f "${htmp}" 2>/dev/null || true
        MIGRATE_STEP_RC=1
        return 1
    fi
    chmod 600 "${htmp}" 2>/dev/null || true
    if ! mv -f "${htmp}" "${hpath}"; then
        rm -f "${htmp}" 2>/dev/null || true
        MIGRATE_STEP_RC=1
        return 1
    fi
    if [ ! -s "${hpath}" ]; then
        MIGRATE_STEP_RC=1
        return 1
    fi
    "${DOCKER_CMD}" exec "${MIGRATE_SERVICE_CONTAINER}" rm -f "${cpath}" >/dev/null 2>&1 || true
    return 0
}

migrate_prepare_owner_map() {
    [ -n "${MIGRATE_OWNER_MAP}" ] || return 0
    [ -n "${MIGRATE_OWNER_MAP_CONTAINER}" ] && return 0
    # Stream the map through docker exec stdin. This avoids leaving an
    # owner-controlled file with unknown container ownership on disk.
    MIGRATE_OWNER_MAP_CONTAINER="/proc/self/fd/0"
}

migrate_run_room() {
    local phase="$1" apply_flag="$2"
    MIGRATE_TOOL_STDIN_FILE=""
    set --
    if [ "${apply_flag}" = "1" ]; then set -- -apply; fi
    if [ "${MIGRATE_CREATE_ROOMS}" = "1" ]; then set -- "$@" -create-rooms; fi
    migrate_exec_tool "${phase}" project-room-migrate "$@"
}

migrate_run_acl() {
    local phase="$1" apply_flag="$2"
    set --
    if [ "${apply_flag}" = "1" ]; then set -- -apply; fi
    if [ -n "${MIGRATE_OWNER_MAP_CONTAINER}" ]; then
        MIGRATE_TOOL_STDIN_FILE="${MIGRATE_OWNER_MAP}"
        set -- "$@" -owner-map "${MIGRATE_OWNER_MAP_CONTAINER}"
    else
        MIGRATE_TOOL_STDIN_FILE=""
    fi
    if [ -n "${MIGRATE_EXCLUDE_PROJECTS}" ]; then
        set -- "$@" -exclude-projects "${MIGRATE_EXCLUDE_PROJECTS}"
    fi
    migrate_exec_tool "${phase}" project-acl-migrate "$@"
}

migrate_room_dryrun() {
    [ "${MIGRATE_SKIP_ROOMS}" = "1" ] && return 0
    MIGRATE_PHASE="room_dryrun"
    local report="${MIGRATE_REPORT_DIR}/room-dryrun.json"
    if ! migrate_run_room "room-dryrun" 0; then
        migrate_fail "project-room-migrate dry-run failed (exit ${MIGRATE_STEP_RC:-?}); inspect the service container environment and rerun the tool manually"
    fi
    local dry projects tasks bindings orphans actions
    dry="$(migrate_json_bool "${report}" dry_run)"
    projects="$(migrate_json_int "${report}" projects)"
    tasks="$(migrate_json_int "${report}" tasks)"
    bindings="$(migrate_json_int "${report}" bindings)"
    orphans="$(migrate_json_int "${report}" orphan_tasks)"
    if [ "${dry}" != "true" ]; then
        migrate_fail "project-room-migrate dry-run report is missing or not a dry-run: ${report}"
    fi
    case "${projects}" in ''|*[!0-9]*) migrate_fail "project-room-migrate dry-run report has no numeric projects field" ;; esac
    case "${tasks}" in ''|*[!0-9]*) migrate_fail "project-room-migrate dry-run report has no numeric tasks field" ;; esac
    case "${bindings}" in ''|*[!0-9]*) migrate_fail "project-room-migrate dry-run report has no numeric bindings field" ;; esac
    case "${orphans}" in ''|*[!0-9]*) migrate_fail "project-room-migrate dry-run report has no numeric orphan_tasks field" ;; esac
    actions="$(grep -c '"action"[[:space:]]*:' "${report}" 2>/dev/null || true)"
    case "${actions}" in ''|*[!0-9]*) actions=0 ;; esac
    MIGRATE_ROOM_DRYRUN_PROJECTS="${projects}"
    MIGRATE_ROOM_DRYRUN_TASKS="${tasks}"
    MIGRATE_ROOM_DRYRUN_BINDINGS="${bindings}"
    MIGRATE_ROOM_DRYRUN_ORPHANS="${orphans}"
    MIGRATE_ROOM_DRYRUN_ACTIONS="${actions}"
    MIGRATE_ROOM_DRYRUN_STATUS="done"
    MIGRATE_ROOM_DRYRUN_REPORT="room-dryrun.json"
    MIGRATE_ROOM_DRYRUN_SHA="$(migrate_sha256_file "${report}")"
    case "${MIGRATE_ROOM_DRYRUN_SHA}" in ''|*[!0-9a-f]*) migrate_fail "cannot hash room dry-run report" ;; esac
    migrate_write_state || migrate_fail "cannot write migration run state"
    log "room dry-run: projects=${projects} tasks=${tasks} bindings=${bindings} orphan_tasks=${orphans} actions=${actions} report=room-dryrun.json sha256=${MIGRATE_ROOM_DRYRUN_SHA}"
}

migrate_room_apply() {
    MIGRATE_PHASE="room_apply"
    local report="${MIGRATE_REPORT_DIR}/room-apply.json"
    if ! migrate_run_room "room-apply" 1; then
        migrate_fail "project-room-migrate apply failed (exit ${MIGRATE_STEP_RC:-?}); room bindings may be partially applied (add-only)"
    fi
    local dry projects created
    dry="$(migrate_json_bool "${report}" dry_run)"
    projects="$(migrate_json_int "${report}" projects)"
    created="$(migrate_json_int "${report}" created_rooms)"
    if [ "${dry}" != "false" ]; then
        migrate_fail "project-room-migrate apply report is missing or not an apply: ${report}"
    fi
    case "${projects}" in ''|*[!0-9]*) migrate_fail "project-room-migrate apply report has no numeric projects field" ;; esac
    case "${created}" in ''|*[!0-9]*) migrate_fail "project-room-migrate apply report has no numeric created_rooms field" ;; esac
    if [ "${MIGRATE_CREATE_ROOMS}" != "1" ] && [ "${created}" != "0" ]; then
        migrate_gate_fail "project-room-migrate created ${created} room(s) without an explicit --create-rooms"
    fi
    MIGRATE_ROOM_APPLY_CREATED="${created}"
    MIGRATE_ROOM_APPLY_STATUS="done"
    MIGRATE_ROOM_APPLY_REPORT="room-apply.json"
    MIGRATE_ROOM_APPLY_SHA="$(migrate_sha256_file "${report}")"
    case "${MIGRATE_ROOM_APPLY_SHA}" in ''|*[!0-9a-f]*) migrate_fail "cannot hash room apply report" ;; esac
    migrate_write_state || migrate_fail "cannot write migration run state"
    log "room apply: projects=${projects} created_rooms=${created} report=room-apply.json sha256=${MIGRATE_ROOM_APPLY_SHA}"
}

migrate_acl_dryrun() {
    MIGRATE_PHASE="acl_dryrun"
    migrate_prepare_owner_map
    local report="${MIGRATE_REPORT_DIR}/acl-dryrun.json"
    if ! migrate_run_acl "acl-dryrun" 0; then
        migrate_fail "project-acl-migrate dry-run failed (exit ${MIGRATE_STEP_RC:-?}); inspect --owner-map and the service container environment"
    fi
    local dry projects inserted team_inserted needs_owner needs_team actions
    dry="$(migrate_json_bool "${report}" dry_run)"
    projects="$(migrate_json_int "${report}" projects)"
    inserted="$(migrate_json_int "${report}" owner_inserted)"
    team_inserted="$(migrate_json_int "${report}" team_inserted)"
    needs_owner="$(migrate_json_int "${report}" needs_owner)"
    needs_team="$(migrate_json_int "${report}" needs_team)"
    if [ "${dry}" != "true" ]; then
        migrate_fail "project-acl-migrate dry-run report is missing or not a dry-run: ${report}"
    fi
    case "${projects}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate dry-run report has no numeric projects field" ;; esac
    case "${inserted}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate dry-run report has no numeric owner_inserted field" ;; esac
    case "${team_inserted}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate dry-run report has no numeric team_inserted field" ;; esac
    case "${needs_owner}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate dry-run report has no numeric needs_owner field" ;; esac
    case "${needs_team}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate dry-run report has no numeric needs_team field" ;; esac
    actions="$(grep -c '"action"[[:space:]]*:' "${report}" 2>/dev/null || true)"
    case "${actions}" in ''|*[!0-9]*) actions=0 ;; esac
    MIGRATE_ACL_DRYRUN_PROJECTS="${projects}"
    MIGRATE_ACL_DRYRUN_ACTIONS="${actions}"
    MIGRATE_ACL_DRYRUN_NEEDS_OWNER="${needs_owner}"
    MIGRATE_ACL_DRYRUN_NEEDS_TEAM="${needs_team}"
    MIGRATE_ACL_DRYRUN_STATUS="done"
    MIGRATE_ACL_DRYRUN_REPORT="acl-dryrun.json"
    MIGRATE_ACL_DRYRUN_SHA="$(migrate_sha256_file "${report}")"
    case "${MIGRATE_ACL_DRYRUN_SHA}" in ''|*[!0-9a-f]*) migrate_fail "cannot hash ACL dry-run report" ;; esac
    migrate_write_state || migrate_fail "cannot write migration run state"
    log "acl dry-run: projects=${projects} needs_owner=${needs_owner} needs_team=${needs_team} owner_inserted=${inserted} team_inserted=${team_inserted} actions=${actions} report=acl-dryrun.json sha256=${MIGRATE_ACL_DRYRUN_SHA}"
    if [ "${needs_team}" != "0" ]; then
        warn "ACL gate: needs_team=${needs_team}; apply will be blocked until team references resolve"
    fi
    if [ "${needs_owner}" != "0" ]; then
        warn "ACL gate: needs_owner=${needs_owner}; supply --owner-map or explicitly accept with --accept-needs-owner before apply"
    fi
}

migrate_acl_gate() {
    MIGRATE_PHASE="acl_gate"
    if [ "${MIGRATE_ACL_DRYRUN_NEEDS_TEAM}" != "0" ]; then
        migrate_gate_fail "ACL gate: needs_team=${MIGRATE_ACL_DRYRUN_NEEDS_TEAM} (must be 0 before ACL apply; resolve res.teams and rerun dry-run)"
    fi
    if [ "${MIGRATE_ACL_DRYRUN_NEEDS_OWNER}" != "0" ] && [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" != "1" ]; then
        migrate_gate_fail "ACL gate: needs_owner=${MIGRATE_ACL_DRYRUN_NEEDS_OWNER} (supply --owner-map or explicitly --accept-needs-owner)"
    fi
    if [ "${MIGRATE_ACL_DRYRUN_NEEDS_OWNER}" != "0" ]; then
        warn "ACL gate: continuing with needs_owner=${MIGRATE_ACL_DRYRUN_NEEDS_OWNER} because --accept-needs-owner was passed"
    fi
    migrate_write_state || migrate_fail "cannot write migration run state"
}

migrate_acl_apply() {
    MIGRATE_PHASE="acl_apply"
    local report="${MIGRATE_REPORT_DIR}/acl-apply.json"
    if ! migrate_run_acl "acl-apply" 1; then
        migrate_fail "project-acl-migrate apply failed (exit ${MIGRATE_STEP_RC:-?}); ACL writes are add-only and may be partially applied"
    fi
    local dry projects needs_owner needs_team
    dry="$(migrate_json_bool "${report}" dry_run)"
    projects="$(migrate_json_int "${report}" projects)"
    needs_owner="$(migrate_json_int "${report}" needs_owner)"
    needs_team="$(migrate_json_int "${report}" needs_team)"
    if [ "${dry}" != "false" ]; then
        migrate_fail "project-acl-migrate apply report is missing or not an apply: ${report}"
    fi
    case "${projects}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate apply report has no numeric projects field" ;; esac
    case "${needs_owner}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate apply report has no numeric needs_owner field" ;; esac
    case "${needs_team}" in ''|*[!0-9]*) migrate_fail "project-acl-migrate apply report has no numeric needs_team field" ;; esac
    if [ "${needs_team}" != "0" ]; then
        migrate_gate_fail "ACL apply report still reports needs_team=${needs_team}"
    fi
    if [ "${needs_owner}" != "0" ] && [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" != "1" ]; then
        migrate_gate_fail "ACL apply report still reports needs_owner=${needs_owner} without --accept-needs-owner"
    fi
    MIGRATE_ACL_APPLY_NEEDS_OWNER="${needs_owner}"
    MIGRATE_ACL_APPLY_NEEDS_TEAM="${needs_team}"
    MIGRATE_ACL_APPLY_STATUS="done"
    MIGRATE_ACL_APPLY_REPORT="acl-apply.json"
    MIGRATE_ACL_APPLY_SHA="$(migrate_sha256_file "${report}")"
    case "${MIGRATE_ACL_APPLY_SHA}" in ''|*[!0-9a-f]*) migrate_fail "cannot hash ACL apply report" ;; esac
    migrate_write_state || migrate_fail "cannot write migration run state"
    log "acl apply: projects=${projects} needs_owner=${needs_owner} needs_team=${needs_team} report=acl-apply.json sha256=${MIGRATE_ACL_APPLY_SHA}"
}

migrate_complete() {
    migrate_cleanup_container_temps
    MIGRATE_PHASE="complete"
    MIGRATE_STATUS="done"
    MIGRATE_DETAIL="migration complete"
    migrate_write_state || die "cannot write migration run state: ${MIGRATE_STATE_FILE}" "${EXIT_GATE}"
    log "migration complete: report_dir=${MIGRATE_REPORT_DIR} state=${MIGRATE_STATE_FILE} room_dryrun=${MIGRATE_ROOM_DRYRUN_STATUS} room_apply=${MIGRATE_ROOM_APPLY_STATUS} acl_dryrun=${MIGRATE_ACL_DRYRUN_STATUS} acl_apply=${MIGRATE_ACL_APPLY_STATUS} needs_owner=${MIGRATE_ACL_DRYRUN_NEEDS_OWNER} needs_team=${MIGRATE_ACL_DRYRUN_NEEDS_TEAM}"
    if [ "${JSON}" = "1" ]; then
        cat "${MIGRATE_STATE_FILE}"
    fi
}

cmd_migrate() {
    migrate_validate_flags
    migrate_prepare_paths
    migrate_compute_fingerprint
    migrate_check_existing_state
    migrate_init_state
    migrate_detect_runtime
    trap 'migrate_cleanup_container_temps' EXIT
    log "migration run ${MIGRATE_RUN_ID} attempt ${MIGRATE_ATTEMPT}: mode=${MIGRATE_MODE} report_dir=${MIGRATE_REPORT_DIR}"
    if [ "${YES}" = "1" ] && [ "${MIGRATE_APPLY}" != "1" ]; then
        log "note: --yes has no effect without --apply; staying read-only"
    fi
    migrate_preflight
    if [ "${MIGRATE_SKIP_ROOMS}" != "1" ]; then
        migrate_room_dryrun
        if [ "${MIGRATE_APPLY}" = "1" ]; then
            migrate_room_apply
        fi
    fi
    migrate_acl_dryrun
    if [ "${MIGRATE_APPLY}" = "1" ]; then
        migrate_acl_gate
        migrate_acl_apply
    fi
    migrate_complete
}

# ---------------------------------------------------------------------------
# status
# ---------------------------------------------------------------------------
cmd_status() {
    resolve_paths
    if [ ! -f "${STATE_FILE}" ]; then
        die "state file not found: ${STATE_FILE}" "${EXIT_USAGE}"
    fi
    if [ "${JSON}" = "1" ]; then
        cat "${STATE_FILE}"
        return "${EXIT_OK}"
    fi
    sed -n 's/^/  /p' "${STATE_FILE%.json}.env" 2>/dev/null || cat "${STATE_FILE}"
}

# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------
COMMAND="${1:-help}"
[ $# -gt 0 ] && shift

while [ $# -gt 0 ]; do
    case "$1" in
        --env-file) ENV_FILE="$2"; shift 2 ;;
        --env-from-container) ENV_FROM_CONTAINER=1; shift ;;
        --allow-env-drift) ALLOW_ENV_DRIFT=1; shift ;;
        --keep-failed) KEEP_FAILED=1; shift ;;
        --allow-gateway-down) ALLOW_GATEWAY_DOWN=1; shift ;;
        --allow-storage-split) ALLOW_STORAGE_SPLIT=1; shift ;;
        --higress-backfill-dir) HIGRESS_BACKFILL_DIR="$2"; shift 2 ;;
        --backup-dir) BACKUP_DIR="$2"; shift 2 ;;
        --state-file) STATE_FILE="$2"; shift 2 ;;
        --target) TARGET="$2"; shift 2 ;;
        --controller-image) CONTROLLER_IMAGE="$2"; shift 2 ;;
        --controller-name) CONTROLLER_NAME="$2"; shift 2 ;;
        --prepare-only) PREPARE_ONLY=1; shift ;;
        --timeout) TIMEOUT="$2"; shift 2 ;;
        --log-file) LOG_FILE="$2"; shift 2 ;;
        --dry-run) DRY_RUN=1; shift ;;
        --yes) YES=1; shift ;;
        --json) JSON=1; shift ;;
        --apply)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_APPLY=1; shift ;;
        --service-container)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_SERVICE_CONTAINER="$2"; shift 2 ;;
        --report-dir)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_REPORT_DIR="$2"; shift 2 ;;
        --owner-map)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_OWNER_MAP="$2"; shift 2 ;;
        --exclude-projects)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_EXCLUDE_PROJECTS="$2"; shift 2 ;;
        --skip-rooms)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_SKIP_ROOMS=1; shift ;;
        --create-rooms)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_CREATE_ROOMS=1; shift ;;
        --accept-needs-owner)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_ACCEPT_NEEDS_OWNER=1; shift ;;
        --allow-cutover)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_ALLOW_CUTOVER=1; shift ;;
        --maintenance-ack)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_MAINTENANCE_ACK=1; shift ;;
        --backup-ack)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_BACKUP_ACK=1; shift ;;
        --backup-path)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_BACKUP_PATH="$2"; shift 2 ;;
        -h|--help)
            if [ "${COMMAND}" = "migrate" ]; then usage_migrate; else usage; fi
            exit "${EXIT_OK}" ;;
        *) die "unknown option: $1" "${EXIT_USAGE}" ;;
    esac
done

# Test seam: allow a regression test to source the boundary functions without
# executing the CLI. Not used by the CLI path.
if [ "${AGENTTEAMS_UPGRADE_FUNCTIONS_ONLY:-}" = "1" ]; then
    return 0 2>/dev/null || exit 0
fi

case "${COMMAND}" in
    preflight) cmd_preflight ;;
    plan) cmd_plan ;;
    backup) cmd_backup ;;
    controller) cmd_controller ;;
    status) cmd_status ;;
    migrate) cmd_migrate ;;
    help|-h|--help) usage ;;
    *) usage; exit "${EXIT_USAGE}" ;;
esac
