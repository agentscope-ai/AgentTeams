#!/usr/bin/env bash
# ============================================================================
# agentteams-upgrade.sh — safe, layered AgentTeams upgrade (P1)
#
# P1 scope: preflight / plan / backup / controller / status / --dry-run.
# Explicit legacy data migration: migrate (never runs as part of an upgrade).
# Automatic migration chain (R3): migrate-auto (preflight -> M0 backup -> detect
# -> export -> import -> corpus -> room/ACL -> cutover -> verify -> finalize)
# and the composite `upgrade` command (backup -> optional controller upgrade ->
# migrate-auto). It is idempotent/resumable, dry-run by default, and fails
# closed before cutover with a recovery point + rollback instructions.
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
#   - migrate-auto is the upgrade entry's built-in chain. It owns its M0 backup
#     (kine snapshot + DB dump + env/image inventory + manifest/sha256), writes
#     a checkpoint marker per step, verifies report hashes before reusing a
#     completed step, and never applies cutover without an explicit
#     --apply-cutover (which reuses the tested controller replace/rollback
#     machinery). The default is dry-run; writes require
#     --apply --yes --maintenance-ack. `upgrade` is the composite entry point.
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

# Automatic migration chain (commands: migrate-auto, upgrade). This is a
# separate state machine; the explicit `migrate` command and its state stay
# unchanged. Values shared with migrate (owner map/exclude/rooms/service
# container/maintenance ack) reuse the MIGRATE_* variables.
AUTO_APPLY=0
AUTO_RUN_DIR=""
AUTO_BACKUP_DIR=""
AUTO_STOP_AFTER=""
AUTO_CORPUS_DIR=""
AUTO_SKIP_CORPUS=0
AUTO_RECONCILE_IMPORT=0
AUTO_ALLOW_UNMIGRATED_LOOPS=0
AUTO_KINE_TARGET="on"
AUTO_DB_CONTAINER=""
AUTO_DB_CONTAINER_EXPLICIT=0
AUTO_ALLOW_NO_DB_DUMP=0
AUTO_ALLOW_MISSING_KINE_COUNTS=0
AUTO_APPLY_CUTOVER=0
AUTO_FORCE_CONTROLLER=0
ENV_FILE_EXPLICIT=0

AUTO_MODE="dry-run"
AUTO_STATUS="pending"
AUTO_PHASE="init"
AUTO_DETAIL=""
AUTO_RUN_ID=""
AUTO_ATTEMPT=1
AUTO_INPUT_FINGERPRINT=""
AUTO_STARTED_AT=""
AUTO_FIRST_STARTED_AT=""
AUTO_UPDATED_AT=""
AUTO_PREV_STATUS=""
AUTO_PREV_MODE=""
AUTO_CURRENT_STEP=""
AUTO_STEP_ATTEMPT=0
AUTO_STEP_STARTED=""
AUTO_CLASS=""
AUTO_KINE_PRESENT="false"
AUTO_KINE_MODE="on"
AUTO_KINE_ACTIVE="false"
AUTO_KINE_COUNTS_AVAILABLE="false"
AUTO_KINE_TOTAL=0
AUTO_CTRL_IMAGE=""
AUTO_SVC_IMAGE=""
AUTO_BIN_EXPORT="false"
AUTO_BIN_IMPORT="false"
AUTO_BIN_VERIFY="false"
AUTO_BIN_EA="false"
AUTO_BIN_ROOM="false"
AUTO_BIN_ACL="false"
AUTO_BIN_LEGACY="false"
AUTO_BIN_KINE_BACKUP="false"
AUTO_KINE_WORKERS=0
AUTO_KINE_TEAMS=0
AUTO_KINE_HUMANS=0
AUTO_KINE_MANAGERS=0
AUTO_KINE_LOOPS=0
AUTO_KINE_EXTERNAL_AGENTS=0
AUTO_KINE_MODEL_ACCESS_TABLES=0
AUTO_DB_COUNTS_AVAILABLE="false"
AUTO_DB_HUMANS=0
AUTO_DB_WORKERS=0
AUTO_DB_TEAMS=0
AUTO_DB_MANAGERS=0
AUTO_DB_EXTERNAL_AGENTS=0
AUTO_DB_MODEL_ACCESS_TABLES=0
AUTO_DB_PROJECTS=0
AUTO_DB_TASKS=0
AUTO_DB_HOST=""
AUTO_DB_PORT="3306"
AUTO_DB_USER="root"
AUTO_DB_PASS=""
AUTO_DB_DSN_DB=""
AUTO_DB_CONTAINER_RESOLVED=""
AUTO_EXPORT_WORKERS=0
AUTO_EXPORT_TEAMS=0
AUTO_EXPORT_HUMANS=0
AUTO_EXPORT_MANAGERS=0
AUTO_EXPORT_LOOPS=0
AUTO_EXPORT_MODEL_ACCESS_TABLES=0
AUTO_EXPORT_EXTERNAL_AGENTS=0
AUTO_EXPORT_TOTAL=0
AUTO_EXPORT_DIR=""
AUTO_LEGACY_DIR=""
AUTO_FLAGS_ALL_ON="false"
AUTO_FLAGS_MISSING=""
AUTO_MAT_CUTOVER="false"
AUTO_ROUTES_CUTOVER="false"
AUTO_CONTROLLER_URL=""
AUTO_CONTROLLER_URL_HOST=""
AUTO_SERVICE_URL=""
AUTO_MATRIX_ENV_OK="false"
AUTO_KINE_BIN_OK="false"
AUTO_KINE_COUNTS_FILE=""
AUTO_BACKUP_REPORT="backup/recovery-point.json"
AUTO_VERIFY_RC=0
AUTO_CUTOVER_SATISFIED="false"
AUTO_CUTOVER_MISSING=""
AUTO_CUTOVER_GATE_OK="false"
AUTO_CUTOVER_GATE_DETAIL=""
AUTO_CUTOVER_PREPARED="false"
AUTO_CUTOVER_APPLIED="false"
AUTO_STEPS="preflight backup export classify import corpus room_acl cutover verify"

# Flag groups for the R3 cutover gate. The 7 resource flags plus the 5
# TaskForge flags are the R3-0 cutover target; ModelAccessTable cutover is
# tracked separately (R3-1/T-67) and only reported, never required here.
AUTO_RESOURCE_FLAGS="AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER AGENTTEAMS_SERVICE_HUMAN_WRITE_CUTOVER AGENTTEAMS_SERVICE_WORKER_READ_CUTOVER AGENTTEAMS_SERVICE_WORKER_WRITE_CUTOVER AGENTTEAMS_SERVICE_TEAM_READ_CUTOVER AGENTTEAMS_SERVICE_TEAM_WRITE_CUTOVER AGENTTEAMS_SERVICE_MANAGER_CUTOVER"
AUTO_TASKFORGE_FLAGS="AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER AGENTTEAMS_TASKFORGE_READ_CUTOVER AGENTTEAMS_TASKFORGE_META_CUTOVER AGENTTEAMS_TASKFORGE_RECOVERY_CUTOVER AGENTTEAMS_TASKFORGE_TASK_LIST_CUTOVER"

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
  migrate-auto  built-in automatic migration chain (read-only plan/dry-run by default)
  upgrade       composite upgrade: M0 backup -> controller (optional) -> migrate-auto -> cutover -> verify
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

Automatic migration chain options (migrate-auto / upgrade; see '<command> --help'):
  --run-dir DIR            chain run dir (state.json, reports/, markers/, backup/)
  --backup-dir DIR         backup artifacts (default: <run-dir>/backup)
  --apply                  migrate-auto: perform the chain's add-only writes
                           (requires --yes and --maintenance-ack)
  --yes                    confirm writes (migrate-auto --apply and upgrade)
  --maintenance-ack        confirm Manager/Workers/legacy writers are frozen
  --stop-after STEP        migrate-auto: stop cleanly after a step (e.g. backup) and resume later
  --corpus-dir DIR         host corpus tree (shared/ + teams/) for legacy-corpus-merge
  --skip-corpus            explicitly skip the legacy corpus step
  --reconcile-import       allow import apply when the DB already has rows (idempotent backfill)
  --allow-unmigrated-loops explicitly allow Loop CRs to stay unmigrated (recorded; blocks KINE=off cutover)
  --kine=on|off            cutover target for AGENTTEAMS_KINE (default: on; off needs T-67 switch support)
  --apply-cutover          rebuild the controller with cutover.env (default: prepare only)
  --db-container NAME      container with mysql/mysqldump for the M0 DB dump (default: DSN host)
  --allow-no-db-dump       skip the DB dump/counts (inspection only; DB classification then blocks apply)
  --allow-missing-kine-counts  continue without the kine-vs-export count comparison (explicit override)
  --owner-map, --exclude-projects, --skip-rooms, --create-rooms, --accept-needs-owner
                           forwarded to the room/ACL step (same semantics as migrate)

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

usage_migrate_auto() {
    cat <<EOF
Usage: ${PROG} migrate-auto [options]

Automatic R3 migration chain for an existing installation. It supersedes the
manual multi-command runbook while keeping the explicit 'migrate' command
unchanged as the low-level room/ACL step.

Steps (each gets a checkpoint marker and a report hash in state.json):
  preflight  read-only checks: containers, tools, env presence, kine/DB
             counts, flags, Matrix env, disk; no writes
  backup     M0: consistent kine snapshot (agentteams-kine-backup in the
             controller) + DB dump (mysqldump in the DB container) + env and
             image inventory + recovery-point.json with sha256; skipped when
             there is no kine (no-kine path)
  export     agentteams-export from the service container (read-only)
  classify   fresh / legacy / already-migrated / partial / drift / no-kine
  import     agentteams-import (Human -> Worker -> Team -> Manager, MAT) and
             agentteams-ea-import; dry-run validate then add-only apply.
             Already-migrated/partial data is never rewritten unless
             --reconcile-import is passed; drift blocks before any write.
  corpus     legacy-corpus-merge -migrate (requires --corpus-dir; legacy
             classification without it is blocked unless --skip-corpus)
  room_acl   reuses 'migrate' (room dry-run/apply + ACL dry-run/apply) into
             <run-dir>/legacy; ACL gate needs_owner=0 / needs_team=0
  cutover    gates on import/corpus/ACL/verify/counts/loops/EA and writes
             cutover.env (0600). Default: prepare only and stop with status
             awaiting-cutover. --apply-cutover rebuilds the controller through
             the tested 'controller' step; 'upgrade' passes that env through.
  verify     agentteams-verify (non-strict 0 diff), DB-vs-export counts,
             ACL/EA/loop gates, health gate; post-cutover re-check
  finalize   state.status=done (or awaiting-cutover), final.json; rerunning
             the same run-dir verifies report hashes and reports already-done

Default: read-only dry-run plan (no snapshots, dumps, imports, ACL/room apply
or env changes). Writes require --apply --yes --maintenance-ack. Any failure
stops before cutover, writes state.status=failed|blocked and prints the
recovery point plus rollback instructions. Re-run with the same --run-dir to
resume; completed steps are reused only when their report sha256 still
matches. Input changes or an apply run followed by a dry-run are refused.

Options:
  --run-dir DIR            default: \$HOME/agentteams-migration-runs/<UTC>-<pid>
  --backup-dir DIR         default: <run-dir>/backup
  --service-container NAME default: agentteams-service
  --controller-name NAME   default: agentteams-controller
  --db-container NAME      default: DSN host container (e.g. seekdb)
  --corpus-dir DIR         host dir with shared/ + teams/ (legacy corpus)
  --skip-corpus            explicit skip of the corpus step
  --owner-map PATH         host JSON project -> live human owner map
  --exclude-projects CSV   project keys skipped by project-acl-migrate
  --skip-rooms             skip project-room-migrate (no Matrix env needed)
  --create-rooms           allow create_room on room apply
  --accept-needs-owner     allow needs_owner>0 at the ACL gate
  --allow-unmigrated-loops allow Loop CRs to stay unmigrated (recorded)
  --reconcile-import       allow import apply on already-migrated/drift data
  --kine=on|off            cutover target for AGENTTEAMS_KINE (default: on)
  --apply-cutover          rebuild the controller with cutover.env (needs --apply)
  --stop-after STEP        stop cleanly after a step and resume later
  --allow-no-db-dump       skip DB dump/counts (inspection only)
  --allow-missing-kine-counts  skip the kine-vs-export count comparison
  --apply                  perform writes (requires --yes and --maintenance-ack)
  --yes                    confirm writes for --apply
  --maintenance-ack        confirm Manager/Workers/legacy writers are frozen
  --dry-run                explicit read-only plan (cannot combine with --apply)
  --json                   print the final state JSON to stdout (logs -> stderr)
  --log-file PATH          default: <run-dir>/migrate-auto.log
  -h, --help               show this help

Examples:
  # read-only preview (writes plan/reports only)
  ./install/agentteams-upgrade.sh migrate-auto --controller-name r185-embedded \\
    --service-container r185-service --db-container r185-seekdb --skip-rooms
  # apply after the maintenance freeze, with the legacy corpus
  ./install/agentteams-upgrade.sh migrate-auto --apply --yes --maintenance-ack \\
    --run-dir /var/backups/at-r3-20261227 --corpus-dir /tmp/at-corpus \\
    --owner-map /etc/agentteams/owner-map.json --exclude-projects "probe-a,probe-b"
  # prepare the cutover env, then apply it after review
  ./install/agentteams-upgrade.sh migrate-auto --apply --yes --maintenance-ack \\
    --kine=off --apply-cutover --run-dir /var/backups/at-r3-20261227

Exit codes: 0 ok (done or awaiting-cutover) / 2 usage / 3 gate/tool failure.
EOF
}

usage_upgrade() {
    cat <<EOF
Usage: ${PROG} upgrade [options]

Composite upgrade entry point (R3): M0 backup and automatic migration inline.
  dry-run (default): run 'migrate-auto --dry-run' and print the controller plan;
                     nothing is changed
  --yes:            1) migrate-auto --stop-after backup  (preflight + M0 backup)
                    2) controller --yes --controller-image IMG  (only when
                       --controller-image is given; kine stays on in the window)
                    3) migrate-auto --apply --yes --maintenance-ack  (detect ->
                       export -> import -> corpus -> room/ACL -> cutover -> verify)

--yes requires --maintenance-ack. The controller step reuses the existing
tested replace/health-gate/rollback flow; the migration chain reuses
'migrate' for room/ACL. Cutover is prepared by default (status
awaiting-cutover); pass --apply-cutover to rebuild the controller with
cutover.env. No secrets are printed; reports carry counts, paths and hashes.

Options: the migrate-auto options, plus:
  --controller-image IMG   target controller image (omit to skip the controller step)
  --env-file PATH          env file for the controller step (default: the
                           controller env snapshot written by the M0 backup)
  --env-from-container     use '<backup-dir>/controller.env' for the controller step
  --allow-env-drift        allow an env-file key-set difference on the controller step
  --keep-failed / --allow-gateway-down / --higress-backfill-dir / --timeout
                           forwarded to the controller step
  --force-controller       re-run the controller step even when the run already
                           recorded it as done for the same image
  --run-dir DIR            default: \$HOME/agentteams-upgrade-runs/<UTC>
  --backup-dir DIR         default: <run-dir>/backup
  --dry-run                print the plan only (no backup, no controller, no writes)
  --yes                    perform the upgrade (requires --maintenance-ack)

Exit codes: 0 ok / 2 usage / 3 gate or controller failure / 4 rollback failed.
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
            http://127.0.0.1:8090/readyz \
            http://127.0.0.1:8001/readyz \
            http://127.0.0.1:8080/readyz \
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
# Automatic migration chain (commands: migrate-auto, upgrade)
# ---------------------------------------------------------------------------
# State model
# -----------
#   <run-dir>/state.json                 aggregate state (atomic write, 0600)
#   <run-dir>/markers/<step>.<mode>.json per-step checkpoint marker
#   <run-dir>/reports/                   step reports whose sha256 is recorded
#   <run-dir>/backup/                    M0 backup (or --backup-dir)
#   <run-dir>/export/                    CR export (contains CR data; run dir 0700)
#   <run-dir>/legacy/                    the `migrate` sub-run for room/ACL
#   <run-dir>/cutover/                   cutover.env + merged controller env
#
# Markers are keyed by mode: a dry-run plan never satisfies an apply step, and
# switching dry-run -> apply re-runs every mutating step. A completed marker is
# reused only while its report sha256 still matches; otherwise the chain stops
# (blocked) instead of silently re-applying. Step reports are JSON with unique
# flat keys so later steps can read gates from a resumed run.
# ---------------------------------------------------------------------------

auto_now() {
    migrate_now
}

auto_marker_path() {
    printf '%s/markers/%s.%s.json' "${AUTO_RUN_DIR}" "$1" "${AUTO_MODE}"
}

auto_marker_get() {
    local m
    m="$(auto_marker_path "$1")"
    [ -f "${m}" ] || return 0
    migrate_state_str "${m}" "$2" 2>/dev/null || true
}

auto_marker_int() {
    local m
    m="$(auto_marker_path "$1")"
    [ -f "${m}" ] || return 0
    migrate_state_int "${m}" "$2" 2>/dev/null || true
}

auto_report_get() {
    [ -f "${AUTO_RUN_DIR}/$1" ] || return 0
    migrate_state_str "${AUTO_RUN_DIR}/$1" "$2" 2>/dev/null || true
}

auto_report_int() {
    [ -f "${AUTO_RUN_DIR}/$1" ] || return 0
    migrate_json_int "${AUTO_RUN_DIR}/$1" "$2" 2>/dev/null || true
}

auto_report_bool() {
    [ -f "${AUTO_RUN_DIR}/$1" ] || return 0
    migrate_json_bool "${AUTO_RUN_DIR}/$1" "$2" 2>/dev/null || true
}

auto_write_marker() {
    # $1 step, $2 status, $3 report (relative), $4 sha256, $5 attempt,
    # $6 started_at, $7 detail
    local step="$1" status="$2" report="$3" sha="$4" attempt="$5" started="$6" detail="$7"
    local m tmp
    m="$(auto_marker_path "${step}")"
    mkdir -p "$(dirname "${m}")" || return 1
    tmp="${m}.tmp.$$"
    printf '{"step":"%s","status":"%s","report":"%s","sha256":"%s","attempt":%s,"started":"%s","updated":"%s","detail":"%s"}\n' \
        "$(json_escape "${step}")" "$(json_escape "${status}")" "$(json_escape "${report}")" \
        "$(json_escape "${sha}")" "${attempt:-0}" "$(json_escape "${started}")" \
        "$(auto_now)" "$(json_escape "${detail}")" > "${tmp}" || return 1
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${m}" || return 1
}

auto_step_begin() {
    local step="$1" m prev=0
    m="$(auto_marker_path "${step}")"
    if [ -f "${m}" ]; then
        prev="$(migrate_state_int "${m}" attempt 2>/dev/null || true)"
        case "${prev}" in ''|*[!0-9]*) prev=0 ;; esac
    fi
    AUTO_STEP_ATTEMPT=$((prev + 1))
    AUTO_STEP_STARTED="$(auto_now)"
    AUTO_CURRENT_STEP="${step}"
    AUTO_PHASE="${step}"
    auto_write_marker "${step}" "running" "" "" "${AUTO_STEP_ATTEMPT}" "${AUTO_STEP_STARTED}" ""
}

auto_step_finish() {
    # $1 step, $2 status (done|skipped|planned|prepared), $3 report (relative
    # or empty), $4 detail
    local step="$1" status="$2" report="$3" detail="$4" sha="" path
    if [ -n "${report}" ]; then
        path="${AUTO_RUN_DIR}/${report}"
        if [ ! -f "${path}" ]; then
            auto_fail "step ${step} report missing: ${report}"
        fi
        sha="$(migrate_sha256_file "${path}")"
        case "${sha}" in
            ''|*[!0-9a-f]*) auto_fail "cannot hash step ${step} report: ${report}" ;;
        esac
    fi
    auto_write_marker "${step}" "${status}" "${report}" "${sha}" "${AUTO_STEP_ATTEMPT}" "${AUTO_STEP_STARTED}" "${detail}"
    log "step ${step}: ${status}${sha:+ report=${report} sha256=${sha}}${detail:+ (${detail})}"
    auto_write_state || true
}

auto_step_satisfied() {
    # A completed checkpoint is reusable only when its report still hashes to
    # the recorded sha256. A changed/missing report is fail-closed.
    local step="$1" m st rep sha cur
    m="$(auto_marker_path "${step}")"
    [ -f "${m}" ] || return 1
    st="$(migrate_state_str "${m}" status)"
    case "${st}" in
        done|skipped) ;;
        *) return 1 ;;
    esac
    rep="$(migrate_state_str "${m}" report)"
    sha="$(migrate_state_str "${m}" sha256)"
    if [ -n "${sha}" ]; then
        if [ -z "${rep}" ] || [ ! -f "${AUTO_RUN_DIR}/${rep}" ]; then
            auto_block "checkpoint ${step} (${AUTO_MODE}): report ${rep:-<none>} is missing; refusing to reuse ${AUTO_STATE_FILE}; use a new --run-dir"
        fi
        cur="$(migrate_sha256_file "${AUTO_RUN_DIR}/${rep}")"
        if [ "${cur}" != "${sha}" ]; then
            auto_block "checkpoint ${step} (${AUTO_MODE}): report ${rep} sha256 changed; refusing to reuse ${AUTO_STATE_FILE}; use a new --run-dir"
        fi
    fi
    return 0
}

auto_skip_if_done() {
    local step="$1"
    if auto_step_satisfied "${step}"; then
        log "step ${step}: checkpoint verified (${AUTO_MODE}); skipping"
        return 0
    fi
    return 1
}

auto_write_state() {
    [ -n "${AUTO_STATE_FILE}" ] || return 0
    AUTO_UPDATED_AT="$(auto_now)"
    local tmp="${AUTO_STATE_FILE}.tmp.$$"
    local step m st rep sha att started updated detail first=1
    local rec=""
    [ -f "${AUTO_RUN_DIR}/${AUTO_BACKUP_REPORT}" ] && rec="${AUTO_BACKUP_REPORT}"
    local kine_present_b="false" flags_all_b="false" mat_b="false"
    [ "${AUTO_KINE_PRESENT}" = "true" ] && kine_present_b="true"
    [ "${AUTO_FLAGS_ALL_ON}" = "true" ] && flags_all_b="true"
    [ "${AUTO_MAT_CUTOVER}" = "true" ] && mat_b="true"
    {
        printf '{\n'
        printf '  "schema": 1,\n'
        printf '  "command": "migrate-auto",\n'
        printf '  "run_id": "%s",\n' "$(json_escape "${AUTO_RUN_ID}")"
        printf '  "attempt": %s,\n' "${AUTO_ATTEMPT}"
        printf '  "mode": "%s",\n' "$(json_escape "${AUTO_MODE}")"
        printf '  "status": "%s",\n' "$(json_escape "${AUTO_STATUS}")"
        printf '  "phase": "%s",\n' "$(json_escape "${AUTO_PHASE}")"
        printf '  "detail": "%s",\n' "$(json_escape "${AUTO_DETAIL}")"
        printf '  "classification": "%s",\n' "$(json_escape "${AUTO_CLASS}")"
        printf '  "input_fingerprint": "%s",\n' "$(json_escape "${AUTO_INPUT_FINGERPRINT}")"
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "service_container": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_CONTAINER}")"
        printf '  "db_container": "%s",\n' "$(json_escape "${AUTO_DB_CONTAINER_RESOLVED}")"
        printf '  "kine_target": "%s",\n' "$(json_escape "${AUTO_KINE_TARGET}")"
        printf '  "kine_mode": "%s",\n' "$(json_escape "${AUTO_KINE_MODE}")"
        printf '  "kine_present": %s,\n' "${kine_present_b}"
        printf '  "backup_dir": "%s",\n' "$(json_escape "${AUTO_BACKUP_DIR}")"
        printf '  "export_dir": "%s",\n' "$(json_escape "${AUTO_EXPORT_DIR}")"
        printf '  "recovery_point": "%s",\n' "$(json_escape "${rec}")"
        printf '  "counts": {"kine_workers": %s, "kine_teams": %s, "kine_humans": %s, "kine_managers": %s, "kine_loops": %s, "kine_external_agents": %s, "export_workers": %s, "export_teams": %s, "export_humans": %s, "export_managers": %s, "export_loops": %s, "export_external_agents": %s, "db_workers": %s, "db_teams": %s, "db_humans": %s, "db_managers": %s, "db_external_agents": %s, "db_projects": %s, "db_tasks": %s},\n' \
            "${AUTO_KINE_WORKERS:-0}" "${AUTO_KINE_TEAMS:-0}" "${AUTO_KINE_HUMANS:-0}" "${AUTO_KINE_MANAGERS:-0}" \
            "${AUTO_KINE_LOOPS:-0}" "${AUTO_KINE_EXTERNAL_AGENTS:-0}" \
            "${AUTO_EXPORT_WORKERS}" "${AUTO_EXPORT_TEAMS}" "${AUTO_EXPORT_HUMANS}" "${AUTO_EXPORT_MANAGERS}" \
            "${AUTO_EXPORT_LOOPS}" "${AUTO_EXPORT_EXTERNAL_AGENTS}" \
            "${AUTO_DB_WORKERS}" "${AUTO_DB_TEAMS}" "${AUTO_DB_HUMANS}" "${AUTO_DB_MANAGERS}" \
            "${AUTO_DB_EXTERNAL_AGENTS}" "${AUTO_DB_PROJECTS}" "${AUTO_DB_TASKS}"
        printf '  "flags": {"all_on": %s, "missing": "%s", "mat_cutover": %s, "routes_cutover": "%s"},\n' \
            "${flags_all_b}" "$(json_escape "${AUTO_FLAGS_MISSING}")" "${mat_b}" "$(json_escape "${AUTO_ROUTES_CUTOVER}")"
        printf '  "started_at": "%s",\n' "$(json_escape "${AUTO_STARTED_AT}")"
        printf '  "first_started_at": "%s",\n' "$(json_escape "${AUTO_FIRST_STARTED_AT}")"
        printf '  "updated_at": "%s",\n' "$(json_escape "${AUTO_UPDATED_AT}")"
        printf '  "steps": {\n'
        for step in ${AUTO_STEPS}; do
            m="$(auto_marker_path "${step}")"
            if [ -f "${m}" ]; then
                st="$(migrate_state_str "${m}" status)"
                rep="$(migrate_state_str "${m}" report)"
                sha="$(migrate_state_str "${m}" sha256)"
                att="$(migrate_state_int "${m}" attempt)"
                started="$(migrate_state_str "${m}" started)"
                updated="$(migrate_state_str "${m}" updated)"
                detail="$(migrate_state_str "${m}" detail)"
            else
                st="pending"; rep=""; sha=""; att=0; started=""; updated=""; detail=""
            fi
            [ "${first}" = "1" ] || printf ',\n'
            first=0
            printf '    "%s": {"status": "%s", "report": "%s", "sha256": "%s", "attempt": %s, "started": "%s", "updated": "%s", "detail": "%s"}' \
                "$(json_escape "${step}")" "$(json_escape "${st}")" "$(json_escape "${rep}")" \
                "$(json_escape "${sha}")" "${att:-0}" "$(json_escape "${started}")" \
                "$(json_escape "${updated}")" "$(json_escape "${detail}")"
        done
        printf '\n  }\n'
        printf '}\n'
    } > "${tmp}" || return 1
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${AUTO_STATE_FILE}" || return 1
}

auto_print_rollback() {
    local cutover_applied="false" backup="${AUTO_BACKUP_DIR}"
    if [ -f "${AUTO_RUN_DIR}/reports/cutover.json" ] && [ "$(auto_report_bool "reports/cutover.json" cutover_applied)" = "true" ]; then
        cutover_applied="true"
    fi
    log "ROLLBACK: run_dir=${AUTO_RUN_DIR} backup_dir=${backup}"
    if [ -f "${backup}/recovery-point.json" ]; then
        log "ROLLBACK: recovery point: ${backup}/recovery-point.json"
    fi
    if [ -f "${backup}/kine/agentteams.db" ]; then
        log "ROLLBACK: kine snapshot: ${backup}/kine/agentteams.db (manifest ${backup}/kine/agentteams-kine.manifest.json); stop the controller, copy it in, then:"
        log "ROLLBACK:   docker cp ${backup}/kine/agentteams.db <controller>:/tmp/at-kine-restore.db && docker exec <controller> agentteams-kine-restore -snapshot /tmp/at-kine-restore.db -target /data/agentteams-controller/agentteams.db -force (remove -wal/-shm first; controller stopped)"
    else
        log "ROLLBACK: no kine snapshot was taken (no-kine path or backup not reached)"
    fi
    if [ -f "${backup}/db/all.sql" ]; then
        log "ROLLBACK: DB dump: ${backup}/db/all.sql; restore with mysqldump-compatible mysql using the service DB credentials (never printed):"
        log "ROLLBACK:   docker exec -i <db-container> sh -c 'exec mysql --defaults-extra-file=<cnf> ...' < ${backup}/db/all.sql (see backup/recovery-point.json for the database list)"
    else
        log "ROLLBACK: no DB dump was taken"
    fi
    log "ROLLBACK: env/image inventory: ${backup}/controller.env, ${backup}/service.env, ${backup}/images.txt"
    if [ "${cutover_applied}" = "true" ]; then
        log "ROLLBACK: cutover was applied; new service writes do not reach kine - restore the recovery point and the old controller/service images, documenting the write window"
    else
        log "ROLLBACK: cutover was NOT applied; the old controller/service env, images and kine data are unchanged by this chain, so no data restore is needed for a pre-cutover failure"
    fi
}

auto_finish_fail() {
    local status="$1" detail="$2" code="${3:-$EXIT_GATE}"
    AUTO_STATUS="${status}"
    AUTO_DETAIL="${detail}"
    auto_write_state || true
    log "ERROR: ${detail}"
    auto_print_rollback
    if [ "${JSON}" = "1" ] && [ -f "${AUTO_STATE_FILE}" ]; then
        cat "${AUTO_STATE_FILE}"
    fi
    exit "${code}"
}

auto_fail() {
    auto_finish_fail "failed" "$1" "${2:-$EXIT_GATE}"
}

auto_block() {
    auto_finish_fail "blocked" "$1" "${2:-$EXIT_GATE}"
}

auto_maybe_stop() {
    local step="$1"
    [ -n "${AUTO_STOP_AFTER}" ] || return 0
    [ "${AUTO_STOP_AFTER}" = "${step}" ] || return 0
    AUTO_STATUS="paused"
    AUTO_DETAIL="stopped after ${step}; resume with the same --run-dir and without --stop-after"
    AUTO_PHASE="${step}"
    auto_write_state || true
    log "chain paused after ${step} (run-dir=${AUTO_RUN_DIR}); resume with the same --run-dir"
    if [ "${JSON}" = "1" ] && [ -f "${AUTO_STATE_FILE}" ]; then
        cat "${AUTO_STATE_FILE}"
    fi
    exit "${EXIT_OK}"
}

auto_validate_flags() {
    if [ "${AUTO_APPLY}" = "1" ]; then
        if [ "${DRY_RUN}" = "1" ]; then
            die "usage: --apply and --dry-run are mutually exclusive" "${EXIT_USAGE}"
        fi
        if [ "${YES}" != "1" ]; then
            die "usage: --apply requires explicit --yes" "${EXIT_USAGE}"
        fi
        if [ "${MIGRATE_MAINTENANCE_ACK}" != "1" ]; then
            die "usage: --apply requires --maintenance-ack (Manager/Workers/legacy writers frozen)" "${EXIT_USAGE}"
        fi
    fi
    if [ "${MIGRATE_SKIP_ROOMS}" = "1" ] && [ "${MIGRATE_CREATE_ROOMS}" = "1" ]; then
        die "usage: --skip-rooms cannot be combined with --create-rooms" "${EXIT_USAGE}"
    fi
    if [ "${AUTO_SKIP_CORPUS}" = "1" ] && [ -n "${AUTO_CORPUS_DIR}" ]; then
        die "usage: --skip-corpus cannot be combined with --corpus-dir" "${EXIT_USAGE}"
    fi
    case "${AUTO_KINE_TARGET}" in
        on|off) ;;
        *) die "usage: --kine must be 'on' or 'off'" "${EXIT_USAGE}" ;;
    esac
    case "${AUTO_STOP_AFTER}" in
        ''|preflight|backup|export|classify|import|corpus|room_acl|cutover|verify|finalize) ;;
        *) die "usage: --stop-after must be one of: ${AUTO_STEPS} finalize" "${EXIT_USAGE}" ;;
    esac
    if [ "${AUTO_APPLY_CUTOVER}" = "1" ] && [ "${AUTO_APPLY}" != "1" ]; then
        die "usage: --apply-cutover requires --apply" "${EXIT_USAGE}"
    fi
    if ! migrate_valid_name "${MIGRATE_SERVICE_CONTAINER}"; then
        die "usage: invalid --service-container name" "${EXIT_USAGE}"
    fi
    if ! migrate_valid_name "${CONTROLLER_NAME}"; then
        die "usage: invalid --controller-name" "${EXIT_USAGE}"
    fi
    if [ -n "${AUTO_DB_CONTAINER}" ] && ! migrate_valid_name "${AUTO_DB_CONTAINER}"; then
        die "usage: invalid --db-container name" "${EXIT_USAGE}"
    fi
    if [ -n "${AUTO_CORPUS_DIR}" ]; then
        if [ ! -d "${AUTO_CORPUS_DIR}" ] || [ ! -r "${AUTO_CORPUS_DIR}" ]; then
            die "usage: --corpus-dir is not a readable directory: ${AUTO_CORPUS_DIR}" "${EXIT_USAGE}"
        fi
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
}

auto_prepare_paths() {
    umask 077
    if [ -z "${AUTO_RUN_DIR}" ]; then
        AUTO_RUN_DIR="${HOME:-${TMPDIR:-/tmp}}/agentteams-migration-runs/$(date -u +%Y%m%dT%H%M%SZ)-$$"
    fi
    if [ -e "${AUTO_RUN_DIR}" ] && [ ! -d "${AUTO_RUN_DIR}" ]; then
        die "run dir exists and is not a directory: ${AUTO_RUN_DIR}" "${EXIT_USAGE}"
    fi
    mkdir -p "${AUTO_RUN_DIR}" || die "cannot create run dir: ${AUTO_RUN_DIR}" "${EXIT_GATE}"
    chmod 700 "${AUTO_RUN_DIR}" 2>/dev/null || true
    if ! AUTO_RUN_DIR="$(cd "${AUTO_RUN_DIR}" && pwd)"; then
        die "cannot resolve run dir: ${AUTO_RUN_DIR}" "${EXIT_GATE}"
    fi
    AUTO_STATE_FILE="${AUTO_RUN_DIR}/state.json"
    AUTO_MARKER_DIR="${AUTO_RUN_DIR}/markers"
    AUTO_REPORT_DIR="${AUTO_RUN_DIR}/reports"
    AUTO_EXPORT_DIR="${AUTO_RUN_DIR}/export"
    AUTO_LEGACY_DIR="${AUTO_RUN_DIR}/legacy"
    mkdir -p "${AUTO_MARKER_DIR}" "${AUTO_REPORT_DIR}" || die "cannot create run subdirs under ${AUTO_RUN_DIR}" "${EXIT_GATE}"
    if [ -z "${AUTO_BACKUP_DIR}" ]; then
        if [ -n "${BACKUP_DIR}" ]; then
            AUTO_BACKUP_DIR="${BACKUP_DIR}"
        else
            AUTO_BACKUP_DIR="${AUTO_RUN_DIR}/backup"
        fi
    fi
    if [ -e "${AUTO_BACKUP_DIR}" ] && [ ! -d "${AUTO_BACKUP_DIR}" ]; then
        die "backup dir exists and is not a directory: ${AUTO_BACKUP_DIR}" "${EXIT_USAGE}"
    fi
    mkdir -p "${AUTO_BACKUP_DIR}" || die "cannot create backup dir: ${AUTO_BACKUP_DIR}" "${EXIT_GATE}"
    chmod 700 "${AUTO_BACKUP_DIR}" 2>/dev/null || true
    if ! AUTO_BACKUP_DIR="$(cd "${AUTO_BACKUP_DIR}" && pwd)"; then
        die "cannot resolve backup dir: ${AUTO_BACKUP_DIR}" "${EXIT_GATE}"
    fi
    if [ -n "${AUTO_CORPUS_DIR}" ]; then
        if ! AUTO_CORPUS_DIR="$(cd "${AUTO_CORPUS_DIR}" 2>/dev/null && pwd)"; then
            die "cannot resolve --corpus-dir: ${AUTO_CORPUS_DIR}" "${EXIT_USAGE}"
        fi
    fi
    if [ -z "${LOG_FILE}" ]; then
        LOG_FILE="${AUTO_RUN_DIR}/migrate-auto.log"
    fi
}

auto_compute_fingerprint() {
    local owner_hash=""
    if [ -n "${MIGRATE_OWNER_MAP}" ]; then
        owner_hash="$(migrate_sha256_file "${MIGRATE_OWNER_MAP}")" || die "cannot hash --owner-map" "${EXIT_GATE}"
    fi
    local db="${AUTO_DB_CONTAINER}"
    local text="schema=1|controller=${CONTROLLER_NAME}|service=${MIGRATE_SERVICE_CONTAINER}|db=${db}|kine_target=${AUTO_KINE_TARGET}|skip_rooms=${MIGRATE_SKIP_ROOMS}|create_rooms=${MIGRATE_CREATE_ROOMS}|accept_owner=${MIGRATE_ACCEPT_NEEDS_OWNER}|owner_map_sha=${owner_hash}|exclude_projects=${MIGRATE_EXCLUDE_PROJECTS}|corpus_dir=${AUTO_CORPUS_DIR}|skip_corpus=${AUTO_SKIP_CORPUS}|reconcile_import=${AUTO_RECONCILE_IMPORT}|allow_unmigrated_loops=${AUTO_ALLOW_UNMIGRATED_LOOPS}|allow_no_db=${AUTO_ALLOW_NO_DB_DUMP}|allow_missing_kine=${AUTO_ALLOW_MISSING_KINE_COUNTS}|backup_dir=${AUTO_BACKUP_DIR}"
    AUTO_INPUT_FINGERPRINT="$(migrate_sha256_text "${text}")" || die "cannot compute input fingerprint" "${EXIT_GATE}"
}

auto_check_existing_state() {
    [ -f "${AUTO_STATE_FILE}" ] || return 0
    local prev_fp prev_mode prev_attempt prev_run prev_started
    prev_fp="$(migrate_state_str "${AUTO_STATE_FILE}" input_fingerprint)"
    case "${prev_fp}" in
        ''|*[!0-9a-f]*) die "refusing to reuse ${AUTO_STATE_FILE}: not an auto-migration run state; use a new --run-dir" "${EXIT_GATE}" ;;
    esac
    if [ "${prev_fp}" != "${AUTO_INPUT_FINGERPRINT}" ]; then
        die "refusing to reuse ${AUTO_STATE_FILE}: auto-migration inputs changed; use a new --run-dir" "${EXIT_GATE}"
    fi
    prev_mode="$(migrate_state_str "${AUTO_STATE_FILE}" mode)"
    case "${prev_mode}" in
        dry-run|apply) ;;
        *) die "refusing to reuse ${AUTO_STATE_FILE}: missing run mode; use a new --run-dir" "${EXIT_GATE}" ;;
    esac
    if [ "${prev_mode}" = "apply" ] && [ "${AUTO_APPLY}" != "1" ]; then
        die "run dir already contains an apply run: ${AUTO_RUN_DIR}; use a new --run-dir for read-only review" "${EXIT_GATE}"
    fi
    prev_attempt="$(migrate_state_int "${AUTO_STATE_FILE}" attempt)"
    case "${prev_attempt}" in ''|*[!0-9]*) prev_attempt=1 ;; esac
    AUTO_ATTEMPT=$((prev_attempt + 1))
    prev_run="$(migrate_state_str "${AUTO_STATE_FILE}" run_id)"
    [ -n "${prev_run}" ] && AUTO_RUN_ID="${prev_run}"
    prev_started="$(migrate_state_str "${AUTO_STATE_FILE}" started_at)"
    [ -n "${prev_started}" ] && AUTO_FIRST_STARTED_AT="${prev_started}"
    AUTO_PREV_STATUS="$(migrate_state_str "${AUTO_STATE_FILE}" status)"
    AUTO_PREV_MODE="${prev_mode}"
}

auto_init_state() {
    local now
    now="$(auto_now)"
    AUTO_STARTED_AT="${now}"
    [ -n "${AUTO_FIRST_STARTED_AT}" ] || AUTO_FIRST_STARTED_AT="${now}"
    if [ -z "${AUTO_RUN_ID}" ]; then
        AUTO_RUN_ID="$(date -u +%Y%m%dT%H%M%SZ)-$$"
    fi
    if [ "${AUTO_APPLY}" = "1" ]; then AUTO_MODE="apply"; else AUTO_MODE="dry-run"; fi
    AUTO_STATUS="running"
    AUTO_PHASE="init"
    AUTO_DETAIL=""
    auto_write_state || die "cannot write auto-migration state: ${AUTO_STATE_FILE}" "${EXIT_GATE}"
}

auto_all_steps_satisfied() {
    local step
    for step in ${AUTO_STEPS}; do
        auto_step_satisfied "${step}" || return 1
    done
    return 0
}

# ---------------------------------------------------------------------------
# Chain probes: env, DB, kine counts, export counts, flags
# ---------------------------------------------------------------------------
auto_env_value() {
    migrate_container_env_value "$1" "$2"
}

auto_env_set() {
    migrate_env_nonempty "$1" "$2"
}

auto_bin_present_in() {
    "${DOCKER_CMD}" exec "$1" test -x "/usr/local/bin/$2" >/dev/null 2>&1
}

# Copy a host directory into a container and remove temp paths there.
# `docker cp` preserves the host uid/mode, which breaks tools that run as a
# non-root container user (agentteams-service runs as uid 10001). Streaming a
# tar through `docker exec -i` makes the container user own and read the files;
# cleanup falls back to `exec -u 0` only for paths created by other means.
auto_copy_dir_to_container() {
    local src="$1" container="$2" dest="$3"
    tar -C "${src}" -cf - . 2>/dev/null | "${DOCKER_CMD}" exec -i "${container}" sh -c 'mkdir -p "$1" && tar -C "$1" -xf -' sh "${dest}"
}

auto_container_rm() {
    "${DOCKER_CMD}" exec "$1" rm -rf "$2" >/dev/null 2>&1 \
        || "${DOCKER_CMD}" exec -u 0 "$1" rm -rf "$2" >/dev/null 2>&1 || true
}

# Count the live business CRs in a kine SQLite database, read-only. kine keeps
# multiple revisions per name (and deletionTimestamp tombstones), so the count
# is distinct object names at their latest revision, excluding tombstones. This
# matches what the controller export/API reports (verified on r185: 21 workers
# / 4 teams from 133/74 raw kine rows).
auto_kine_counts() {
    local path="$1"
    "${DOCKER_CMD}" exec -i "${CONTROLLER_NAME}" python3 - "${path}" <<'PY' 2>/dev/null
import json, sqlite3, sys
path = sys.argv[1]
try:
    con = sqlite3.connect("file:" + path + "?mode=ro", uri=True)
    cur = con.cursor()
    latest = {}
    for name, value in cur.execute(
        "select name, value from kine where deleted=0 and name like '/registry/agentteams.io/%' order by id"
    ):
        latest[name] = value
    counts = {"workers": 0, "teams": 0, "humans": 0, "managers": 0,
              "loops": 0, "modelAccessTables": 0, "externalAgents": 0}
    kind_map = {"workers": "workers", "teams": "teams", "humans": "humans",
                "managers": "managers", "loops": "loops",
                "modelaccesstables": "modelAccessTables",
                "externalagents": "externalAgents"}
    for name, value in latest.items():
        parts = name.split("/")
        if len(parts) < 5:
            continue
        kind = kind_map.get(parts[3])
        if not kind:
            continue
        try:
            doc = json.loads(value)
        except Exception:
            continue
        md = doc.get("metadata") or {}
        if md.get("deletionTimestamp"):
            continue
        counts[kind] += 1
    print(json.dumps(counts, sort_keys=True))
except Exception as exc:
    sys.stderr.write(str(exc) + "\n")
    sys.exit(1)
PY
}

auto_set_kine_counts_from_file() {
    local f="$1" w t h mg l mat ea
    [ -s "${f}" ] || return 1
    w="$(migrate_json_int "${f}" workers)"; t="$(migrate_json_int "${f}" teams)"
    h="$(migrate_json_int "${f}" humans)"; mg="$(migrate_json_int "${f}" managers)"
    l="$(migrate_json_int "${f}" loops)"; mat="$(migrate_json_int "${f}" modelAccessTables)"
    ea="$(migrate_json_int "${f}" externalAgents)"
    case "${w}" in ''|*[!0-9]*) return 1 ;; esac
    case "${t}" in ''|*[!0-9]*) return 1 ;; esac
    case "${h}" in ''|*[!0-9]*) return 1 ;; esac
    case "${mg}" in ''|*[!0-9]*) return 1 ;; esac
    [ -n "${l}" ] || l=0
    [ -n "${mat}" ] || mat=0
    [ -n "${ea}" ] || ea=0
    AUTO_KINE_WORKERS="${w}"
    AUTO_KINE_TEAMS="${t}"
    AUTO_KINE_HUMANS="${h}"
    AUTO_KINE_MANAGERS="${mg}"
    AUTO_KINE_LOOPS="${l}"
    AUTO_KINE_MODEL_ACCESS_TABLES="${mat}"
    AUTO_KINE_EXTERNAL_AGENTS="${ea}"
    AUTO_KINE_TOTAL=$((w + t + h + mg + l + mat + ea))
    AUTO_KINE_COUNTS_AVAILABLE="true"
    return 0
}

auto_read_export_counts() {
    local mf="${AUTO_EXPORT_DIR}/manifest.json" w t h mg l mat ea
    [ -f "${mf}" ] || return 1
    w="$(migrate_json_int "${mf}" workers)"
    t="$(migrate_json_int "${mf}" teams)"
    h="$(migrate_json_int "${mf}" humans)"
    mg="$(migrate_json_int "${mf}" managers)"
    l="$(migrate_json_int "${mf}" loops)"
    mat="$(migrate_json_int "${mf}" modelAccessTables)"
    ea="$(migrate_json_int "${mf}" externalAgents)"
    case "${w}" in ''|*[!0-9]*) return 1 ;; esac
    case "${t}" in ''|*[!0-9]*) return 1 ;; esac
    case "${h}" in ''|*[!0-9]*) return 1 ;; esac
    case "${mg}" in ''|*[!0-9]*) return 1 ;; esac
    [ -n "${l}" ] || l=0
    [ -n "${mat}" ] || mat=0
    [ -n "${ea}" ] || ea=0
    AUTO_EXPORT_WORKERS="${w}"
    AUTO_EXPORT_TEAMS="${t}"
    AUTO_EXPORT_HUMANS="${h}"
    AUTO_EXPORT_MANAGERS="${mg}"
    AUTO_EXPORT_LOOPS="${l}"
    AUTO_EXPORT_MODEL_ACCESS_TABLES="${mat}"
    AUTO_EXPORT_EXTERNAL_AGENTS="${ea}"
    AUTO_EXPORT_TOTAL=$((w + t + h + mg + l + mat + ea))
    return 0
}

auto_collect_kine() {
    local v
    AUTO_KINE_MODE="on"
    v="$(auto_env_value "${CONTROLLER_NAME}" AGENTTEAMS_KINE)"
    case "$(printf '%s' "${v}" | tr 'A-Z' 'a-z')" in
        off|0|false|no) AUTO_KINE_MODE="off" ;;
    esac
    AUTO_KINE_PRESENT="false"
    if "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" test -f /data/agentteams-controller/agentteams.db >/dev/null 2>&1; then
        AUTO_KINE_PRESENT="true"
    fi
    AUTO_KINE_ACTIVE="false"
    if [ "${AUTO_KINE_PRESENT}" = "true" ] && [ "${AUTO_KINE_MODE}" != "off" ]; then
        AUTO_KINE_ACTIVE="true"
    fi
}

auto_collect_flags() {
    local f v missing="" all="true"
    for f in ${AUTO_RESOURCE_FLAGS} ${AUTO_TASKFORGE_FLAGS}; do
        v="$(auto_env_value "${CONTROLLER_NAME}" "${f}")"
        if ! migrate_is_truthy "${v}"; then
            all="false"
            missing="${missing:+${missing},}${f}"
        fi
    done
    AUTO_FLAGS_ALL_ON="${all}"
    AUTO_FLAGS_MISSING="${missing}"
    AUTO_MAT_CUTOVER="false"
    if migrate_is_truthy "$(auto_env_value "${CONTROLLER_NAME}" AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER)"; then
        AUTO_MAT_CUTOVER="true"
    fi
    AUTO_ROUTES_CUTOVER="false"
    if migrate_is_truthy "$(auto_env_value "${CONTROLLER_NAME}" AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER)"; then
        AUTO_ROUTES_CUTOVER="true"
    fi
}

# Parse user[:pass]@tcp(host:port)/db from a Go MySQL DSN, without printing it.
auto_parse_service_dsn() {
    local dsn userinfo rest hostport dbpart
    AUTO_DB_HOST=""
    AUTO_DB_PORT="3306"
    AUTO_DB_USER="root"
    AUTO_DB_PASS=""
    AUTO_DB_DSN_DB=""
    dsn="$(auto_env_value "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_SERVICE_WORK_DSN)"
    if [ -z "${dsn}" ]; then
        dsn="$(auto_env_value "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_SERVICE_RES_DSN)"
    fi
    [ -n "${dsn}" ] || return 1
    case "${dsn}" in
        *@tcp\(*) ;;
        *) return 1 ;;
    esac
    userinfo="${dsn%@tcp(*}"
    rest="${dsn#*@tcp(}"
    hostport="${rest%%)*}"
    hostport="${hostport%%\?*}"
    AUTO_DB_HOST="${hostport%:*}"
    case "${hostport}" in
        *:*) AUTO_DB_PORT="${hostport##*:}" ;;
    esac
    AUTO_DB_HOST="${AUTO_DB_HOST%%/*}"
    dbpart="${rest#*)/}"
    AUTO_DB_DSN_DB="${dbpart%%\?*}"
    case "${userinfo}" in
        *:*) AUTO_DB_USER="${userinfo%%:*}"; AUTO_DB_PASS="${userinfo#*:}" ;;
        *) AUTO_DB_USER="${userinfo}"; AUTO_DB_PASS="" ;;
    esac
    [ -n "${AUTO_DB_HOST}" ] || return 1
    return 0
}

auto_db_client_host() {
    if [ "${AUTO_DB_CONTAINER_RESOLVED}" = "${AUTO_DB_HOST}" ]; then
        printf '127.0.0.1'
    else
        printf '%s' "${AUTO_DB_HOST}"
    fi
}

# Credentials are streamed on stdin into a short-lived defaults-extra-file
# inside the DB container; they never appear in the CLI args, logs or reports.
auto_db_cnf() {
    printf '[client]\nuser=%s\npassword=%s\nhost=%s\nport=%s\n' \
        "${AUTO_DB_USER}" "${AUTO_DB_PASS}" "$(auto_db_client_host)" "${AUTO_DB_PORT}"
}

auto_db_exec() {
    local sql="$1"
    auto_db_cnf | "${DOCKER_CMD}" exec -i "${AUTO_DB_CONTAINER_RESOLVED}" sh -c 'cnf=$(mktemp 2>/dev/null || echo /tmp/at-my.$$); trap "rm -f $cnf" EXIT; cat > "$cnf" || exit 1; exec mysql --defaults-extra-file="$cnf" -N -B -e "$1"' sh "${sql}"
}

auto_db_dump() {
    local dbs=("$@")
    auto_db_cnf | "${DOCKER_CMD}" exec -i "${AUTO_DB_CONTAINER_RESOLVED}" sh -c 'cnf=$(mktemp 2>/dev/null || echo /tmp/at-my.$$); trap "rm -f $cnf" EXIT; cat > "$cnf" || exit 1; exec mysqldump --defaults-extra-file="$cnf" --single-transaction --skip-lock-tables --databases "$@"' sh "${dbs[@]}"
}

auto_db_resolve() {
    AUTO_DB_CONTAINER_RESOLVED=""
    AUTO_DB_COUNTS_AVAILABLE="false"
    if [ "${AUTO_ALLOW_NO_DB_DUMP}" = "1" ]; then
        log "note: --allow-no-db-dump: DB dump/counts are skipped"
        return 0
    fi
    if ! auto_parse_service_dsn; then
        warn "service container has no readable MySQL DSN (AGENTTEAMS_SERVICE_WORK_DSN/RES_DSN); DB counts/dump unavailable"
        return 0
    fi
    local c="${AUTO_DB_CONTAINER}"
    if [ -z "${c}" ] && container_exists "${AUTO_DB_HOST}"; then
        c="${AUTO_DB_HOST}"
    fi
    if [ -z "${c}" ]; then
        warn "DB host '${AUTO_DB_HOST}' is not a container; pass --db-container NAME (container running mysql/mysqldump) or --allow-no-db-dump"
        return 0
    fi
    if ! container_exists "${c}"; then
        warn "DB container not found: ${c}; pass --db-container NAME or --allow-no-db-dump"
        return 0
    fi
    if ! "${DOCKER_CMD}" exec "${c}" sh -c 'command -v mysql >/dev/null 2>&1 && command -v mysqldump >/dev/null 2>&1' >/dev/null 2>&1; then
        warn "DB container ${c} lacks mysql/mysqldump; pass --db-container NAME or --allow-no-db-dump"
        return 0
    fi
    AUTO_DB_CONTAINER_RESOLVED="${c}"
}

auto_db_query_counts() {
    [ -n "${AUTO_DB_CONTAINER_RESOLVED}" ] || return 1
    AUTO_DB_HUMANS=0
    AUTO_DB_WORKERS=0
    AUTO_DB_TEAMS=0
    AUTO_DB_MANAGERS=0
    AUTO_DB_EXTERNAL_AGENTS=0
    AUTO_DB_MODEL_ACCESS_TABLES=0
    AUTO_DB_PROJECTS=0
    AUTO_DB_TASKS=0
    local existing entries entry label table sql="" out line count
    existing="$(auto_db_exec "SELECT CONCAT(table_schema,'.',table_name) FROM information_schema.tables WHERE table_schema IN ('res','work')")" || return 1
    entries="humans:res.humans workers:res.workers teams:res.teams managers:res.managers external_agents:res.external_agents model_access_tables:res.model_access_tables projects:work.projects tasks:work.tasks"
    for entry in ${entries}; do
        label="${entry%%:*}"
        table="${entry#*:}"
        if printf '%s\n' "${existing}" | grep -qxF -- "${table}"; then
            sql="${sql}${sql:+ UNION ALL }SELECT '${label}', COUNT(*) FROM ${table}"
        fi
    done
    if [ -n "${sql}" ]; then
        out="$(auto_db_exec "${sql}")" || return 1
        while IFS=$'\t' read -r label count; do
            [ -n "${label}" ] || continue
            case "${count}" in ''|*[!0-9]*) continue ;; esac
            case "${label}" in
                humans) AUTO_DB_HUMANS="${count}" ;;
                workers) AUTO_DB_WORKERS="${count}" ;;
                teams) AUTO_DB_TEAMS="${count}" ;;
                managers) AUTO_DB_MANAGERS="${count}" ;;
                external_agents) AUTO_DB_EXTERNAL_AGENTS="${count}" ;;
                model_access_tables) AUTO_DB_MODEL_ACCESS_TABLES="${count}" ;;
                projects) AUTO_DB_PROJECTS="${count}" ;;
                tasks) AUTO_DB_TASKS="${count}" ;;
            esac
        done <<EOF
${out}
EOF
    fi
    AUTO_DB_COUNTS_AVAILABLE="true"
    return 0
}

auto_db_key_total() {
    printf '%s' "$((AUTO_DB_HUMANS + AUTO_DB_WORKERS + AUTO_DB_TEAMS + AUTO_DB_MANAGERS))"
}

# ---------------------------------------------------------------------------
# Step 0: preflight (read-only probe + gates)
# ---------------------------------------------------------------------------
auto_preflight() {
    auto_step_begin preflight
    AUTO_PHASE="preflight"
    log "preflight: containers, env, tools, kine/DB counts, flags"

    container_exists "${CONTROLLER_NAME}" || auto_block "controller container not found: ${CONTROLLER_NAME}"
    container_exists "${MIGRATE_SERVICE_CONTAINER}" || auto_block "service container not found: ${MIGRATE_SERVICE_CONTAINER}"
    migrate_container_running "${MIGRATE_SERVICE_CONTAINER}" || auto_block "service container is not running: ${MIGRATE_SERVICE_CONTAINER}"
    migrate_container_running "${CONTROLLER_NAME}" || auto_block "controller container is not running: ${CONTROLLER_NAME}"

    AUTO_CTRL_IMAGE="$(inspect_fmt '{{.Config.Image}}' "${CONTROLLER_NAME}")"
    AUTO_SVC_IMAGE="$(inspect_fmt '{{.Config.Image}}' "${MIGRATE_SERVICE_CONTAINER}")"
    [ -n "${AUTO_CTRL_IMAGE}" ] || auto_block "cannot read the controller image from ${CONTROLLER_NAME}"
    [ -n "${AUTO_SVC_IMAGE}" ] || auto_block "cannot read the service image from ${MIGRATE_SERVICE_CONTAINER}"

    # service <-> controller relationship (same checks as `migrate`)
    local svc_ctrl_url ctrl_svc_url
    svc_ctrl_url="$(auto_env_value "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_SERVICE_CONTROLLER_URL)"
    if [ -z "${svc_ctrl_url}" ]; then
        svc_ctrl_url="$(auto_env_value "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_CONTROLLER_URL)"
    fi
    ctrl_svc_url="$(auto_env_value "${CONTROLLER_NAME}" AGENTTEAMS_SERVICE_URL)"
    if [ -z "${svc_ctrl_url}" ] || [ -z "${ctrl_svc_url}" ]; then
        auto_block "service/controller relationship is not configured: need AGENTTEAMS_SERVICE_CONTROLLER_URL on the service and AGENTTEAMS_SERVICE_URL on the controller"
    fi
    AUTO_CONTROLLER_URL="${svc_ctrl_url}"
    AUTO_SERVICE_URL="${ctrl_svc_url}"
    local svc_ctrl_host ctrl_svc_host
    svc_ctrl_host="$(migrate_url_host "${svc_ctrl_url}")"
    ctrl_svc_host="$(migrate_url_host "${ctrl_svc_url}")"
    AUTO_CONTROLLER_URL_HOST="${svc_ctrl_host}"
    if [ "${svc_ctrl_host}" != "${CONTROLLER_NAME}" ]; then
        auto_block "service/controller relationship mismatch: AGENTTEAMS_SERVICE_CONTROLLER_URL host '${svc_ctrl_host}' does not match controller container '${CONTROLLER_NAME}'"
    fi
    if [ "${ctrl_svc_host}" != "${MIGRATE_SERVICE_CONTAINER}" ]; then
        auto_block "service/controller relationship mismatch: AGENTTEAMS_SERVICE_URL host '${ctrl_svc_host}' does not match service container '${MIGRATE_SERVICE_CONTAINER}'"
    fi

    # tool inventory
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" agentteams-export && AUTO_BIN_EXPORT="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" agentteams-import && AUTO_BIN_IMPORT="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" agentteams-verify && AUTO_BIN_VERIFY="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" agentteams-ea-import && AUTO_BIN_EA="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" project-room-migrate && AUTO_BIN_ROOM="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" project-acl-migrate && AUTO_BIN_ACL="true"
    auto_bin_present_in "${MIGRATE_SERVICE_CONTAINER}" legacy-corpus-merge && AUTO_BIN_LEGACY="true"
    auto_bin_present_in "${CONTROLLER_NAME}" agentteams-kine-backup && AUTO_BIN_KINE_BACKUP="true"
    local tar_host="false" tar_svc="false"
    if command -v tar >/dev/null 2>&1; then tar_host="true"; fi
    if "${DOCKER_CMD}" exec "${MIGRATE_SERVICE_CONTAINER}" sh -c 'command -v tar >/dev/null 2>&1' >/dev/null 2>&1; then tar_svc="true"; fi

    # kine state and flags
    auto_collect_kine
    auto_collect_flags

    # Matrix env is only needed when the room step will actually run; classify
    # blocks later (before import) when it is missing and rooms are required.
    AUTO_MATRIX_ENV_OK="false"
    if auto_env_set "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_MATRIX_URL \
        && auto_env_set "${MIGRATE_SERVICE_CONTAINER}" AGENTTEAMS_MATRIX_ADMIN_TOKEN; then
        AUTO_MATRIX_ENV_OK="true"
    fi

    # DB probe (M0 dump + counts + classification)
    auto_db_resolve
    if [ -n "${AUTO_DB_CONTAINER_RESOLVED}" ]; then
        if ! auto_db_query_counts; then
            warn "cannot query res/work table counts from ${AUTO_DB_CONTAINER_RESOLVED}; DB counts unavailable"
            AUTO_DB_COUNTS_AVAILABLE="false"
        fi
    fi
    if [ "${AUTO_DB_COUNTS_AVAILABLE}" != "true" ] && [ "${AUTO_ALLOW_NO_DB_DUMP}" != "1" ]; then
        auto_block "DB dump/counts are unavailable (no usable DB container); fix --db-container / service DSN, or pass --allow-no-db-dump for an inspection-only run"
    fi

    # read-only kine count (used for classification, backup comparison, cutover)
    AUTO_KINE_COUNTS_AVAILABLE="false"
    if [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
        local kc="${AUTO_RUN_DIR}/preflight/kine-counts.json"
        mkdir -p "$(dirname "${kc}")" || auto_fail "cannot create preflight dir"
        if auto_kine_counts "/data/agentteams-controller/agentteams.db" > "${kc}" 2>/dev/null \
            && auto_set_kine_counts_from_file "${kc}"; then
            AUTO_KINE_COUNTS_FILE="${kc}"
        else
            rm -f "${kc}" 2>/dev/null || true
            if [ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" = "1" ]; then
                warn "cannot count kine CRs read-only (python3/sqlite3 unavailable in controller); continuing because --allow-missing-kine-counts"
            else
                warn "cannot count kine CRs read-only (python3/sqlite3 unavailable in controller); the cutover count gate will require --allow-missing-kine-counts"
            fi
        fi
    fi

    # tools required by the path this installation is on
    if [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
        if [ "${tar_host}" != "true" ] || [ "${tar_svc}" != "true" ]; then
            auto_block "tar is required to stream the export/corpus into ${MIGRATE_SERVICE_CONTAINER} (host tar=${tar_host}, service tar=${tar_svc})"
        fi
        [ "${AUTO_BIN_EXPORT}" = "true" ] || auto_block "service image is missing /usr/local/bin/agentteams-export"
        [ "${AUTO_BIN_IMPORT}" = "true" ] || auto_block "service image is missing /usr/local/bin/agentteams-import"
        [ "${AUTO_BIN_VERIFY}" = "true" ] || auto_block "service image is missing /usr/local/bin/agentteams-verify"
        [ "${AUTO_BIN_KINE_BACKUP}" = "true" ] || auto_block "controller image is missing /usr/local/bin/agentteams-kine-backup"
        if [ "${MIGRATE_SKIP_ROOMS}" != "1" ] && [ "${AUTO_BIN_ROOM}" != "true" ]; then
            auto_block "service image is missing /usr/local/bin/project-room-migrate (or pass --skip-rooms)"
        fi
        [ "${AUTO_BIN_ACL}" = "true" ] || auto_block "service image is missing /usr/local/bin/project-acl-migrate"
    fi
    if [ -n "${AUTO_CORPUS_DIR}" ] && [ "${AUTO_BIN_LEGACY}" != "true" ]; then
        auto_block "service image is missing /usr/local/bin/legacy-corpus-merge (required by --corpus-dir)"
    fi

    # kine=off cutover requires an image that understands AGENTTEAMS_KINE (T-67).
    local kine_switch_supported="false"
    if auto_env_set "${CONTROLLER_NAME}" AGENTTEAMS_KINE; then
        kine_switch_supported="true"
    fi
    if [ "${AUTO_KINE_TARGET}" = "off" ] && [ "${kine_switch_supported}" != "true" ]; then
        auto_block "cutover target --kine=off requires AGENTTEAMS_KINE support on the controller (T-67); the running controller does not set AGENTTEAMS_KINE. Use --kine=on for the upgrade window or deploy the T-67 image first"
    fi

    # disk heads-up (warn only; snapshots and DB dumps are small, corpus may not be)
    local free_kb=""
    free_kb="$(df -Pk "${AUTO_BACKUP_DIR}" 2>/dev/null | awk 'NR==2 {print $4}' || true)"
    if [ -n "${free_kb}" ] && [ "${free_kb}" -lt 1048576 ] 2>/dev/null; then
        warn "less than 1 GiB free under ${AUTO_BACKUP_DIR} (${free_kb} KiB); kine/DB backups may fail"
    fi

    local report="reports/preflight.json"
    local tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    local kine_b="false" active_b="false" kc_b="false" dbc_b="false" flags_b="false" mat_b="false" mx_b="false"
    [ "${AUTO_KINE_PRESENT}" = "true" ] && kine_b="true"
    [ "${AUTO_KINE_ACTIVE}" = "true" ] && active_b="true"
    [ "${AUTO_KINE_COUNTS_AVAILABLE}" = "true" ] && kc_b="true"
    [ "${AUTO_DB_COUNTS_AVAILABLE}" = "true" ] && dbc_b="true"
    [ "${AUTO_FLAGS_ALL_ON}" = "true" ] && flags_b="true"
    [ "${AUTO_MAT_CUTOVER}" = "true" ] && mat_b="true"
    [ "${AUTO_MATRIX_ENV_OK}" = "true" ] && mx_b="true"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "mode": "%s",\n' "$(json_escape "${AUTO_MODE}")"
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "service_container": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_CONTAINER}")"
        printf '  "controller_image": "%s",\n' "$(json_escape "${AUTO_CTRL_IMAGE}")"
        printf '  "service_image": "%s",\n' "$(json_escape "${AUTO_SVC_IMAGE}")"
        printf '  "db_container": "%s",\n' "$(json_escape "${AUTO_DB_CONTAINER_RESOLVED}")"
        printf '  "db_counts_available": %s,\n' "${dbc_b}"
        printf '  "kine_present": %s,\n' "${kine_b}"
        printf '  "kine_mode": "%s",\n' "$(json_escape "${AUTO_KINE_MODE}")"
        printf '  "kine_active": %s,\n' "${active_b}"
        printf '  "kine_counts_available": %s,\n' "${kc_b}"
        printf '  "kine_counts": {"workers": %s, "teams": %s, "humans": %s, "managers": %s, "loops": %s, "model_access_tables": %s, "external_agents": %s},\n' \
            "${AUTO_KINE_WORKERS}" "${AUTO_KINE_TEAMS}" "${AUTO_KINE_HUMANS}" "${AUTO_KINE_MANAGERS}" \
            "${AUTO_KINE_LOOPS}" "${AUTO_KINE_MODEL_ACCESS_TABLES}" "${AUTO_KINE_EXTERNAL_AGENTS}"
        printf '  "db_counts": {"humans": %s, "workers": %s, "teams": %s, "managers": %s, "external_agents": %s, "model_access_tables": %s, "projects": %s, "tasks": %s},\n' \
            "${AUTO_DB_HUMANS}" "${AUTO_DB_WORKERS}" "${AUTO_DB_TEAMS}" "${AUTO_DB_MANAGERS}" \
            "${AUTO_DB_EXTERNAL_AGENTS}" "${AUTO_DB_MODEL_ACCESS_TABLES}" "${AUTO_DB_PROJECTS}" "${AUTO_DB_TASKS}"
        printf '  "flags_all_on": %s,\n' "${flags_b}"
        printf '  "flags_missing": "%s",\n' "$(json_escape "${AUTO_FLAGS_MISSING}")"
        printf '  "mat_cutover": %s,\n' "${mat_b}"
        printf '  "routes_cutover": "%s",\n' "$(json_escape "${AUTO_ROUTES_CUTOVER}")"
        printf '  "matrix_env_ok": %s,\n' "${mx_b}"
        printf '  "kine_target": "%s",\n' "$(json_escape "${AUTO_KINE_TARGET}")"
        printf '  "kine_switch_supported": %s,\n' "$([ "${kine_switch_supported}" = "true" ] && printf true || printf false)"
        printf '  "corpus_dir": "%s",\n' "$(json_escape "${AUTO_CORPUS_DIR}")"
        printf '  "skip_rooms": %s,\n' "$([ "${MIGRATE_SKIP_ROOMS}" = "1" ] && printf true || printf false)"
        printf '  "allow_no_db_dump": %s,\n' "$([ "${AUTO_ALLOW_NO_DB_DUMP}" = "1" ] && printf true || printf false)"
        printf '  "allow_missing_kine_counts": %s,\n' "$([ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" = "1" ] && printf true || printf false)"
        printf '  "bins": {"export": %s, "import": %s, "verify": %s, "ea_import": %s, "room": %s, "acl": %s, "legacy_corpus_merge": %s, "kine_backup": %s, "tar_host": %s, "tar_service": %s}\n' \
            "$([ "${AUTO_BIN_EXPORT}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_IMPORT}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_VERIFY}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_EA}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_ROOM}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_ACL}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_LEGACY}" = "true" ] && printf true || printf false)" \
            "$([ "${AUTO_BIN_KINE_BACKUP}" = "true" ] && printf true || printf false)" \
            "$([ "${tar_host}" = "true" ] && printf true || printf false)" \
            "$([ "${tar_svc}" = "true" ] && printf true || printf false)"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write preflight report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${AUTO_RUN_DIR}/${report}" || auto_fail "cannot install preflight report"
    auto_step_finish preflight done "${report}" "kine_active=${AUTO_KINE_ACTIVE} db_counts=${AUTO_DB_COUNTS_AVAILABLE} flags_all_on=${AUTO_FLAGS_ALL_ON}"
    auto_maybe_stop preflight
}

# ---------------------------------------------------------------------------
# Step 1: M0 backup (kine snapshot + DB dump + env/images + recovery point)
# ---------------------------------------------------------------------------
auto_record_images() {
    local out="${AUTO_BACKUP_DIR}/images.txt" name ref imgid inspected digests
    : > "${out}" || return 1
    for name in "${CONTROLLER_NAME}" "${MIGRATE_SERVICE_CONTAINER}" agentteams-manager agentteams-dashboard; do
        container_exists "${name}" || continue
        if ! ref="$(inspect_fmt '{{.Config.Image}}' "${name}")" || [ -z "${ref}" ]; then
            err "cannot read the image reference of container ${name}"
            return 1
        fi
        if ! imgid="$(inspect_fmt '{{.Image}}' "${name}")" || [ -z "${imgid}" ]; then
            err "cannot read the image ID of container ${name}"
            return 1
        fi
        if ! inspected="$("${DOCKER_CMD}" image inspect --format '{{.Id}}' "${imgid}" 2>/dev/null)" || [ -z "${inspected}" ]; then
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
        [ -n "${digests}" ] || digests="none"
        printf '%s: image=%s id=%s digests=%s\n' "${name}" "${ref}" "${imgid}" "${digests}" >> "${out}"
    done
    return 0
}

auto_backup() {
    if auto_skip_if_done backup; then auto_maybe_stop backup; return 0; fi
    auto_step_begin backup
    AUTO_PHASE="backup"
    local report="reports/backup.json"

    if [ "${AUTO_MODE}" = "dry-run" ]; then
        local plan="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "mode": "dry-run",\n'
            printf '  "backup_dir": "%s",\n' "$(json_escape "${AUTO_BACKUP_DIR}")"
            printf '  "kine_planned": %s,\n' "$([ "${AUTO_KINE_ACTIVE}" = "true" ] && printf true || printf false)"
            printf '  "db_planned": %s,\n' "$([ -n "${AUTO_DB_CONTAINER_RESOLVED}" ] && [ "${AUTO_ALLOW_NO_DB_DUMP}" != "1" ] && printf true || printf false)"
            printf '  "env_planned": true,\n'
            printf '  "images_planned": true,\n'
            printf '  "kine_counts": {"workers": %s, "teams": %s, "humans": %s, "managers": %s, "loops": %s, "external_agents": %s}\n' \
                "${AUTO_KINE_WORKERS}" "${AUTO_KINE_TEAMS}" "${AUTO_KINE_HUMANS}" "${AUTO_KINE_MANAGERS}" \
                "${AUTO_KINE_LOOPS}" "${AUTO_KINE_EXTERNAL_AGENTS}"
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write backup plan"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${plan}" || auto_fail "cannot install backup plan"
        auto_step_finish backup planned "${report}" "dry-run: no snapshot/dump taken"
        auto_maybe_stop backup
        return 0
    fi

    local backup="${AUTO_BACKUP_DIR}"
    mkdir -p "${backup}" || auto_fail "cannot create backup dir: ${backup}"
    chmod 700 "${backup}" 2>/dev/null || true
    umask 077
    if ! "${DOCKER_CMD}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${CONTROLLER_NAME}" > "${backup}/controller.env" 2>/dev/null; then
        auto_fail "cannot export the controller env snapshot"
    fi
    chmod 600 "${backup}/controller.env" 2>/dev/null || true
    if ! "${DOCKER_CMD}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${MIGRATE_SERVICE_CONTAINER}" > "${backup}/service.env" 2>/dev/null; then
        auto_fail "cannot export the service env snapshot"
    fi
    chmod 600 "${backup}/service.env" 2>/dev/null || true
    if ! auto_record_images; then
        auto_fail "image inventory failed; refusing a backup without a complete image record"
    fi

    # kine snapshot (consistent online snapshot; tool available in the controller)
    local kine_b="false" kine_sha="" kine_rows="" kine_check="" kine_counts_b="false"
    local kine_snapshot_rel="kine/agentteams.db"
    if [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
        mkdir -p "${backup}/kine" || auto_fail "cannot create backup/kine"
        local cpath="/tmp/at-auto-kine-${AUTO_RUN_ID}.db"
        local cmanifest="${cpath%.db}.manifest.json"
        "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
        if ! "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" agentteams-kine-backup \
            -source /data/agentteams-controller/agentteams.db -out "${cpath}" > "${backup}/kine/backup.out" 2>&1; then
            "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
            auto_fail "agentteams-kine-backup failed in ${CONTROLLER_NAME}; see ${backup}/kine/backup.out"
        fi
        if ! "${DOCKER_CMD}" cp "${CONTROLLER_NAME}:${cpath}" "${backup}/kine/agentteams.db" >/dev/null 2>&1; then
            "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
            auto_fail "cannot copy the kine snapshot out of ${CONTROLLER_NAME}"
        fi
        if ! "${DOCKER_CMD}" cp "${CONTROLLER_NAME}:${cmanifest}" "${backup}/kine/agentteams-kine.manifest.json" >/dev/null 2>&1; then
            "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
            auto_fail "cannot copy the kine snapshot manifest out of ${CONTROLLER_NAME}"
        fi
        chmod 600 "${backup}/kine/agentteams.db" "${backup}/kine/agentteams-kine.manifest.json" 2>/dev/null || true
        kine_b="true"
        kine_rows="$(migrate_state_int "${backup}/kine/agentteams-kine.manifest.json" kineRows)"
        kine_check="$(migrate_state_str "${backup}/kine/agentteams-kine.manifest.json" quickCheck)"
        if [ "${kine_check}" != "ok" ]; then
            "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
            auto_fail "kine snapshot quick_check is not ok (${kine_check:-missing})"
        fi
        kine_sha="$(migrate_sha256_file "${backup}/kine/agentteams.db")"
        local manifest_sha
        manifest_sha="$(migrate_state_str "${backup}/kine/agentteams-kine.manifest.json" sha256)"
        if [ -z "${kine_sha}" ] || [ -z "${manifest_sha}" ] || [ "${kine_sha}" != "${manifest_sha}" ]; then
            "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
            auto_fail "kine snapshot sha256 mismatch (host ${kine_sha:-<none>} vs manifest ${manifest_sha:-<none>})"
        fi
        # count CRs from the snapshot (same frozen point as the snapshot)
        if auto_kine_counts "${cpath}" > "${backup}/kine/kine-counts.json" 2>/dev/null \
            && auto_set_kine_counts_from_file "${backup}/kine/kine-counts.json"; then
            kine_counts_b="true"
        else
            rm -f "${backup}/kine/kine-counts.json" 2>/dev/null || true
            if [ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" != "1" ]; then
                warn "cannot count CRs from the kine snapshot (python3/sqlite3 unavailable in controller)"
            fi
        fi
        "${DOCKER_CMD}" exec "${CONTROLLER_NAME}" rm -f "${cpath}" "${cmanifest}" >/dev/null 2>&1 || true
    fi

    # DB dump (mysqldump inside the DB container, streaming to the host)
    local db_b="false" db_sha="" db_size=0 db_dbs="" db_reason=""
    if [ -n "${AUTO_DB_CONTAINER_RESOLVED}" ] && [ "${AUTO_ALLOW_NO_DB_DUMP}" != "1" ]; then
        mkdir -p "${backup}/db" || auto_fail "cannot create backup/db"
        local schemas dblist=""
        schemas="$(auto_db_exec "SELECT schema_name FROM information_schema.schemata WHERE schema_name IN ('res','work','ops','cfg','mem','mfgraph')" 2> "${backup}/db/schemas.err")" \
            || auto_fail "cannot list DB schemas from ${AUTO_DB_CONTAINER_RESOLVED}; see ${backup}/db/schemas.err"
        dblist="$(printf '%s' "${schemas}" | tr '\n' ' ' | sed 's/[[:space:]]*$//')"
        if [ -n "${dblist}" ]; then
            # shellcheck disable=SC2086
            if ! auto_db_dump ${dblist} > "${backup}/db/all.sql" 2> "${backup}/db/dump.err"; then
                auto_fail "DB dump failed in ${AUTO_DB_CONTAINER_RESOLVED}; see ${backup}/db/dump.err"
            fi
            chmod 600 "${backup}/db/all.sql" 2>/dev/null || true
            db_sha="$(migrate_sha256_file "${backup}/db/all.sql")"
            db_size="$(wc -c < "${backup}/db/all.sql" 2>/dev/null | tr -d ' ')"
            case "${db_sha}" in ''|*[!0-9a-f]*) auto_fail "cannot hash the DB dump" ;; esac
            db_b="true"
            db_dbs="${dblist}"
        else
            db_reason="no res/work/ops/cfg/mem/mfgraph schemas found (empty 1.2.8 DB?)"
            printf '%s\n' "${db_reason}" > "${backup}/db/dump.err"
        fi
    else
        db_reason="DB dump skipped (no DB container or --allow-no-db-dump)"
    fi

    # recovery point: everything needed to restore the pre-cutover state
    local rp="${backup}/recovery-point.json" tmp="${backup}/recovery-point.json.tmp.$$"
    local kc_b="false" kine_b_b="false"
    [ "${kine_counts_b}" = "true" ] && kc_b="true"
    [ "${kine_b}" = "true" ] && kine_b_b="true"
    {
        printf '{\n'
        printf '  "schema": 1,\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "run_id": "%s",\n' "$(json_escape "${AUTO_RUN_ID}")"
        printf '  "mode": "apply",\n'
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "service_container": "%s",\n' "$(json_escape "${MIGRATE_SERVICE_CONTAINER}")"
        printf '  "db_container": "%s",\n' "$(json_escape "${AUTO_DB_CONTAINER_RESOLVED}")"
        printf '  "controller_image": "%s",\n' "$(json_escape "${AUTO_CTRL_IMAGE}")"
        printf '  "service_image": "%s",\n' "$(json_escape "${AUTO_SVC_IMAGE}")"
        printf '  "kine": {"present": %s, "snapshot": "%s", "manifest": "kine/agentteams-kine.manifest.json", "sha256": "%s", "kine_rows": %s, "quick_check": "%s", "counts_available": %s, "counts": {"workers": %s, "teams": %s, "humans": %s, "managers": %s, "loops": %s, "external_agents": %s}},\n' \
            "${kine_b_b}" "$(json_escape "${kine_snapshot_rel}")" "$(json_escape "${kine_sha}")" \
            "${kine_rows:-0}" "$(json_escape "${kine_check}")" "${kc_b}" \
            "${AUTO_KINE_WORKERS}" "${AUTO_KINE_TEAMS}" "${AUTO_KINE_HUMANS}" "${AUTO_KINE_MANAGERS}" \
            "${AUTO_KINE_LOOPS}" "${AUTO_KINE_EXTERNAL_AGENTS}"
        printf '  "db": {"dumped": %s, "path": "db/all.sql", "sha256": "%s", "size_bytes": %s, "databases": "%s", "reason": "%s"},\n' \
            "${db_b}" "$(json_escape "${db_sha}")" "${db_size:-0}" \
            "$(json_escape "${db_dbs}")" "$(json_escape "${db_reason}")"
        printf '  "env": {"controller": "controller.env", "service": "service.env"},\n'
        printf '  "images": "images.txt",\n'
        printf '  "controller_env_sha256": "%s",\n' "$(migrate_sha256_file "${backup}/controller.env")"
        printf '  "service_env_sha256": "%s",\n' "$(migrate_sha256_file "${backup}/service.env")"
        printf '  "images_sha256": "%s",\n' "$(migrate_sha256_file "${backup}/images.txt")"
        printf '  "notes": ["kine snapshot uses agentteams-kine-backup (VACUUM INTO + quick_check + sha256); controller was not stopped", "DB dump uses mysqldump --single-transaction --skip-lock-tables; credentials were streamed via stdin and are not logged"]\n'
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write recovery point"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rp}" || auto_fail "cannot install recovery point"
    {
        [ -f "${backup}/controller.env" ] && printf 'controller.env\n'
        [ -f "${backup}/service.env" ] && printf 'service.env\n'
        [ -f "${backup}/images.txt" ] && printf 'images.txt\n'
        [ -f "${backup}/kine/agentteams.db" ] && printf 'kine/agentteams.db\nkine/agentteams-kine.manifest.json\n'
        [ -f "${backup}/db/all.sql" ] && printf 'db/all.sql\n'
    } | while IFS= read -r rel; do [ -n "${rel}" ] && ( cd "${backup}" && sha256sum "${rel}" ); done > "${backup}/SHA256SUMS" 2>/dev/null || true
    chmod 600 "${backup}/SHA256SUMS" 2>/dev/null || true

    auto_step_finish backup done "${AUTO_BACKUP_REPORT}" "kine=${kine_b_b} db_dump=${db_b} kine_sha=${kine_sha:-none} db_sha=${db_sha:-none}"
    auto_maybe_stop backup
}

# ---------------------------------------------------------------------------
# Step 2: export CRs (read-only; also runs in dry-run)
# ---------------------------------------------------------------------------
auto_export() {
    if auto_skip_if_done export; then auto_maybe_stop export; return 0; fi
    auto_step_begin export
    AUTO_PHASE="export"
    local report="reports/export.json"

    if [ "${AUTO_KINE_ACTIVE}" != "true" ]; then
        local skipped="${AUTO_RUN_DIR}/reports/export-skipped.json" tmp="${AUTO_RUN_DIR}/reports/export-skipped.json.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "skipped": true,\n'
            printf '  "reason": "no active kine (file absent or AGENTTEAMS_KINE=off)"\n'
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write export-skipped report"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${skipped}" || auto_fail "cannot install export-skipped report"
        auto_step_finish export skipped "reports/export-skipped.json" "no active kine; export skipped (no-kine path)"
        auto_maybe_stop export
        return 0
    fi

    local svc="${MIGRATE_SERVICE_CONTAINER}"
    local cpath="/tmp/at-auto-export-${AUTO_RUN_ID}"
    auto_container_rm "${svc}" "${cpath}"
    local tok
    tok="$(auto_env_value "${CONTROLLER_NAME}" AGENTTEAMS_INTERNAL_TOKEN)"
    if [ -z "${tok}" ]; then
        tok="$(auto_env_value "${svc}" AGENTTEAMS_SERVICE_INTERNAL_TOKEN)"
    fi
    if [ -z "${tok}" ]; then
        auto_fail "cannot find the internal token for export (AGENTTEAMS_INTERNAL_TOKEN on the controller or AGENTTEAMS_SERVICE_INTERNAL_TOKEN on the service)"
    fi
    local out="${AUTO_RUN_DIR}/reports/export.out"
    # Token is streamed on stdin, then exported inside the container; it never
    # appears in argv, logs or reports.
    if ! printf '%s' "${tok}" | "${DOCKER_CMD}" exec -i "${svc}" sh -c 'IFS= read -r t; export AGENTTEAMS_INTERNAL_TOKEN="$t"; exec agentteams-export -controller "$1" -out "$2"' sh "${AUTO_CONTROLLER_URL}" "${cpath}" > "${out}" 2>&1; then
        auto_container_rm "${svc}" "${cpath}"
        auto_fail "agentteams-export failed in ${svc}; see ${out}"
    fi
    rm -rf "${AUTO_EXPORT_DIR}" 2>/dev/null || true
    mkdir -p "${AUTO_EXPORT_DIR}" || auto_fail "cannot create export dir: ${AUTO_EXPORT_DIR}"
    if ! "${DOCKER_CMD}" cp "${svc}:${cpath}/." "${AUTO_EXPORT_DIR}/" >/dev/null 2>&1; then
        auto_container_rm "${svc}" "${cpath}"
        auto_fail "cannot copy the export out of ${svc}"
    fi
    auto_container_rm "${svc}" "${cpath}"
    chmod 600 "${AUTO_EXPORT_DIR}"/*.json 2>/dev/null || true
    if [ ! -f "${AUTO_EXPORT_DIR}/manifest.json" ]; then
        auto_fail "export did not produce manifest.json"
    fi
    if ! auto_read_export_counts; then
        auto_fail "export manifest.json has no usable counts (workers/teams/humans/managers)"
    fi
    chmod 700 "${AUTO_EXPORT_DIR}" 2>/dev/null || true

    local workers_sha="" teams_sha="" humans_sha="" managers_sha="" loops_sha="" mat_sha="" ea_sha="" manifest_sha=""
    [ -f "${AUTO_EXPORT_DIR}/workers.json" ] && workers_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/workers.json")"
    [ -f "${AUTO_EXPORT_DIR}/teams.json" ] && teams_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/teams.json")"
    [ -f "${AUTO_EXPORT_DIR}/humans.json" ] && humans_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/humans.json")"
    [ -f "${AUTO_EXPORT_DIR}/managers.json" ] && managers_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/managers.json")"
    [ -f "${AUTO_EXPORT_DIR}/loops.json" ] && loops_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/loops.json")"
    [ -f "${AUTO_EXPORT_DIR}/model-access-tables.json" ] && mat_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/model-access-tables.json")"
    [ -f "${AUTO_EXPORT_DIR}/external-agents.json" ] && ea_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/external-agents.json")"
    manifest_sha="$(migrate_sha256_file "${AUTO_EXPORT_DIR}/manifest.json")"
    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "export_dir": "export",\n'
        printf '  "controller_container": "%s",\n' "$(json_escape "${CONTROLLER_NAME}")"
        printf '  "controller_url_host": "%s",\n' "$(json_escape "${AUTO_CONTROLLER_URL_HOST:-}")"
        printf '  "export_workers": %s,\n' "${AUTO_EXPORT_WORKERS}"
        printf '  "export_teams": %s,\n' "${AUTO_EXPORT_TEAMS}"
        printf '  "export_humans": %s,\n' "${AUTO_EXPORT_HUMANS}"
        printf '  "export_managers": %s,\n' "${AUTO_EXPORT_MANAGERS}"
        printf '  "export_loops": %s,\n' "${AUTO_EXPORT_LOOPS}"
        printf '  "export_model_access_tables": %s,\n' "${AUTO_EXPORT_MODEL_ACCESS_TABLES}"
        printf '  "export_external_agents": %s,\n' "${AUTO_EXPORT_EXTERNAL_AGENTS}"
        printf '  "export_total": %s,\n' "${AUTO_EXPORT_TOTAL}"
        printf '  "manifest_sha256": "%s",\n' "$(json_escape "${manifest_sha}")"
        printf '  "workers_sha256": "%s",\n' "$(json_escape "${workers_sha}")"
        printf '  "teams_sha256": "%s",\n' "$(json_escape "${teams_sha}")"
        printf '  "humans_sha256": "%s",\n' "$(json_escape "${humans_sha}")"
        printf '  "managers_sha256": "%s",\n' "$(json_escape "${managers_sha}")"
        printf '  "loops_sha256": "%s",\n' "$(json_escape "${loops_sha}")"
        printf '  "model_access_tables_sha256": "%s",\n' "$(json_escape "${mat_sha}")"
        printf '  "external_agents_sha256": "%s"\n' "$(json_escape "${ea_sha}")"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write export report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install export report"
    auto_step_finish export done "${report}" "workers=${AUTO_EXPORT_WORKERS} teams=${AUTO_EXPORT_TEAMS} humans=${AUTO_EXPORT_HUMANS} managers=${AUTO_EXPORT_MANAGERS} loops=${AUTO_EXPORT_LOOPS} externals=${AUTO_EXPORT_EXTERNAL_AGENTS} mat=${AUTO_EXPORT_MODEL_ACCESS_TABLES}"
    auto_maybe_stop export
}

# ---------------------------------------------------------------------------
# Step 3: classify (fresh / legacy / already-migrated / partial / drift / no-kine)
# ---------------------------------------------------------------------------
auto_classify() {
    # Read the previous classify checkpoint before this run overwrites it. A
    # drift run that was blocked in classify must keep blocking on a plain
    # re-run: only a prior *passing* classify (e.g. a later import step failed)
    # may resume without --reconcile-import.
    local prev_classify_status=""
    prev_classify_status="$(auto_marker_get classify status)"
    auto_step_begin classify
    AUTO_PHASE="classify"
    local report="reports/classify.json"

    AUTO_EXPORT_WORKERS=0
    AUTO_EXPORT_TEAMS=0
    AUTO_EXPORT_HUMANS=0
    AUTO_EXPORT_MANAGERS=0
    AUTO_EXPORT_LOOPS=0
    AUTO_EXPORT_MODEL_ACCESS_TABLES=0
    AUTO_EXPORT_EXTERNAL_AGENTS=0
    AUTO_EXPORT_TOTAL=0
    if [ -f "${AUTO_EXPORT_DIR}/manifest.json" ]; then
        auto_read_export_counts || auto_fail "cannot read export counts from ${AUTO_EXPORT_DIR}/manifest.json"
    fi

    local db_empty="false" db_covers="true" any_export="false" any_kine="false" cls="" db_key_total=""
    db_key_total="$(auto_db_key_total)"
    [ "${AUTO_EXPORT_TOTAL}" -gt 0 ] 2>/dev/null && any_export="true"
    [ "${AUTO_KINE_TOTAL}" -gt 0 ] 2>/dev/null && any_kine="true"
    if [ "${AUTO_DB_COUNTS_AVAILABLE}" != "true" ]; then
        cls="unknown"
    else
        [ "${db_key_total}" = "0" ] && db_empty="true"
        [ "${AUTO_DB_WORKERS}" -ge "${AUTO_EXPORT_WORKERS}" ] 2>/dev/null || db_covers="false"
        [ "${AUTO_DB_TEAMS}" -ge "${AUTO_EXPORT_TEAMS}" ] 2>/dev/null || db_covers="false"
        [ "${AUTO_DB_HUMANS}" -ge "${AUTO_EXPORT_HUMANS}" ] 2>/dev/null || db_covers="false"
        [ "${AUTO_DB_MANAGERS}" -ge "${AUTO_EXPORT_MANAGERS}" ] 2>/dev/null || db_covers="false"
        [ "${AUTO_DB_MODEL_ACCESS_TABLES}" -ge "${AUTO_EXPORT_MODEL_ACCESS_TABLES}" ] 2>/dev/null || db_covers="false"
        [ "${AUTO_DB_EXTERNAL_AGENTS}" -ge "${AUTO_EXPORT_EXTERNAL_AGENTS}" ] 2>/dev/null || db_covers="false"
        if [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
            if [ "${db_empty}" = "true" ]; then
                if [ "${any_export}" = "true" ] || [ "${any_kine}" = "true" ]; then cls="legacy"; else cls="fresh"; fi
            elif [ "${db_covers}" = "true" ]; then
                if [ "${AUTO_FLAGS_ALL_ON}" = "true" ]; then cls="already-migrated"; else cls="partial"; fi
            else
                cls="drift"
            fi
        else
            if [ "${db_empty}" = "true" ]; then cls="fresh"; else cls="no-kine"; fi
        fi
    fi
    AUTO_CLASS="${cls}"

    local resume_prev="false"
    case "${AUTO_PREV_STATUS}" in
        ''|done) ;;
        *)
            if [ "${prev_classify_status}" = "done" ]; then
                resume_prev="true"
            fi
            ;;
    esac

    local import_mode="skip" corpus_mode="skip" room_acl_needed="false"
    case "${cls}" in
        legacy) import_mode="apply"; corpus_mode="required"; room_acl_needed="true" ;;
        drift) import_mode="apply"; corpus_mode="skip"; room_acl_needed="true" ;;
        partial|already-migrated) import_mode="dry-run"; corpus_mode="skip"; room_acl_needed="true" ;;
        no-kine) import_mode="skip"; corpus_mode="skip"; room_acl_needed="false" ;;
        fresh) import_mode="skip"; corpus_mode="skip"; room_acl_needed="false" ;;
        *) import_mode="skip"; corpus_mode="skip"; room_acl_needed="false" ;;
    esac
    if [ -n "${AUTO_CORPUS_DIR}" ]; then corpus_mode="apply"; fi
    if [ "${AUTO_SKIP_CORPUS}" = "1" ]; then corpus_mode="skip"; fi
    if [ "${AUTO_RECONCILE_IMPORT}" = "1" ] && [ "${cls}" != "legacy" ] && [ "${cls}" != "fresh" ] && [ "${cls}" != "no-kine" ] && [ "${cls}" != "unknown" ]; then
        import_mode="apply"
    fi
    if [ "${cls}" = "drift" ] && [ "${AUTO_RECONCILE_IMPORT}" != "1" ] && [ "${resume_prev}" != "true" ]; then
        import_mode="blocked"
    fi

    local would_block="" wb=""
    if [ "${cls}" = "unknown" ]; then
        wb="DB counts are unavailable; cannot classify safely (fix --db-container or drop --allow-no-db-dump)"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${cls}" = "drift" ] && [ "${AUTO_RECONCILE_IMPORT}" != "1" ] && [ "${resume_prev}" != "true" ]; then
        wb="the DB has rows but does not cover the exported CRs; pass --reconcile-import to allow the idempotent import apply"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${AUTO_EXPORT_LOOPS}" -gt 0 ] 2>/dev/null && [ "${AUTO_ALLOW_UNMIGRATED_LOOPS}" != "1" ]; then
        wb="Loop CRs are present (loops=${AUTO_EXPORT_LOOPS}); Loop is inventory-only and not auto-migrated: pass --allow-unmigrated-loops to record and continue (KINE=off cutover stays blocked)"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${room_acl_needed}" = "true" ] && [ "${MIGRATE_SKIP_ROOMS}" != "1" ] && [ "${AUTO_MATRIX_ENV_OK}" != "true" ]; then
        wb="Matrix env is missing on the service container (AGENTTEAMS_MATRIX_URL/AGENTTEAMS_MATRIX_ADMIN_TOKEN); pass --skip-rooms or inject the env"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${corpus_mode}" = "required" ]; then
        wb="legacy classification requires --corpus-dir DIR (or explicit --skip-corpus)"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${AUTO_EXPORT_EXTERNAL_AGENTS}" -gt 0 ] 2>/dev/null && [ "${AUTO_BIN_EA}" != "true" ]; then
        wb="ExternalAgent CRs are present (${AUTO_EXPORT_EXTERNAL_AGENTS}) but agentteams-ea-import is missing from the service image; cutover would lose them"
        would_block="${would_block:+${would_block}; }${wb}"
    fi
    if [ "${AUTO_KINE_ACTIVE}" = "true" ] && [ "${AUTO_EXPORT_TOTAL}" -gt 0 ] 2>/dev/null && [ "${AUTO_KINE_COUNTS_AVAILABLE}" != "true" ] && [ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" != "1" ]; then
        wb="kine CR counts are unavailable; pass --allow-missing-kine-counts to override the write-window count check"
        would_block="${would_block:+${would_block}; }${wb}"
    fi

    local wb_b="false"
    [ -n "${would_block}" ] && wb_b="true"
    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "class": "%s",\n' "$(json_escape "${cls}")"
        printf '  "db_empty": %s,\n' "${db_empty}"
        printf '  "db_key_total": %s,\n' "${db_key_total}"
        printf '  "db_covers_export": %s,\n' "${db_covers}"
        printf '  "export_total": %s,\n' "${AUTO_EXPORT_TOTAL}"
        printf '  "kine_total": %s,\n' "${AUTO_KINE_TOTAL}"
        printf '  "kine_counts_available": %s,\n' "$([ "${AUTO_KINE_COUNTS_AVAILABLE}" = "true" ] && printf true || printf false)"
        printf '  "kine_active": %s,\n' "$([ "${AUTO_KINE_ACTIVE}" = "true" ] && printf true || printf false)"
        printf '  "db_counts_available": %s,\n' "$([ "${AUTO_DB_COUNTS_AVAILABLE}" = "true" ] && printf true || printf false)"
        printf '  "flags_all_on": %s,\n' "$([ "${AUTO_FLAGS_ALL_ON}" = "true" ] && printf true || printf false)"
        printf '  "flags_missing": "%s",\n' "$(json_escape "${AUTO_FLAGS_MISSING}")"
        printf '  "loops": %s,\n' "${AUTO_EXPORT_LOOPS}"
        printf '  "external_agents": %s,\n' "${AUTO_EXPORT_EXTERNAL_AGENTS}"
        printf '  "matrix_env_ok": %s,\n' "$([ "${AUTO_MATRIX_ENV_OK}" = "true" ] && printf true || printf false)"
        printf '  "resume_prev_state": %s,\n' "$([ "${resume_prev}" = "true" ] && printf true || printf false)"
        printf '  "prev_status": "%s",\n' "$(json_escape "${AUTO_PREV_STATUS}")"
        printf '  "reconcile_import": %s,\n' "$([ "${AUTO_RECONCILE_IMPORT}" = "1" ] && printf true || printf false)"
        printf '  "skip_rooms": %s,\n' "$([ "${MIGRATE_SKIP_ROOMS}" = "1" ] && printf true || printf false)"
        printf '  "import_mode": "%s",\n' "$(json_escape "${import_mode}")"
        printf '  "corpus_mode": "%s",\n' "$(json_escape "${corpus_mode}")"
        printf '  "room_acl_needed": %s,\n' "${room_acl_needed}"
        printf '  "corpus_dir": "%s",\n' "$(json_escape "${AUTO_CORPUS_DIR}")"
        printf '  "cutover_target": "%s",\n' "$(json_escape "${AUTO_KINE_TARGET}")"
        printf '  "would_block": %s,\n' "${wb_b}"
        printf '  "would_block_detail": "%s"\n' "$(json_escape "${would_block}")"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write classify report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install classify report"

    if [ -n "${would_block}" ] && [ "${AUTO_APPLY}" = "1" ]; then
        auto_step_finish classify blocked "${report}" "would block: ${would_block}"
        auto_block "classification=${cls}: ${would_block}"
    fi
    if [ -n "${would_block}" ]; then
        warn "dry-run: applying this plan would block: ${would_block}"
    fi
    auto_step_finish classify done "${report}" "class=${cls} import_mode=${import_mode} corpus_mode=${corpus_mode} room_acl=${room_acl_needed}"
    auto_maybe_stop classify
}

# ---------------------------------------------------------------------------
# Step 4: import (Human -> Worker -> Team -> Manager, MAT; EA native)
# ---------------------------------------------------------------------------
# `agentteams-import -dry-run` only parses/counts; it does not compare the DB.
# Whether an apply is allowed is therefore decided by classification (DB
# coverage) and never by a dry-run result. Already-migrated/partial data is not
# rewritten unless --reconcile-import is explicit; drift blocks before writes.
auto_parse_import_output() {
    # $1 = output file; echoes "created updated unchanged skipped errors"
    local f="$1" c=0 u=0 un=0 sk=0 e=0 v
    for kind in humans teams managers; do
        v="$(sed -n "s/^imported ${kind}: created=\([0-9]*\) .*/\1/p" "${f}" 2>/dev/null | head -n 1)"
        case "${v}" in ''|*[!0-9]*) v=0 ;; esac
        c=$((c + v))
        v="$(sed -n "s/^imported ${kind}: created=[0-9]* updated=\([0-9]*\) .*/\1/p" "${f}" 2>/dev/null | head -n 1)"
        case "${v}" in ''|*[!0-9]*) v=0 ;; esac
        u=$((u + v))
        v="$(sed -n "s/^imported ${kind}: .*unchanged=\([0-9]*\) .*/\1/p" "${f}" 2>/dev/null | head -n 1)"
        case "${v}" in ''|*[!0-9]*) v=0 ;; esac
        un=$((un + v))
        v="$(sed -n "s/^imported ${kind}: .*errors=\([0-9]*\).*/\1/p" "${f}" 2>/dev/null | head -n 1)"
        case "${v}" in ''|*[!0-9]*) v=0 ;; esac
        e=$((e + v))
    done
    v="$(sed -n 's/^imported workers: created=\([0-9]*\) .*/\1/p' "${f}" 2>/dev/null | head -n 1)"
    case "${v}" in ''|*[!0-9]*) v=0 ;; esac
    c=$((c + v))
    v="$(sed -n 's/^imported workers: created=[0-9]* updated=\([0-9]*\) .*/\1/p' "${f}" 2>/dev/null | head -n 1)"
    case "${v}" in ''|*[!0-9]*) v=0 ;; esac
    u=$((u + v))
    v="$(sed -n 's/^imported workers: .*skipped=\([0-9]*\) .*/\1/p' "${f}" 2>/dev/null | head -n 1)"
    case "${v}" in ''|*[!0-9]*) v=0 ;; esac
    sk=$((sk + v))
    v="$(sed -n 's/^imported workers: .*errors=\([0-9]*\).*/\1/p' "${f}" 2>/dev/null | head -n 1)"
    case "${v}" in ''|*[!0-9]*) v=0 ;; esac
    e=$((e + v))
    v="$(grep -c '^imported model access table:' "${f}" 2>/dev/null || true)"
    case "${v}" in ''|*[!0-9]*) v=0 ;; esac
    c=$((c + v))
    printf '%s %s %s %s %s' "${c}" "${u}" "${un}" "${sk}" "${e}"
}

auto_import() {
    if auto_skip_if_done import; then auto_maybe_stop import; return 0; fi
    auto_step_begin import
    AUTO_PHASE="import"
    local report="reports/import.json" cls import_mode
    cls="$(auto_report_get reports/classify.json class)"
    import_mode="$(auto_report_get reports/classify.json import_mode)"
    [ -n "${cls}" ] || auto_fail "classify report is missing; cannot run import"
    [ -n "${import_mode}" ] || import_mode="skip"

    if [ "${cls}" = "fresh" ] || [ "${cls}" = "no-kine" ] || [ "${cls}" = "unknown" ]; then
        local skipped="${AUTO_RUN_DIR}/reports/import-skipped.json" tmp="${AUTO_RUN_DIR}/reports/import-skipped.json.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "skipped": true,\n'
            printf '  "reason": "classification=%s: no CR import needed"\n' "$(json_escape "${cls}")"
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write import-skipped report"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${skipped}" || auto_fail "cannot install import-skipped report"
        auto_step_finish import skipped "reports/import-skipped.json" "classification=${cls}; import skipped"
        auto_maybe_stop import
        return 0
    fi

    [ -f "${AUTO_EXPORT_DIR}/manifest.json" ] || auto_fail "export is missing; cannot import (kine active but export dir has no manifest)"
    local svc="${MIGRATE_SERVICE_CONTAINER}"
    local cpath="/tmp/at-auto-import-${AUTO_RUN_ID}"
    auto_container_rm "${svc}" "${cpath}"
    if ! auto_copy_dir_to_container "${AUTO_EXPORT_DIR}" "${svc}" "${cpath}"; then
        auto_fail "cannot copy the export into ${svc} for import"
    fi
    local -a iargs=()
    [ -f "${AUTO_EXPORT_DIR}/humans.json" ] && iargs+=(-humans "${cpath}/humans.json")
    [ -f "${AUTO_EXPORT_DIR}/workers.json" ] && iargs+=(-workers "${cpath}/workers.json")
    [ -f "${AUTO_EXPORT_DIR}/teams.json" ] && iargs+=(-teams "${cpath}/teams.json")
    [ -f "${AUTO_EXPORT_DIR}/managers.json" ] && iargs+=(-managers "${cpath}/managers.json")
    [ -f "${AUTO_EXPORT_DIR}/model-access-tables.json" ] && iargs+=(-model-access-tables "${cpath}/model-access-tables.json")
    [ -f "${AUTO_EXPORT_DIR}/loops.json" ] && iargs+=(-loops "${cpath}/loops.json")
    if [ "${AUTO_ALLOW_UNMIGRATED_LOOPS}" = "1" ]; then
        iargs+=(-allow-unmigrated-loops)
    fi
    if [ "${#iargs[@]}" -eq 0 ]; then
        auto_container_rm "${svc}" "${cpath}"
        auto_fail "export contains no importable resource files"
    fi

    local dry_out="reports/import-dryrun.out"
    if ! "${DOCKER_CMD}" exec "${svc}" agentteams-import "${iargs[@]}" -dry-run > "${AUTO_RUN_DIR}/${dry_out}" 2>&1; then
        auto_container_rm "${svc}" "${cpath}"
        auto_fail "agentteams-import -dry-run failed; see ${AUTO_RUN_DIR}/${dry_out}"
    fi
    if ! grep -q '^parsed humans=' "${AUTO_RUN_DIR}/${dry_out}"; then
        auto_container_rm "${svc}" "${cpath}"
        auto_fail "agentteams-import -dry-run produced no parse summary; see ${AUTO_RUN_DIR}/${dry_out}"
    fi

    local apply_ran="false" apply_reason="" apply_out="" c=0 u=0 un=0 sk=0 e=0
    if [ "${AUTO_MODE}" = "apply" ] && [ "${import_mode}" = "apply" ]; then
        apply_out="reports/import-apply.out"
        if ! "${DOCKER_CMD}" exec "${svc}" agentteams-import "${iargs[@]}" > "${AUTO_RUN_DIR}/${apply_out}" 2>&1; then
            auto_container_rm "${svc}" "${cpath}"
            auto_fail "agentteams-import apply failed (add-only writes may be partial); see ${AUTO_RUN_DIR}/${apply_out}"
        fi
        apply_ran="true"
        # shellcheck disable=SC2046
        read -r c u un sk e <<EOF
$(auto_parse_import_output "${AUTO_RUN_DIR}/${apply_out}")
EOF
    elif [ "${AUTO_MODE}" = "apply" ]; then
        apply_reason="import_mode=${import_mode}: $( [ "${import_mode}" = "blocked" ] && printf 'drift needs --reconcile-import' || printf 'DB already covers the exported CRs; no rewrite (pass --reconcile-import for an idempotent backfill)' )"
    else
        apply_reason="dry-run: add-only import apply not executed"
    fi

    # ExternalAgent native import: dry-run first (it compares against the DB),
    # then apply only when rows would be created and the mode allows it.
    local ea_count="${AUTO_EXPORT_EXTERNAL_AGENTS}" ea_apply_ran="false" ea_created=0 ea_errors=0 ea_dry_created=0 ea_dry_errors=0
    if [ "${ea_count}" -gt 0 ] 2>/dev/null; then
        if [ "${AUTO_BIN_EA}" != "true" ]; then
            auto_container_rm "${svc}" "${cpath}"
            auto_fail "ExternalAgent CRs are present (${ea_count}) but agentteams-ea-import is missing from the service image"
        fi
        local ea_dry_c="/tmp/at-auto-ea-dry-${AUTO_RUN_ID}.json"
        if ! "${DOCKER_CMD}" exec "${svc}" agentteams-ea-import -export-dir "${cpath}" -report "${ea_dry_c}" > "${AUTO_RUN_DIR}/reports/ea-dryrun.out" 2>&1; then
            auto_container_rm "${svc}" "${cpath}"
            auto_fail "agentteams-ea-import dry-run failed; see ${AUTO_RUN_DIR}/reports/ea-dryrun.out"
        fi
        "${DOCKER_CMD}" cp "${svc}:${ea_dry_c}" "${AUTO_RUN_DIR}/reports/ea-dryrun.json" >/dev/null 2>&1 || true
        auto_container_rm "${svc}" "${ea_dry_c}"
        ea_dry_created="$(migrate_json_int "${AUTO_RUN_DIR}/reports/ea-dryrun.json" created)"
        case "${ea_dry_created}" in ''|*[!0-9]*) ea_dry_created=0 ;; esac
        ea_dry_errors="$(migrate_json_int "${AUTO_RUN_DIR}/reports/ea-dryrun.json" errors)"
        case "${ea_dry_errors}" in ''|*[!0-9]*) ea_dry_errors=0 ;; esac
        if [ "${ea_dry_errors}" -gt 0 ] 2>/dev/null; then
            auto_container_rm "${svc}" "${cpath}"
            auto_fail "agentteams-ea-import dry-run reported errors=${ea_dry_errors}; see ${AUTO_RUN_DIR}/reports/ea-dryrun.json"
        fi
        if [ "${AUTO_MODE}" = "apply" ] && [ "${import_mode}" = "apply" ]; then
            if [ "${ea_dry_created}" -gt 0 ] 2>/dev/null; then
                local ea_c="/tmp/at-auto-ea-${AUTO_RUN_ID}.json"
                if ! "${DOCKER_CMD}" exec "${svc}" agentteams-ea-import -export-dir "${cpath}" -apply -report "${ea_c}" > "${AUTO_RUN_DIR}/reports/ea-apply.out" 2>&1; then
                    auto_container_rm "${svc}" "${cpath}"
                    auto_fail "agentteams-ea-import apply failed; see ${AUTO_RUN_DIR}/reports/ea-apply.out"
                fi
                "${DOCKER_CMD}" cp "${svc}:${ea_c}" "${AUTO_RUN_DIR}/reports/ea-apply.json" >/dev/null 2>&1 || true
                auto_container_rm "${svc}" "${ea_c}"
                ea_apply_ran="true"
                ea_created="$(migrate_json_int "${AUTO_RUN_DIR}/reports/ea-apply.json" created)"
                case "${ea_created}" in ''|*[!0-9]*) ea_created=0 ;; esac
                ea_errors="$(migrate_json_int "${AUTO_RUN_DIR}/reports/ea-apply.json" errors)"
                case "${ea_errors}" in ''|*[!0-9]*) ea_errors=0 ;; esac
            fi
        elif [ "${AUTO_MODE}" = "apply" ] && [ "${ea_dry_created}" -gt 0 ] 2>/dev/null; then
            auto_container_rm "${svc}" "${cpath}"
            auto_block "agentteams-ea-import dry-run would create ${ea_dry_created} ExternalAgent row(s) while import_mode=${import_mode}; pass --reconcile-import to backfill"
        fi
    fi
    auto_container_rm "${svc}" "${cpath}"

    local created_total=$((c + ea_created)) updated_total="${u}" unchanged_total="${un}" skipped_total="${sk}" errors_total=$((e + ea_errors))
    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "import_class": "%s",\n' "$(json_escape "${cls}")"
        printf '  "import_mode": "%s",\n' "$(json_escape "${import_mode}")"
        printf '  "import_apply_ran": %s,\n' "${apply_ran}"
        printf '  "import_apply_reason": "%s",\n' "$(json_escape "${apply_reason}")"
        printf '  "import_created_total": %s,\n' "${created_total}"
        printf '  "import_updated_total": %s,\n' "${updated_total}"
        printf '  "import_unchanged_total": %s,\n' "${unchanged_total}"
        printf '  "import_skipped_total": %s,\n' "${skipped_total}"
        printf '  "import_errors_total": %s,\n' "${errors_total}"
        printf '  "import_ea_count": %s,\n' "${ea_count}"
        printf '  "import_ea_dry_created": %s,\n' "${ea_dry_created}"
        printf '  "import_ea_apply_ran": %s,\n' "${ea_apply_ran}"
        printf '  "import_ea_created": %s,\n' "${ea_created}"
        printf '  "import_ea_errors": %s,\n' "${ea_errors}"
        printf '  "import_dryrun_out": "%s"\n' "$(json_escape "${dry_out}")"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write import report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install import report"
    if [ "${errors_total}" -ne 0 ] 2>/dev/null; then
        auto_step_finish import blocked "${report}" "import reported errors=${errors_total}"
        auto_block "import reported errors=${errors_total}; see ${AUTO_RUN_DIR}/${report} and import outputs"
    fi
    auto_step_finish import done "${report}" "mode=${import_mode} applied=${apply_ran} created=${created_total} errors=${errors_total} ea_created=${ea_created} ea_errors=${ea_errors}"
    auto_maybe_stop import
}

# ---------------------------------------------------------------------------
# Step 5: legacy corpus (legacy-corpus-merge -migrate)
# ---------------------------------------------------------------------------
auto_corpus() {
    if auto_skip_if_done corpus; then auto_maybe_stop corpus; return 0; fi
    auto_step_begin corpus
    AUTO_PHASE="corpus"
    local cls corpus_mode
    cls="$(auto_report_get reports/classify.json class)"
    corpus_mode="$(auto_report_get reports/classify.json corpus_mode)"
    [ -n "${corpus_mode}" ] || corpus_mode="skip"
    local report="reports/corpus.json"

    if [ "${corpus_mode}" = "skip" ]; then
        local skipped="${AUTO_RUN_DIR}/reports/corpus-skipped.json" tmp="${AUTO_RUN_DIR}/reports/corpus-skipped.json.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "skipped": true,\n'
            printf '  "reason": "classification=%s; corpus step skipped%s"\n' \
                "$(json_escape "${cls}")" "$([ "${AUTO_SKIP_CORPUS}" = "1" ] && printf ' (--skip-corpus)' || printf '')"
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write corpus-skipped report"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${skipped}" || auto_fail "cannot install corpus-skipped report"
        auto_step_finish corpus skipped "reports/corpus-skipped.json" "classification=${cls}; corpus skipped"
        auto_maybe_stop corpus
        return 0
    fi

    if [ "${AUTO_MODE}" = "dry-run" ]; then
        local plan="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "corpus_mode": "%s",\n' "$(json_escape "${corpus_mode}")"
            printf '  "corpus_dir": "%s",\n' "$(json_escape "${AUTO_CORPUS_DIR}")"
            printf '  "corpus_planned": true,\n'
            printf '  "would_block": %s,\n' "$([ "${corpus_mode}" = "required" ] && [ -z "${AUTO_CORPUS_DIR}" ] && printf true || printf false)"
            printf '  "note": "legacy-corpus-merge has no dry-run mode; this step is planned only in dry-run and runs in apply"\n'
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write corpus plan"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${plan}" || auto_fail "cannot install corpus plan"
        auto_step_finish corpus planned "${report}" "dry-run: corpus import planned (corpus_dir=${AUTO_CORPUS_DIR:-<none>})"
        auto_maybe_stop corpus
        return 0
    fi

    if [ -z "${AUTO_CORPUS_DIR}" ]; then
        auto_fail "corpus step needs --corpus-dir (host dir with shared/ + teams/)"
    fi
    local svc="${MIGRATE_SERVICE_CONTAINER}"
    local cpath="/tmp/at-auto-corpus-${AUTO_RUN_ID}"
    local creport="/tmp/at-auto-corpus-report-${AUTO_RUN_ID}.json"
    auto_container_rm "${svc}" "${cpath}"
    auto_container_rm "${svc}" "${creport}"
    if ! auto_copy_dir_to_container "${AUTO_CORPUS_DIR}" "${svc}" "${cpath}"; then
        auto_fail "cannot copy --corpus-dir into ${svc} (need a host directory with shared/ and teams/)"
    fi
    if ! "${DOCKER_CMD}" exec "${svc}" legacy-corpus-merge -corpus "${cpath}" -migrate -report "${creport}" > "${AUTO_RUN_DIR}/reports/corpus.out" 2>&1; then
        auto_container_rm "${svc}" "${cpath}"
        auto_container_rm "${svc}" "${creport}"
        auto_fail "legacy-corpus-merge failed; see ${AUTO_RUN_DIR}/reports/corpus.out"
    fi
    if ! "${DOCKER_CMD}" cp "${svc}:${creport}" "${AUTO_RUN_DIR}/reports/corpus-tool.json" >/dev/null 2>&1; then
        auto_container_rm "${svc}" "${cpath}"
        auto_container_rm "${svc}" "${creport}"
        auto_fail "cannot copy the corpus report out of ${svc}"
    fi
    auto_container_rm "${svc}" "${cpath}"
    auto_container_rm "${svc}" "${creport}"
    local failed imported inserted rooms conflicts
    failed="$(migrate_json_int "${AUTO_RUN_DIR}/reports/corpus-tool.json" failed)"; case "${failed}" in ''|*[!0-9]*) failed=0 ;; esac
    imported="$(migrate_json_int "${AUTO_RUN_DIR}/reports/corpus-tool.json" imported)"; case "${imported}" in ''|*[!0-9]*) imported=0 ;; esac
    inserted="$(migrate_json_int "${AUTO_RUN_DIR}/reports/corpus-tool.json" tasks_inserted)"; case "${inserted}" in ''|*[!0-9]*) inserted=0 ;; esac
    rooms="$(migrate_json_int "${AUTO_RUN_DIR}/reports/corpus-tool.json" rooms_bound)"; case "${rooms}" in ''|*[!0-9]*) rooms=0 ;; esac
    conflicts="$(migrate_json_int "${AUTO_RUN_DIR}/reports/corpus-tool.json" conflicts)"; case "${conflicts}" in ''|*[!0-9]*) conflicts=0 ;; esac
    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "corpus_mode": "%s",\n' "$(json_escape "${corpus_mode}")"
        printf '  "corpus_dir": "%s",\n' "$(json_escape "${AUTO_CORPUS_DIR}")"
        printf '  "corpus_failed": %s,\n' "${failed}"
        printf '  "corpus_imported": %s,\n' "${imported}"
        printf '  "corpus_tasks_inserted": %s,\n' "${inserted}"
        printf '  "corpus_rooms_bound": %s,\n' "${rooms}"
        printf '  "corpus_conflicts": %s,\n' "${conflicts}"
        printf '  "corpus_tool_report": "reports/corpus-tool.json",\n'
        printf '  "corpus_tool_sha256": "%s"\n' "$(migrate_sha256_file "${AUTO_RUN_DIR}/reports/corpus-tool.json")"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write corpus report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install corpus report"
    if [ "${failed}" -ne 0 ] 2>/dev/null; then
        auto_step_finish corpus blocked "${report}" "corpus failed=${failed} imported=${imported}"
        auto_block "legacy corpus import failed for ${failed} project(s) (imported=${imported}); restore the missing parent task meta (old staging copies often exist) and re-run: the import is per-project idempotent. See ${AUTO_RUN_DIR}/reports/corpus-tool.json"
    fi
    auto_step_finish corpus done "${report}" "imported=${imported} tasks_inserted=${inserted} rooms_bound=${rooms} failed=${failed} conflicts=${conflicts}"
    auto_maybe_stop corpus
}

# ---------------------------------------------------------------------------
# Step 6: room + ACL (reuse the explicit `migrate` command unchanged)
# ---------------------------------------------------------------------------
auto_migrate_phase_status() {
    # $1 migrate state.json, $2 phase name (room_dryrun/room_apply/acl_dryrun/acl_apply)
    sed -n 's/.*"'"$2"'": {"status": "\([^"]*\)".*/\1/p' "$1" 2>/dev/null | head -n 1
}

auto_room_acl() {
    if auto_skip_if_done room_acl; then auto_maybe_stop room_acl; return 0; fi
    auto_step_begin room_acl
    AUTO_PHASE="room_acl"
    local cls needed report="reports/room-acl.json"
    cls="$(auto_report_get reports/classify.json class)"
    needed="$(auto_report_bool reports/classify.json room_acl_needed)"
    [ -n "${needed}" ] || needed="false"

    if [ "${needed}" != "true" ]; then
        local skipped="${AUTO_RUN_DIR}/reports/room-acl-skipped.json" tmp="${AUTO_RUN_DIR}/reports/room-acl-skipped.json.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "skipped": true,\n'
            printf '  "reason": "classification=%s: room/ACL step is not required"\n' "$(json_escape "${cls}")"
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write room-acl-skipped report"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${skipped}" || auto_fail "cannot install room-acl-skipped report"
        auto_step_finish room_acl skipped "reports/room-acl-skipped.json" "classification=${cls}; room/ACL skipped"
        auto_maybe_stop room_acl
        return 0
    fi

    local -a margs=(--service-container "${MIGRATE_SERVICE_CONTAINER}" --controller-name "${CONTROLLER_NAME}" --report-dir "${AUTO_LEGACY_DIR}")
    [ -n "${MIGRATE_OWNER_MAP}" ] && margs+=(--owner-map "${MIGRATE_OWNER_MAP}")
    [ -n "${MIGRATE_EXCLUDE_PROJECTS}" ] && margs+=(--exclude-projects "${MIGRATE_EXCLUDE_PROJECTS}")
    [ "${MIGRATE_SKIP_ROOMS}" = "1" ] && margs+=(--skip-rooms)
    [ "${MIGRATE_CREATE_ROOMS}" = "1" ] && margs+=(--create-rooms)
    [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" = "1" ] && margs+=(--accept-needs-owner)
    # A routes-cutover-enabled instance (r185 shape) already serves from the
    # service; room/ACL migration is add-only DB work, so the explicit
    # emergency override is passed and recorded in the migrate state.
    if [ "${AUTO_ROUTES_CUTOVER}" = "true" ]; then
        margs+=(--allow-cutover)
    fi
    if [ "${AUTO_MODE}" = "apply" ]; then
        margs+=(--apply --yes --maintenance-ack --backup-ack --backup-path "${AUTO_BACKUP_DIR}")
    fi

    local out="${AUTO_RUN_DIR}/reports/room-acl.out" rc=0
    bash "${SCRIPT_DIR}/agentteams-upgrade.sh" migrate "${margs[@]}" > "${out}" 2>&1
    rc=$?
    if [ "${rc}" -ne 0 ]; then
        local mstate="${AUTO_LEGACY_DIR}/state.json" mstatus="" mdetail=""
        if [ -f "${mstate}" ]; then
            mstatus="$(migrate_state_str "${mstate}" status)"
            mdetail="$(migrate_state_str "${mstate}" detail)"
        fi
        local needs_owner=0 needs_team=0
        if [ -f "${mstate}" ]; then
            if [ "${AUTO_MODE}" = "apply" ]; then
                needs_owner="$(migrate_state_int "${mstate}" apply_needs_owner)"; needs_team="$(migrate_state_int "${mstate}" apply_needs_team)"
                if [ -z "${needs_owner}" ]; then needs_owner="$(migrate_state_int "${mstate}" dryrun_needs_owner)"; fi
                if [ -z "${needs_team}" ]; then needs_team="$(migrate_state_int "${mstate}" dryrun_needs_team)"; fi
            else
                needs_owner="$(migrate_state_int "${mstate}" dryrun_needs_owner)"; needs_team="$(migrate_state_int "${mstate}" dryrun_needs_team)"
            fi
        fi
        local btmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "room_acl_rc": 3,\n'
            printf '  "room_acl_migrate_status": "%s",\n' "$(json_escape "${mstatus}")"
            printf '  "room_acl_migrate_detail": "%s",\n' "$(json_escape "${mdetail}")"
            printf '  "room_acl_needs_owner": %s,\n' "${needs_owner:-0}"
            printf '  "room_acl_needs_team": %s,\n' "${needs_team:-0}"
            printf '  "room_acl_out": "reports/room-acl.out"\n'
            printf '}\n'
        } > "${btmp}" || true
        [ -f "${btmp}" ] && { chmod 600 "${btmp}" 2>/dev/null || true; mv -f "${btmp}" "${AUTO_RUN_DIR}/${report}" 2>/dev/null || true; }
        if [ "${mstatus}" = "blocked" ]; then
            auto_step_finish room_acl blocked "${report}" "migrate blocked: ${mdetail}"
            auto_block "room/ACL migration blocked: ${mdetail:-see ${out}}"
        fi
        auto_step_finish room_acl failed "${report}" "migrate failed: ${mdetail}"
        auto_fail "room/ACL migration failed: ${mdetail:-see ${out}}"
    fi
    local mstate="${AUTO_LEGACY_DIR}/state.json"
    [ -f "${mstate}" ] || auto_fail "migrate succeeded but ${mstate} is missing"
    local mstatus room_apply acl_apply acl_dry needs_owner needs_team created allow_c
    mstatus="$(migrate_state_str "${mstate}" status)"
    room_apply="$(auto_migrate_phase_status "${mstate}" room_apply)"
    acl_apply="$(auto_migrate_phase_status "${mstate}" acl_apply)"
    acl_dry="$(auto_migrate_phase_status "${mstate}" acl_dryrun)"
    allow_c="$(migrate_json_bool "${mstate}" allow_cutover)"
    created="$(migrate_state_int "${mstate}" apply_created_rooms)"; case "${created}" in ''|*[!0-9]*) created=0 ;; esac
    if [ "${AUTO_MODE}" = "apply" ] && [ "${acl_apply}" = "done" ]; then
        needs_owner="$(migrate_state_int "${mstate}" apply_needs_owner)"
        needs_team="$(migrate_state_int "${mstate}" apply_needs_team)"
    else
        needs_owner="$(migrate_state_int "${mstate}" dryrun_needs_owner)"
        needs_team="$(migrate_state_int "${mstate}" dryrun_needs_team)"
    fi
    case "${needs_owner}" in ''|*[!0-9]*) needs_owner=0 ;; esac
    case "${needs_team}" in ''|*[!0-9]*) needs_team=0 ;; esac
    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "room_acl_rc": 0,\n'
        printf '  "room_acl_migrate_status": "%s",\n' "$(json_escape "${mstatus}")"
        printf '  "room_acl_room_apply": "%s",\n' "$(json_escape "${room_apply}")"
        printf '  "room_acl_acl_apply": "%s",\n' "$(json_escape "${acl_apply}")"
        printf '  "room_acl_acl_dryrun": "%s",\n' "$(json_escape "${acl_dry}")"
        printf '  "room_acl_allow_cutover": %s,\n' "$([ "${allow_c}" = "true" ] && printf true || printf false)"
        printf '  "room_acl_skip_rooms": %s,\n' "$([ "${MIGRATE_SKIP_ROOMS}" = "1" ] && printf true || printf false)"
        printf '  "room_acl_needs_owner": %s,\n' "${needs_owner}"
        printf '  "room_acl_needs_team": %s,\n' "${needs_team}"
        printf '  "room_acl_created_rooms": %s,\n' "${created}"
        printf '  "room_acl_migrate_state": "legacy/state.json",\n'
        printf '  "room_acl_migrate_state_sha256": "%s"\n' "$(migrate_sha256_file "${mstate}")"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write room/ACL report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install room/ACL report"
    if [ "${AUTO_MODE}" = "apply" ] && [ "${needs_team}" != "0" ]; then
        auto_step_finish room_acl blocked "${report}" "ACL needs_team=${needs_team}"
        auto_block "ACL gate: needs_team=${needs_team} (must be 0 before cutover; resolve res.teams and rerun)"
    fi
    if [ "${AUTO_MODE}" = "apply" ] && [ "${needs_owner}" != "0" ] && [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" != "1" ]; then
        auto_step_finish room_acl blocked "${report}" "ACL needs_owner=${needs_owner}"
        auto_block "ACL gate: needs_owner=${needs_owner} (supply --owner-map or explicitly --accept-needs-owner)"
    fi
    auto_step_finish room_acl done "${report}" "needs_owner=${needs_owner} needs_team=${needs_team} allow_cutover=${allow_c} created_rooms=${created}"
    auto_maybe_stop room_acl
}

# ---------------------------------------------------------------------------
# Step 7: cutover (gates + cutover.env; optional controller rebuild)
# ---------------------------------------------------------------------------
auto_cutover_target_lines() {
    local f
    for f in ${AUTO_RESOURCE_FLAGS} ${AUTO_TASKFORGE_FLAGS}; do
        printf '%s=true\n' "${f}"
    done
    if [ "${AUTO_KINE_TARGET}" = "off" ]; then
        printf 'AGENTTEAMS_KINE=off\n'
    fi
}

auto_cutover_compute() {
    local missing="" k v cur
    while IFS='=' read -r k v; do
        [ -n "${k}" ] || continue
        cur="$(auto_env_value "${CONTROLLER_NAME}" "${k}")"
        if [ "${v}" = "off" ]; then
            case "$(printf '%s' "${cur}" | tr 'A-Z' 'a-z')" in
                off|0|false|no) ;;
                *) missing="${missing:+${missing},}${k}" ;;
            esac
        else
            migrate_is_truthy "${cur}" || missing="${missing:+${missing},}${k}"
        fi
    done <<EOF
$(auto_cutover_target_lines)
EOF
    AUTO_CUTOVER_MISSING="${missing}"
    if [ -z "${missing}" ]; then
        AUTO_CUTOVER_SATISFIED="true"
    else
        AUTO_CUTOVER_SATISFIED="false"
    fi
}

auto_cutover_gate_fail() {
    AUTO_CUTOVER_GATE_OK="false"
    AUTO_CUTOVER_GATE_DETAIL="${AUTO_CUTOVER_GATE_DETAIL:+${AUTO_CUTOVER_GATE_DETAIL}; }$1"
}

auto_write_cutover_report() {
    # $1 gate_ok (true|false), $2 gate_detail, $3 satisfied, $4 prepared,
    # $5 applied, $6 missing keys, $7 env file, $8 verify rc
    local gate_ok="$1" gate_detail="$2" satisfied="$3" prepared="$4" applied="$5" missing="$6" env_file="$7" vrc="${8:-0}"
    local report="reports/cutover.json" tmp="${AUTO_RUN_DIR}/reports/cutover.json.tmp.$$"
    local mb="false"
    [ -n "${missing}" ] && mb="true"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "mode": "%s",\n' "$(json_escape "${AUTO_MODE}")"
        printf '  "cutover_target": "%s",\n' "$(json_escape "${AUTO_KINE_TARGET}")"
        printf '  "cutover_gate_ok": %s,\n' "${gate_ok}"
        printf '  "cutover_gate_detail": "%s",\n' "$(json_escape "${gate_detail}")"
        printf '  "cutover_satisfied": %s,\n' "${satisfied}"
        printf '  "cutover_prepared": %s,\n' "${prepared}"
        printf '  "cutover_applied": %s,\n' "${applied}"
        printf '  "cutover_missing": "%s",\n' "$(json_escape "${missing}")"
        printf '  "cutover_missing_any": %s,\n' "${mb}"
        printf '  "cutover_env_file": "%s",\n' "$(json_escape "${env_file}")"
        printf '  "cutover_verify_rc": %s,\n' "${vrc}"
        printf '  "cutover_mat_cutover": %s,\n' "$([ "${AUTO_MAT_CUTOVER}" = "true" ] && printf true || printf false)"
        printf '  "cutover_target_keys": [%s]\n' "$(auto_cutover_target_lines | awk 'BEGIN{first=1} {if(!first) printf ","; first=0; printf "\"%s\"", $0}' | sed 's/=[^"]*//g')"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write cutover report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${AUTO_RUN_DIR}/${report}" || auto_fail "cannot install cutover report"
}

auto_run_verify_tool() {
    # Runs agentteams-verify in the service container; sets AUTO_VERIFY_RC and
    # copies the JSON report to reports/verify-tool.json.
    AUTO_VERIFY_RC=0
    [ -f "${AUTO_EXPORT_DIR}/manifest.json" ] || { AUTO_VERIFY_RC=2; return 0; }
    local svc="${MIGRATE_SERVICE_CONTAINER}"
    local cpath="/tmp/at-auto-verify-${AUTO_RUN_ID}"
    local creport="/tmp/at-auto-verify-${AUTO_RUN_ID}.json"
    auto_container_rm "${svc}" "${cpath}"
    auto_container_rm "${svc}" "${creport}"
    rm -f "${AUTO_RUN_DIR}/reports/verify-tool.json" 2>/dev/null || true
    if ! auto_copy_dir_to_container "${AUTO_EXPORT_DIR}" "${svc}" "${cpath}"; then
        AUTO_VERIFY_RC=2
        return 0
    fi
    "${DOCKER_CMD}" exec "${svc}" agentteams-verify -export-dir "${cpath}" -json-out "${creport}" > "${AUTO_RUN_DIR}/reports/verify.out" 2>&1
    AUTO_VERIFY_RC=$?
    "${DOCKER_CMD}" cp "${svc}:${creport}" "${AUTO_RUN_DIR}/reports/verify-tool.json" >/dev/null 2>&1 || true
    auto_container_rm "${svc}" "${cpath}"
    auto_container_rm "${svc}" "${creport}"
    return 0
}

auto_cutover() {
    if auto_skip_if_done cutover; then auto_maybe_stop cutover; return 0; fi
    auto_step_begin cutover
    AUTO_PHASE="cutover"
    local cls report="reports/cutover.json"
    cls="$(auto_report_get reports/classify.json class)"
    [ -n "${cls}" ] || auto_fail "classify report is missing; cannot compute cutover"

    if [ "${cls}" = "fresh" ]; then
        local skipped="${AUTO_RUN_DIR}/reports/cutover-skipped.json" tmp="${AUTO_RUN_DIR}/reports/cutover-skipped.json.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "skipped": true,\n'
            printf '  "reason": "fresh install: no data to cut over; new installs run with KINE=off (installer/T-67)"\n'
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write cutover-skipped report"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${skipped}" || auto_fail "cannot install cutover-skipped report"
        auto_step_finish cutover skipped "reports/cutover-skipped.json" "fresh install; no cutover needed"
        auto_maybe_stop cutover
        return 0
    fi

    AUTO_CUTOVER_GATE_OK="true"
    AUTO_CUTOVER_GATE_DETAIL=""
    AUTO_CUTOVER_PREPARED="false"
    AUTO_CUTOVER_APPLIED="false"
    auto_cutover_compute

    if [ "${AUTO_MODE}" = "dry-run" ]; then
        auto_write_cutover_report "false" "dry-run: gates run before cutover in apply" \
            "${AUTO_CUTOVER_SATISFIED}" "false" "false" "${AUTO_CUTOVER_MISSING}" "" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover planned "${report}" "target=${AUTO_KINE_TARGET} satisfied=${AUTO_CUTOVER_SATISFIED} missing=${AUTO_CUTOVER_MISSING:-none}"
        auto_maybe_stop cutover
        return 0
    fi

    # ---- pre-cutover gates (apply only) ----
    local import_errors="" corpus_mode="" corpus_failed="" room_needed="" rn_owner="" rn_team=""
    local ea_count="${AUTO_EXPORT_EXTERNAL_AGENTS}" ea_db=0 ea_errors="" ea_apply=""
    if [ "${cls}" != "no-kine" ]; then
        import_errors="$(auto_report_int reports/import.json import_errors_total)"
        if [ -z "${import_errors}" ]; then
            auto_cutover_gate_fail "import report is missing"
        elif [ "${import_errors}" != "0" ]; then
            auto_cutover_gate_fail "import reported errors=${import_errors}"
        fi
    fi
    corpus_mode="$(auto_report_get reports/classify.json corpus_mode)"
    if [ "${corpus_mode}" != "skip" ]; then
        corpus_failed="$(auto_report_int reports/corpus.json corpus_failed)"
        if [ -z "${corpus_failed}" ]; then
            auto_cutover_gate_fail "corpus report is missing"
        elif [ "${corpus_failed}" != "0" ]; then
            auto_cutover_gate_fail "corpus reported failed=${corpus_failed}"
        fi
    fi
    room_needed="$(auto_report_bool reports/classify.json room_acl_needed)"
    if [ "${room_needed}" = "true" ]; then
        rn_owner="$(auto_report_int reports/room-acl.json room_acl_needs_owner)"
        rn_team="$(auto_report_int reports/room-acl.json room_acl_needs_team)"
        if [ -z "${rn_owner}" ] && [ -z "${rn_team}" ]; then
            auto_cutover_gate_fail "room/ACL report is missing"
        else
            [ "${rn_team:-0}" = "0" ] || auto_cutover_gate_fail "ACL needs_team=${rn_team}"
            if [ "${rn_owner:-0}" != "0" ] && [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" != "1" ]; then
                auto_cutover_gate_fail "ACL needs_owner=${rn_owner}"
            fi
        fi
    fi
    if [ "${AUTO_EXPORT_LOOPS}" -gt 0 ] 2>/dev/null; then
        if [ "${AUTO_KINE_TARGET}" = "off" ]; then
            auto_cutover_gate_fail "loops=${AUTO_EXPORT_LOOPS}: Loop CRs are inventory-only, so KINE=off cutover is refused"
        elif [ "${AUTO_ALLOW_UNMIGRATED_LOOPS}" != "1" ]; then
            auto_cutover_gate_fail "loops=${AUTO_EXPORT_LOOPS}; pass --allow-unmigrated-loops to record and keep KINE=on"
        else
            warn "loops=${AUTO_EXPORT_LOOPS} stay unmigrated (recorded); KINE=on must be retained"
        fi
    fi

    # refresh DB counts (post-import) for the EA and verify gates
    if [ -n "${AUTO_DB_CONTAINER_RESOLVED}" ]; then
        auto_db_query_counts || warn "cannot re-query DB counts before cutover"
    fi
    if [ "${ea_count}" -gt 0 ] 2>/dev/null; then
        ea_db="${AUTO_DB_EXTERNAL_AGENTS}"
        ea_errors="$(auto_report_int reports/import.json import_ea_errors)"; ea_errors="${ea_errors:-0}"
        ea_apply="$(auto_report_bool reports/import.json import_ea_apply_ran)"; ea_apply="${ea_apply:-false}"
        [ "${ea_errors}" = "0" ] || auto_cutover_gate_fail "EA import errors=${ea_errors}"
        if [ "${AUTO_DB_COUNTS_AVAILABLE}" = "true" ] && [ "${ea_db}" -lt "${ea_count}" ] 2>/dev/null; then
            auto_cutover_gate_fail "res.external_agents=${ea_db} does not cover exported ExternalAgents=${ea_count}"
        fi
        if [ "${ea_apply}" != "true" ]; then
            local ea_dry_created
            ea_dry_created="$(auto_report_int reports/import.json import_ea_dry_created)"; ea_dry_created="${ea_dry_created:-0}"
            if [ "${ea_dry_created}" -gt 0 ] 2>/dev/null && [ "${AUTO_DB_COUNTS_AVAILABLE}" != "true" ]; then
                auto_cutover_gate_fail "EA import dry-run wanted to create ${ea_dry_created} row(s) but no apply was run"
            fi
        fi
    fi

    # kine snapshot vs export: equal counts mean no writes landed between the
    # snapshot and the export (the freeze window check).
    if [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
        if [ "${AUTO_KINE_COUNTS_AVAILABLE}" = "true" ]; then
            local mismatch=""
            [ "${AUTO_KINE_WORKERS}" = "${AUTO_EXPORT_WORKERS}" ] || mismatch="${mismatch:+${mismatch}, }workers(kine=${AUTO_KINE_WORKERS},export=${AUTO_EXPORT_WORKERS})"
            [ "${AUTO_KINE_TEAMS}" = "${AUTO_EXPORT_TEAMS}" ] || mismatch="${mismatch:+${mismatch}, }teams(kine=${AUTO_KINE_TEAMS},export=${AUTO_EXPORT_TEAMS})"
            [ "${AUTO_KINE_HUMANS}" = "${AUTO_EXPORT_HUMANS}" ] || mismatch="${mismatch:+${mismatch}, }humans(kine=${AUTO_KINE_HUMANS},export=${AUTO_EXPORT_HUMANS})"
            [ "${AUTO_KINE_MANAGERS}" = "${AUTO_EXPORT_MANAGERS}" ] || mismatch="${mismatch:+${mismatch}, }managers(kine=${AUTO_KINE_MANAGERS},export=${AUTO_EXPORT_MANAGERS})"
            [ "${AUTO_KINE_LOOPS}" = "${AUTO_EXPORT_LOOPS}" ] || mismatch="${mismatch:+${mismatch}, }loops(kine=${AUTO_KINE_LOOPS},export=${AUTO_EXPORT_LOOPS})"
            [ "${AUTO_KINE_EXTERNAL_AGENTS}" = "${AUTO_EXPORT_EXTERNAL_AGENTS}" ] || mismatch="${mismatch:+${mismatch}, }externalAgents(kine=${AUTO_KINE_EXTERNAL_AGENTS},export=${AUTO_EXPORT_EXTERNAL_AGENTS})"
            [ "${AUTO_KINE_MODEL_ACCESS_TABLES}" = "${AUTO_EXPORT_MODEL_ACCESS_TABLES}" ] || mismatch="${mismatch:+${mismatch}, }modelAccessTables(kine=${AUTO_KINE_MODEL_ACCESS_TABLES},export=${AUTO_EXPORT_MODEL_ACCESS_TABLES})"
            if [ -n "${mismatch}" ]; then
                auto_cutover_gate_fail "writes detected between the kine snapshot and export (${mismatch}); freeze writes and re-run in a new run-dir"
            fi
        elif [ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" != "1" ]; then
            auto_cutover_gate_fail "kine CR counts are unavailable; pass --allow-missing-kine-counts to override the write-window count check"
        else
            warn "kine counts unavailable; snapshot-vs-export count check skipped (--allow-missing-kine-counts)"
        fi
        # pre-cutover reconciliation: never cut over on a verify disagreement
        auto_run_verify_tool
        if [ "${AUTO_VERIFY_RC}" != "0" ]; then
            auto_cutover_gate_fail "agentteams-verify disagrees before cutover (rc=${AUTO_VERIFY_RC}); see reports/verify-tool.json and reports/verify.out"
        fi
    fi

    if [ "${AUTO_CUTOVER_GATE_OK}" != "true" ]; then
        auto_write_cutover_report "false" "${AUTO_CUTOVER_GATE_DETAIL}" \
            "${AUTO_CUTOVER_SATISFIED}" "false" "false" "${AUTO_CUTOVER_MISSING}" "" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover blocked "${report}" "cutover gate failed: ${AUTO_CUTOVER_GATE_DETAIL}"
        auto_block "cutover gate failed (no cutover applied): ${AUTO_CUTOVER_GATE_DETAIL}"
    fi

    if [ "${AUTO_CUTOVER_SATISFIED}" = "true" ]; then
        auto_write_cutover_report "true" "all cutover gates passed" "true" "false" "false" "" "" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover done "${report}" "cutover target already in effect (target=${AUTO_KINE_TARGET})"
        auto_maybe_stop cutover
        return 0
    fi

    # prepare cutover.env (delta only, 0600)
    mkdir -p "${AUTO_RUN_DIR}/cutover" || auto_fail "cannot create cutover dir"
    local cutover_env="${AUTO_RUN_DIR}/cutover/cutover.env"
    auto_cutover_target_lines > "${cutover_env}" 2>/dev/null || auto_fail "cannot write cutover.env"
    chmod 600 "${cutover_env}" 2>/dev/null || true
    AUTO_CUTOVER_PREPARED="true"

    if [ "${AUTO_APPLY_CUTOVER}" != "1" ]; then
        auto_write_cutover_report "true" "all cutover gates passed" "false" "true" "false" \
            "${AUTO_CUTOVER_MISSING}" "cutover/cutover.env" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover prepared "${report}" "cutover.env prepared; missing=${AUTO_CUTOVER_MISSING}; apply with --apply-cutover or the installer"
        log "cutover env prepared at ${cutover_env}: missing keys ${AUTO_CUTOVER_MISSING}"
        log "cutover not applied (default). Apply with: ${PROG} migrate-auto --apply --yes --maintenance-ack --run-dir ${AUTO_RUN_DIR} --apply-cutover (or let the installer/T-67 rebuild the controller with cutover.env)"
        auto_maybe_stop cutover
        return 0
    fi

    # ---- optional apply: rebuild the controller with the merged env ----
    if [ ! -f "${AUTO_BACKUP_DIR}/controller.env" ]; then
        auto_block "cannot apply cutover: ${AUTO_BACKUP_DIR}/controller.env snapshot is missing"
    fi
    local merged="${AUTO_RUN_DIR}/cutover/controller.env" merge_tmp="${AUTO_RUN_DIR}/cutover/controller.env.tmp.$$"
    if ! "${DOCKER_CMD}" inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "${CONTROLLER_NAME}" > "${merged}" 2>/dev/null; then
        cp "${AUTO_BACKUP_DIR}/controller.env" "${merged}" || auto_block "cannot build the merged controller env for cutover"
    fi
    local k v
    while IFS='=' read -r k v; do
        [ -n "${k}" ] || continue
        if ! awk -v k="${k}" -v v="${v}" 'BEGIN{done=0} index($0,k"=")==1 {print k"="v; done=1; next} {print} END{if(!done) print k"="v}' "${merged}" > "${merge_tmp}"; then
            auto_fail "cannot merge ${k} into the cutover controller env"
        fi
        mv -f "${merge_tmp}" "${merged}" || auto_fail "cannot replace the cutover controller env"
    done <<EOF
$(auto_cutover_target_lines)
EOF
    chmod 600 "${merged}" 2>/dev/null || true
    local img="${CONTROLLER_IMAGE:-${AUTO_CTRL_IMAGE}}"
    [ -n "${img}" ] || auto_block "cannot apply cutover: no controller image (pass --controller-image)"
    local -a cargs=(controller --yes --controller-image "${img}" --env-file "${merged}" --allow-env-drift \
        --backup-dir "${AUTO_BACKUP_DIR}" --state-file "${AUTO_RUN_DIR}/cutover-controller-state.json" \
        --log-file "${AUTO_RUN_DIR}/cutover-controller.log" --controller-name "${CONTROLLER_NAME}" --timeout "${TIMEOUT}")
    [ "${KEEP_FAILED}" = "1" ] && cargs+=(--keep-failed)
    [ "${ALLOW_GATEWAY_DOWN}" = "1" ] && cargs+=(--allow-gateway-down)
    [ -n "${HIGRESS_BACKFILL_DIR}" ] && cargs+=(--higress-backfill-dir "${HIGRESS_BACKFILL_DIR}")
    log "applying cutover: rebuilding ${CONTROLLER_NAME} with cutover env (merged env ${merged})"
    bash "${SCRIPT_DIR}/agentteams-upgrade.sh" "${cargs[@]}" > "${AUTO_RUN_DIR}/reports/cutover-controller.out" 2>&1
    local crc=$?
    if [ "${crc}" -ne 0 ]; then
        auto_write_cutover_report "true" "all cutover gates passed" "false" "true" "false" \
            "${AUTO_CUTOVER_MISSING}" "cutover/cutover.env" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover failed "${report}" "controller cutover rebuild failed (rc=${crc}); see reports/cutover-controller.out"
        auto_fail "cutover controller rebuild failed (rc=${crc}); the controller step rolls back the old container. See ${AUTO_RUN_DIR}/reports/cutover-controller.out"
    fi
    auto_collect_kine
    auto_collect_flags
    auto_cutover_compute
    if [ "${AUTO_CUTOVER_SATISFIED}" != "true" ]; then
        auto_write_cutover_report "true" "all cutover gates passed" "false" "true" "false" \
            "${AUTO_CUTOVER_MISSING}" "cutover/cutover.env" "${AUTO_VERIFY_RC}"
        auto_step_finish cutover failed "${report}" "cutover env not effective after rebuild; missing=${AUTO_CUTOVER_MISSING}"
        auto_block "cutover env is not effective after the controller rebuild (missing: ${AUTO_CUTOVER_MISSING})"
    fi
    AUTO_CUTOVER_APPLIED="true"
    # The pre-cutover verify result no longer describes the stack after the
    # controller rebuild: force the verify step to run again.
    rm -f "$(auto_marker_path verify)" 2>/dev/null || true
    auto_write_cutover_report "true" "all cutover gates passed" "true" "true" "true" "" "cutover/cutover.env" "${AUTO_VERIFY_RC}"
    auto_step_finish cutover done "${report}" "cutover applied: controller rebuilt with ${img} and the cutover env"
    auto_maybe_stop cutover
}

# ---------------------------------------------------------------------------
# Step 8: verify (agentteams-verify + counts + ACL/EA/loop gates + health)
# ---------------------------------------------------------------------------
auto_verify() {
    if auto_skip_if_done verify; then auto_maybe_stop verify; return 0; fi
    auto_step_begin verify
    AUTO_PHASE="verify"
    local cls report="reports/verify.json"
    cls="$(auto_report_get reports/classify.json class)"
    [ -n "${cls}" ] || auto_fail "classify report is missing; cannot verify"

    if [ "${AUTO_MODE}" = "dry-run" ]; then
        local plan="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
        {
            printf '{\n'
            printf '  "generated_at": "%s",\n' "$(auto_now)"
            printf '  "verify_planned": true,\n'
            printf '  "note": "dry-run: agentteams-verify, DB counts, ACL/EA gates and the health gate run in apply"\n'
            printf '}\n'
        } > "${tmp}" || auto_fail "cannot write verify plan"
        chmod 600 "${tmp}" 2>/dev/null || true
        mv -f "${tmp}" "${plan}" || auto_fail "cannot install verify plan"
        auto_step_finish verify planned "${report}" "dry-run: verify planned"
        auto_maybe_stop verify
        return 0
    fi

    local fails="" verify_rc="-1" verify_ok="true" verify_tool_ran="false" verify_diffs=0 health_ok="true"
    local acl_checked="false" needs_owner=0 needs_team=0 db_covered="true"
    local cut_sat="false" cut_app="false"

    if ! healthz_ok; then
        fails="${fails:+${fails}; }controller healthz failed"
        health_ok="false"
    fi
    if ! agt_ok; then
        fails="${fails:+${fails}; }controller agt get teams/workers failed"
        health_ok="false"
    fi

    # The export directory survives a KINE=off cutover, so the reconciliation
    # still runs when kine is no longer active (no export -> verify-lite).
    if [ -f "${AUTO_EXPORT_DIR}/manifest.json" ]; then
        verify_tool_ran="true"
        auto_run_verify_tool
        verify_rc="${AUTO_VERIFY_RC}"
        if [ -f "${AUTO_RUN_DIR}/reports/verify-tool.json" ]; then
            verify_ok="$(migrate_json_bool "${AUTO_RUN_DIR}/reports/verify-tool.json" ok)"
            [ -n "${verify_ok}" ] || verify_ok="false"
            verify_diffs="$(migrate_json_int "${AUTO_RUN_DIR}/reports/verify-tool.json" differences)"
            case "${verify_diffs}" in ''|*[!0-9]*) verify_diffs=0 ;; esac
        fi
        if [ "${verify_rc}" != "0" ]; then
            fails="${fails:+${fails}; }agentteams-verify rc=${verify_rc} differences=${verify_diffs}"
            verify_ok="false"
        fi
    fi

    if [ -n "${AUTO_DB_CONTAINER_RESOLVED}" ]; then
        if ! auto_db_query_counts; then
            fails="${fails:+${fails}; }cannot re-query DB counts at verify"
            db_covered="false"
        fi
    fi
    if [ "${AUTO_DB_COUNTS_AVAILABLE}" = "true" ]; then
        [ "${AUTO_DB_WORKERS}" -ge "${AUTO_EXPORT_WORKERS}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB workers ${AUTO_DB_WORKERS} < export ${AUTO_EXPORT_WORKERS}"; }
        [ "${AUTO_DB_TEAMS}" -ge "${AUTO_EXPORT_TEAMS}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB teams ${AUTO_DB_TEAMS} < export ${AUTO_EXPORT_TEAMS}"; }
        [ "${AUTO_DB_HUMANS}" -ge "${AUTO_EXPORT_HUMANS}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB humans ${AUTO_DB_HUMANS} < export ${AUTO_EXPORT_HUMANS}"; }
        [ "${AUTO_DB_MANAGERS}" -ge "${AUTO_EXPORT_MANAGERS}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB managers ${AUTO_DB_MANAGERS} < export ${AUTO_EXPORT_MANAGERS}"; }
        [ "${AUTO_DB_MODEL_ACCESS_TABLES}" -ge "${AUTO_EXPORT_MODEL_ACCESS_TABLES}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB model_access_tables ${AUTO_DB_MODEL_ACCESS_TABLES} < export ${AUTO_EXPORT_MODEL_ACCESS_TABLES}"; }
        [ "${AUTO_DB_EXTERNAL_AGENTS}" -ge "${AUTO_EXPORT_EXTERNAL_AGENTS}" ] 2>/dev/null || { db_covered="false"; fails="${fails:+${fails}; }DB external_agents ${AUTO_DB_EXTERNAL_AGENTS} < export ${AUTO_EXPORT_EXTERNAL_AGENTS}"; }
    elif [ "${AUTO_KINE_ACTIVE}" = "true" ]; then
        fails="${fails:+${fails}; }DB counts unavailable at verify"
        db_covered="false"
    fi

    local room_needed
    room_needed="$(auto_report_bool reports/classify.json room_acl_needed)"
    if [ "${room_needed}" = "true" ]; then
        acl_checked="true"
        needs_owner="$(auto_report_int reports/room-acl.json room_acl_needs_owner)"; case "${needs_owner}" in ''|*[!0-9]*) needs_owner=0 ;; esac
        needs_team="$(auto_report_int reports/room-acl.json room_acl_needs_team)"; case "${needs_team}" in ''|*[!0-9]*) needs_team=0 ;; esac
        if [ "${needs_team}" != "0" ]; then
            fails="${fails:+${fails}; }ACL needs_team=${needs_team}"
        fi
        if [ "${needs_owner}" != "0" ] && [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" != "1" ]; then
            fails="${fails:+${fails}; }ACL needs_owner=${needs_owner}"
        fi
    fi

    local loops_check=0
    loops_check="${AUTO_EXPORT_LOOPS}"
    if [ "${loops_check}" -gt 0 ] 2>/dev/null; then
        if [ "${AUTO_KINE_TARGET}" = "off" ] || [ "${AUTO_ALLOW_UNMIGRATED_LOOPS}" != "1" ]; then
            fails="${fails:+${fails}; }loops=${loops_check} unmigrated"
        fi
    fi

    cut_sat="$(auto_report_bool reports/cutover.json cutover_satisfied)"; [ -n "${cut_sat}" ] || cut_sat="false"
    cut_app="$(auto_report_bool reports/cutover.json cutover_applied)"; [ -n "${cut_app}" ] || cut_app="false"
    local awaiting="false"
    if [ "${cut_sat}" != "true" ]; then awaiting="true"; fi

    local rep="${AUTO_RUN_DIR}/${report}" tmp="${AUTO_RUN_DIR}/${report}.tmp.$$"
    local fails_b="false"
    [ -n "${fails}" ] && fails_b="true"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "classification": "%s",\n' "$(json_escape "${cls}")"
        printf '  "verify_planned": false,\n'
        printf '  "verify_rc": %s,\n' "${verify_rc}"
        printf '  "verify_tool_ran": %s,\n' "${verify_tool_ran}"
        printf '  "verify_ok": %s,\n' "${verify_ok}"
        printf '  "verify_differences": %s,\n' "${verify_diffs}"
        printf '  "verify_health": %s,\n' "${health_ok}"
        printf '  "verify_acl_checked": %s,\n' "${acl_checked}"
        printf '  "verify_needs_owner": %s,\n' "${needs_owner}"
        printf '  "verify_needs_team": %s,\n' "${needs_team}"
        printf '  "verify_loops": %s,\n' "${loops_check}"
        printf '  "verify_external_agents": %s,\n' "${AUTO_EXPORT_EXTERNAL_AGENTS}"
        printf '  "verify_db_covered": %s,\n' "${db_covered}"
        printf '  "verify_cutover_satisfied": %s,\n' "${cut_sat}"
        printf '  "verify_cutover_applied": %s,\n' "${cut_app}"
        printf '  "verify_awaiting_cutover": %s,\n' "${awaiting}"
        printf '  "verify_failed": %s,\n' "${fails_b}"
        printf '  "verify_failures": "%s",\n' "$(json_escape "${fails}")"
        printf '  "verify_tool_report": "reports/verify-tool.json"\n'
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write verify report"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${rep}" || auto_fail "cannot install verify report"
    if [ -n "${fails}" ]; then
        auto_step_finish verify failed "${report}" "verify failed: ${fails}"
        auto_fail "verify failed: ${fails}"
    fi
    auto_step_finish verify done "${report}" "verify_rc=${verify_rc} differences=${verify_diffs} health=${health_ok} acl_checked=${acl_checked} needs_owner=${needs_owner} needs_team=${needs_team} awaiting_cutover=${awaiting}"
    auto_maybe_stop verify
}

# ---------------------------------------------------------------------------
# Finalize
# ---------------------------------------------------------------------------
auto_finalize() {
    AUTO_PHASE="finalize"
    local cut_st status="done" detail=""
    cut_st="$(auto_marker_get cutover status)"
    if [ "${AUTO_MODE}" = "apply" ] && { [ "${cut_st}" = "prepared" ] || [ "${cut_st}" = "planned" ]; }; then
        status="awaiting-cutover"
        detail="migration complete; cutover env prepared (cutover/cutover.env); apply with --apply-cutover or the installer"
    else
        detail="migration chain complete"
    fi
    local final="${AUTO_RUN_DIR}/final.json" tmp="${AUTO_RUN_DIR}/final.json.tmp.$$"
    local recovery=""
    [ -f "${AUTO_RUN_DIR}/${AUTO_BACKUP_REPORT}" ] && recovery="${AUTO_BACKUP_REPORT}"
    {
        printf '{\n'
        printf '  "generated_at": "%s",\n' "$(auto_now)"
        printf '  "run_id": "%s",\n' "$(json_escape "${AUTO_RUN_ID}")"
        printf '  "mode": "%s",\n' "$(json_escape "${AUTO_MODE}")"
        printf '  "status": "%s",\n' "$(json_escape "${status}")"
        printf '  "classification": "%s",\n' "$(json_escape "${AUTO_CLASS}")"
        printf '  "cutover_status": "%s",\n' "$(json_escape "${cut_st}")"
        printf '  "cutover_target": "%s",\n' "$(json_escape "${AUTO_KINE_TARGET}")"
        printf '  "cutover_satisfied": %s,\n' "$([ "${AUTO_CUTOVER_SATISFIED}" = "true" ] && printf true || printf false)"
        printf '  "cutover_applied": %s,\n' "$([ "${AUTO_CUTOVER_APPLIED}" = "true" ] && printf true || printf false)"
        printf '  "backup_dir": "%s",\n' "$(json_escape "${AUTO_BACKUP_DIR}")"
        printf '  "recovery_point": "%s",\n' "$(json_escape "${recovery}")"
        printf '  "export": {"workers": %s, "teams": %s, "humans": %s, "managers": %s, "loops": %s, "model_access_tables": %s, "external_agents": %s},\n' \
            "${AUTO_EXPORT_WORKERS}" "${AUTO_EXPORT_TEAMS}" "${AUTO_EXPORT_HUMANS}" "${AUTO_EXPORT_MANAGERS}" \
            "${AUTO_EXPORT_LOOPS}" "${AUTO_EXPORT_MODEL_ACCESS_TABLES}" "${AUTO_EXPORT_EXTERNAL_AGENTS}"
        printf '  "db": {"workers": %s, "teams": %s, "humans": %s, "managers": %s, "external_agents": %s, "projects": %s, "tasks": %s}\n' \
            "${AUTO_DB_WORKERS}" "${AUTO_DB_TEAMS}" "${AUTO_DB_HUMANS}" "${AUTO_DB_MANAGERS}" \
            "${AUTO_DB_EXTERNAL_AGENTS}" "${AUTO_DB_PROJECTS}" "${AUTO_DB_TASKS}"
        printf '}\n'
    } > "${tmp}" || auto_fail "cannot write final.json"
    chmod 600 "${tmp}" 2>/dev/null || true
    mv -f "${tmp}" "${final}" || auto_fail "cannot install final.json"
    AUTO_STATUS="${status}"
    AUTO_DETAIL="${detail}"
    auto_write_state || true
    log "migration chain ${status}: run_dir=${AUTO_RUN_DIR} state=${AUTO_STATE_FILE} classification=${AUTO_CLASS} cutover=${cut_st}"
    if [ "${JSON}" = "1" ] && [ -f "${AUTO_STATE_FILE}" ]; then
        cat "${AUTO_STATE_FILE}"
    fi
}

# ---------------------------------------------------------------------------
# Command: migrate-auto
# ---------------------------------------------------------------------------
auto_detect_runtime() {
    if [ -n "${AGENTTEAMS_CONTAINER_CMD:-}" ]; then
        if ! command -v "${AGENTTEAMS_CONTAINER_CMD}" >/dev/null 2>&1; then
            die "AGENTTEAMS_CONTAINER_CMD not found: ${AGENTTEAMS_CONTAINER_CMD}" "${EXIT_GATE}"
        fi
        DOCKER_CMD="${AGENTTEAMS_CONTAINER_CMD}"
    elif command -v docker >/dev/null 2>&1; then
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

cmd_migrate_auto() {
    auto_validate_flags
    auto_prepare_paths
    auto_detect_runtime
    auto_compute_fingerprint
    auto_check_existing_state
    auto_init_state
    trap 'true' EXIT
    log "auto migration run ${AUTO_RUN_ID} attempt ${AUTO_ATTEMPT}: mode=${AUTO_MODE} run_dir=${AUTO_RUN_DIR}"
    if [ "${YES}" = "1" ] && [ "${AUTO_APPLY}" != "1" ]; then
        log "note: --yes has no effect without --apply; staying read-only"
    elif [ "${AUTO_APPLY}" = "1" ]; then
        log "apply mode: M0 backup, add-only writes, and cutover gate/apply are enabled (maintenance freeze acknowledged)"
    fi
    # A completed apply run is terminal: verify every checkpoint hash first.
    if [ "${AUTO_PREV_STATUS}" = "done" ] && [ "${AUTO_APPLY}" = "1" ]; then
        if auto_all_steps_satisfied; then
            log "already-done: ${AUTO_RUN_DIR} is complete and all report hashes verify; nothing to do"
            if [ "${JSON}" = "1" ]; then cat "${AUTO_STATE_FILE}"; fi
            exit "${EXIT_OK}"
        fi
    fi
    auto_preflight
    auto_backup
    auto_export
    auto_classify
    auto_import
    auto_corpus
    auto_room_acl
    auto_cutover
    auto_verify
    auto_finalize
}

# ---------------------------------------------------------------------------
# Command: upgrade (composite: M0 backup -> controller -> migrate-auto)
# ---------------------------------------------------------------------------
cmd_upgrade() {
    local apply=0
    if [ "${YES}" = "1" ] && [ "${DRY_RUN}" != "1" ]; then apply=1; fi
    if [ "${apply}" = "1" ] && [ "${MIGRATE_MAINTENANCE_ACK}" != "1" ]; then
        die "usage: upgrade --yes requires --maintenance-ack (Manager/Workers/legacy writers frozen)" "${EXIT_USAGE}"
    fi
    if [ -z "${AUTO_RUN_DIR}" ]; then
        AUTO_RUN_DIR="${HOME:-${TMPDIR:-/tmp}}/agentteams-upgrade-runs/$(date -u +%Y%m%dT%H%M%SZ)"
    fi
    if [ -e "${AUTO_RUN_DIR}" ] && [ ! -d "${AUTO_RUN_DIR}" ]; then
        die "run dir exists and is not a directory: ${AUTO_RUN_DIR}" "${EXIT_USAGE}"
    fi
    mkdir -p "${AUTO_RUN_DIR}" || die "cannot create run dir: ${AUTO_RUN_DIR}" "${EXIT_GATE}"
    chmod 700 "${AUTO_RUN_DIR}" 2>/dev/null || true
    AUTO_RUN_DIR="$(cd "${AUTO_RUN_DIR}" && pwd)" || die "cannot resolve run dir: ${AUTO_RUN_DIR}" "${EXIT_GATE}"
    if [ -z "${AUTO_BACKUP_DIR}" ]; then
        if [ -n "${BACKUP_DIR}" ]; then AUTO_BACKUP_DIR="${BACKUP_DIR}"; else AUTO_BACKUP_DIR="${AUTO_RUN_DIR}/backup"; fi
    fi
    mkdir -p "${AUTO_BACKUP_DIR}" || die "cannot create backup dir: ${AUTO_BACKUP_DIR}" "${EXIT_GATE}"
    chmod 700 "${AUTO_BACKUP_DIR}" 2>/dev/null || true
    AUTO_BACKUP_DIR="$(cd "${AUTO_BACKUP_DIR}" && pwd)" || die "cannot resolve backup dir: ${AUTO_BACKUP_DIR}" "${EXIT_GATE}"
    [ -n "${LOG_FILE}" ] || LOG_FILE="${AUTO_RUN_DIR}/upgrade.log"

    local self="${SCRIPT_DIR}/agentteams-upgrade.sh"
    local -a chain=(migrate-auto --run-dir "${AUTO_RUN_DIR}" --backup-dir "${AUTO_BACKUP_DIR}" \
        --service-container "${MIGRATE_SERVICE_CONTAINER}" --controller-name "${CONTROLLER_NAME}" \
        --kine="${AUTO_KINE_TARGET}")
    [ -n "${MIGRATE_OWNER_MAP}" ] && chain+=(--owner-map "${MIGRATE_OWNER_MAP}")
    [ -n "${MIGRATE_EXCLUDE_PROJECTS}" ] && chain+=(--exclude-projects "${MIGRATE_EXCLUDE_PROJECTS}")
    [ "${MIGRATE_SKIP_ROOMS}" = "1" ] && chain+=(--skip-rooms)
    [ "${MIGRATE_CREATE_ROOMS}" = "1" ] && chain+=(--create-rooms)
    [ "${MIGRATE_ACCEPT_NEEDS_OWNER}" = "1" ] && chain+=(--accept-needs-owner)
    [ -n "${AUTO_CORPUS_DIR}" ] && chain+=(--corpus-dir "${AUTO_CORPUS_DIR}")
    [ "${AUTO_SKIP_CORPUS}" = "1" ] && chain+=(--skip-corpus)
    [ "${AUTO_RECONCILE_IMPORT}" = "1" ] && chain+=(--reconcile-import)
    [ "${AUTO_ALLOW_UNMIGRATED_LOOPS}" = "1" ] && chain+=(--allow-unmigrated-loops)
    [ -n "${AUTO_DB_CONTAINER}" ] && chain+=(--db-container "${AUTO_DB_CONTAINER}")
    [ "${AUTO_ALLOW_NO_DB_DUMP}" = "1" ] && chain+=(--allow-no-db-dump)
    [ "${AUTO_ALLOW_MISSING_KINE_COUNTS}" = "1" ] && chain+=(--allow-missing-kine-counts)
    [ "${AUTO_APPLY_CUTOVER}" = "1" ] && chain+=(--apply-cutover)
    [ -n "${CONTROLLER_IMAGE}" ] && chain+=(--controller-image "${CONTROLLER_IMAGE}")
    [ -n "${LOG_FILE}" ] && chain+=(--log-file "${LOG_FILE}")

    if [ "${apply}" = "0" ]; then
        log "upgrade plan (read-only): run_dir=${AUTO_RUN_DIR} backup_dir=${AUTO_BACKUP_DIR}"
        log "  1. migrate-auto --dry-run: preflight, M0 plan, export, classification, import dry-run, room/ACL dry-run, cutover plan"
        if [ -n "${CONTROLLER_IMAGE}" ]; then
            log "  2. controller: upgrade to ${CONTROLLER_IMAGE} (skipped in dry-run; kine stays on in the window)"
        else
            log "  2. controller: no --controller-image (migration only; skipped)"
        fi
        log "  3. migrate-auto --apply --yes --maintenance-ack: preflight + M0 backup -> import -> corpus -> room/ACL -> cutover -> verify"
        bash "${self}" "${chain[@]}" --dry-run
        exit $?
    fi

    log "upgrade: step 1/3 preflight + M0 backup (migrate-auto --stop-after backup)"
    bash "${self}" "${chain[@]}" --apply --yes --maintenance-ack --stop-after backup
    local rc=$?
    if [ "${rc}" -ne 0 ]; then
        log "upgrade: preflight/backup failed (rc=${rc}); nothing was upgraded"
        exit "${rc}"
    fi

    if [ -n "${CONTROLLER_IMAGE}" ]; then
        local marker="${AUTO_RUN_DIR}/controller-step.json" skip_controller=0 m_img="" m_st=""
        if [ -f "${marker}" ] && [ "${AUTO_FORCE_CONTROLLER}" != "1" ]; then
            m_img="$(migrate_state_str "${marker}" image)"
            m_st="$(migrate_state_str "${marker}" status)"
            if [ "${m_st}" = "done" ] && [ "${m_img}" = "${CONTROLLER_IMAGE}" ]; then
                skip_controller=1
            fi
        fi
        if [ "${skip_controller}" = "1" ]; then
            log "upgrade: step 2/3 controller already recorded as done for ${CONTROLLER_IMAGE}; skipping"
        else
            log "upgrade: step 2/3 controller -> ${CONTROLLER_IMAGE} (old container retained for rollback)"
            local -a cargs=(controller --yes --controller-image "${CONTROLLER_IMAGE}" --backup-dir "${AUTO_BACKUP_DIR}" \
                --state-file "${AUTO_RUN_DIR}/controller-state.json" --log-file "${AUTO_RUN_DIR}/controller.log" \
                --controller-name "${CONTROLLER_NAME}" --timeout "${TIMEOUT}")
            if [ "${ENV_FROM_CONTAINER}" = "1" ]; then
                cargs+=(--env-from-container)
            elif [ "${ENV_FILE_EXPLICIT}" = "1" ] || [ -n "${AGENTTEAMS_ENV_FILE:-}" ]; then
                cargs+=(--env-file "${ENV_FILE}")
            else
                cargs+=(--env-file "${AUTO_BACKUP_DIR}/controller.env")
            fi
            [ "${ALLOW_ENV_DRIFT}" = "1" ] && cargs+=(--allow-env-drift)
            [ "${KEEP_FAILED}" = "1" ] && cargs+=(--keep-failed)
            [ "${ALLOW_GATEWAY_DOWN}" = "1" ] && cargs+=(--allow-gateway-down)
            [ -n "${HIGRESS_BACKFILL_DIR}" ] && cargs+=(--higress-backfill-dir "${HIGRESS_BACKFILL_DIR}")
            bash "${self}" "${cargs[@]}"
            rc=$?
            if [ "${rc}" -ne 0 ]; then
                printf '{"step":"controller","status":"failed","image":"%s","updated_at":"%s"}\n' \
                    "$(json_escape "${CONTROLLER_IMAGE}")" "$(auto_now)" > "${marker}" 2>/dev/null || true
                log "upgrade: controller step failed (rc=${rc}); the controller step rolled back the old container; migration was not started"
                exit "${rc}"
            fi
            printf '{"step":"controller","status":"done","image":"%s","updated_at":"%s"}\n' \
                "$(json_escape "${CONTROLLER_IMAGE}")" "$(auto_now)" > "${marker}" 2>/dev/null || true
            chmod 600 "${marker}" 2>/dev/null || true
        fi
    else
        log "upgrade: step 2/3 skipped (no --controller-image; migration only)"
    fi

    log "upgrade: step 3/3 migrate-auto (detect -> export -> import -> corpus -> room/ACL -> cutover -> verify)"
    bash "${self}" "${chain[@]}" --apply --yes --maintenance-ack
    exit $?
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
        --env-file) ENV_FILE="$2"; ENV_FILE_EXPLICIT=1; shift 2 ;;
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
            case "${COMMAND}" in
                migrate) MIGRATE_APPLY=1 ;;
                migrate-auto) AUTO_APPLY=1 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac
            shift ;;
        --service-container)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_SERVICE_CONTAINER="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --report-dir)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_REPORT_DIR="$2"; shift 2 ;;
        --owner-map)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_OWNER_MAP="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --exclude-projects)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_EXCLUDE_PROJECTS="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --skip-rooms)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_SKIP_ROOMS=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --create-rooms)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_CREATE_ROOMS=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --accept-needs-owner)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_ACCEPT_NEEDS_OWNER=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --allow-cutover)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_ALLOW_CUTOVER=1; shift ;;
        --maintenance-ack)
            case "${COMMAND}" in
                migrate|migrate-auto|upgrade)
                    MIGRATE_MAINTENANCE_ACK=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --backup-ack)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_BACKUP_ACK=1; shift ;;
        --backup-path)
            [ "${COMMAND}" = "migrate" ] || die "unknown option: $1" "${EXIT_USAGE}"
            MIGRATE_BACKUP_PATH="$2"; shift 2 ;;
        --run-dir)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_RUN_DIR="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --stop-after)
            case "${COMMAND}" in
                migrate-auto) AUTO_STOP_AFTER="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --corpus-dir)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_CORPUS_DIR="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --skip-corpus)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_SKIP_CORPUS=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --reconcile-import)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_RECONCILE_IMPORT=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --allow-unmigrated-loops)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_ALLOW_UNMIGRATED_LOOPS=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --kine)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_KINE_TARGET="$2"; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --kine=*)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_KINE_TARGET="${1#*=}"; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --db-container)
            case "${COMMAND}" in
                migrate-auto|upgrade)
                    AUTO_DB_CONTAINER="$2"; AUTO_DB_CONTAINER_EXPLICIT=1; shift 2 ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --allow-no-db-dump)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_ALLOW_NO_DB_DUMP=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --allow-missing-kine-counts)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_ALLOW_MISSING_KINE_COUNTS=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --apply-cutover)
            case "${COMMAND}" in
                migrate-auto|upgrade) AUTO_APPLY_CUTOVER=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        --force-controller)
            case "${COMMAND}" in
                upgrade) AUTO_FORCE_CONTROLLER=1; shift ;;
                *) die "unknown option: $1" "${EXIT_USAGE}" ;;
            esac ;;
        -h|--help)
            case "${COMMAND}" in
                migrate) usage_migrate ;;
                migrate-auto) usage_migrate_auto ;;
                upgrade) usage_upgrade ;;
                *) usage ;;
            esac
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
    migrate-auto) cmd_migrate_auto ;;
    upgrade) cmd_upgrade ;;
    help|-h|--help) usage ;;
    *) usage; exit "${EXIT_USAGE}" ;;
esac
