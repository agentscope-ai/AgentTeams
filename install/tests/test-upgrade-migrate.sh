#!/usr/bin/env bash
# ============================================================================
# test-upgrade-migrate.sh — regression suite for install/agentteams-upgrade.sh
# migrate mode.
#
# Pure bash + coreutils (python3 only to validate generated JSON). A stub
# `docker` answers inspect exec cp info; it never touches a real engine.
# ============================================================================
set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
UPGRADE="${REPO_ROOT}/install/agentteams-upgrade.sh"

if [ ! -f "${UPGRADE}" ]; then
    echo "FAIL setup: ${UPGRADE} not found"
    exit 1
fi

TMP="$(mktemp -d)"
cleanup() {
    rm -rf "${TMP}"
}
trap cleanup EXIT

BIN="${TMP}/bin"
mkdir -p "${BIN}" "${TMP}/home" "${TMP}/backup"
export HOME="${TMP}/home"
export TMP
REC="${TMP}/rec"
export REC
export STUB_ROOT="${TMP}/containers"
export STUB_SCENARIO="ok"
mkdir -p "${STUB_ROOT}"

cat > "${BIN}/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${REC}"
scenario="${STUB_SCENARIO:-ok}"
service_name="${STUB_SERVICE_NAME:-agentteams-service}"
controller_name="${STUB_CONTROLLER_NAME:-agentteams-controller}"
case "${scenario}" in
    custom_service) service_name="migrate-svc" ;;
    custom_controller) controller_name="migrate-ctrl" ;;
esac

emit_env() {
    key="$1"
    val="$2"
    case "${scenario}" in
        missing_work)
            [ "${key}" = "AGENTTEAMS_SERVICE_WORK_DSN" ] && return 0
            ;;
        missing_matrix)
            case "${key}" in
                AGENTTEAMS_MATRIX_URL|AGENTTEAMS_MATRIX_ADMIN_TOKEN) return 0 ;;
            esac
            ;;
    esac
    printf '%s=%s\n' "${key}" "${val}"
}

case "$1" in
    info)
        exit 0
        ;;
    inspect)
        shift
        fmt=""
        name=""
        while [ $# -gt 0 ]; do
            case "$1" in
                --format) fmt="$2"; shift 2 ;;
                *) name="$1"; shift ;;
            esac
        done
        kind="service"
        [ "${name}" = "${controller_name}" ] && kind="controller"
        if [ -z "${fmt}" ]; then
            case "${scenario}:${kind}" in
                missing_service:service) exit 1 ;;
                missing_controller:controller) exit 1 ;;
                *) exit 0 ;;
            esac
        fi
        case "${fmt}" in
            *State.Running*)
                if [ "${kind}" = "service" ]; then
                    [ "${scenario}" = "stopped_service" ] && echo false || echo true
                else
                    [ "${scenario}" = "stopped_controller" ] && echo false || echo true
                fi
                ;;
            *Config.Image*)
                if [ "${kind}" = "service" ]; then echo "example/service:migration"; else echo "example/controller:old"; fi
                ;;
            *{{.Image}}*)
                if [ "${kind}" = "service" ]; then echo "sha256:serviceid"; else echo "sha256:controllerid"; fi
                ;;
            *Config.Env*)
                if [ "${kind}" = "service" ]; then
                    emit_env AGENTTEAMS_SERVICE_WORK_DSN "super-secret-work-dsn"
                    emit_env AGENTTEAMS_SERVICE_RES_DSN "super-secret-res-dsn"
                    emit_env AGENTTEAMS_SERVICE_OPS_DSN "super-secret-ops-dsn"
                    emit_env AGENTTEAMS_MATRIX_URL "http://matrix.example"
                    emit_env AGENTTEAMS_MATRIX_ADMIN_TOKEN "super-secret-matrix-token"
                    ctrl_url="http://${controller_name}:8090"
                    [ "${scenario}" = "rel_mismatch" ] && ctrl_url="http://wrong-controller:8090"
                    emit_env AGENTTEAMS_SERVICE_CONTROLLER_URL "${ctrl_url}"
                else
                    svc_url="http://${service_name}:8080"
                    [ "${scenario}" = "rel_mismatch2" ] && svc_url="http://wrong-service:8080"
                    emit_env AGENTTEAMS_SERVICE_URL "${svc_url}"
                    cutover="0"
                    [ "${scenario}" = "cutover" ] && cutover="1"
                    emit_env AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER "${cutover}"
                fi
                ;;
        esac
        exit 0
        ;;
    exec)
        shift
        stdin_payload=""
        if [ "$1" = "-i" ]; then
            stdin_payload="$(cat)"
            shift
        fi
        container="$1"
        shift
        if [ "$1" = "test" ] && [ "$2" = "-x" ]; then
            bin="${3##*/}"
            case "${scenario}:${bin}" in
                missing_acl:project-acl-migrate) exit 1 ;;
                missing_room:project-room-migrate) exit 1 ;;
            esac
            case "${bin}" in
                project-room-migrate|project-acl-migrate|legacy-corpus-merge|agentteams-import) exit 0 ;;
                *) exit 1 ;;
            esac
        fi
        if [ "$1" = "rm" ]; then
            exit 0
        fi
        bin="$1"
        shift
        report=""
        prev=""
        for arg in "$@"; do
            if [ "${prev}" = "-report" ]; then report="${arg}"; fi
            prev="${arg}"
        done
        if [ "${bin}" = "project-acl-migrate" ] && [ "${scenario}" = "owner_map_required" ]; then
            found=0
            prev=""
            for arg in "$@"; do
                if [ "${prev}" = "-owner-map" ] && [ "${arg}" = "/proc/self/fd/0" ]; then found=1; fi
                prev="${arg}"
            done
            [ "${found}" = "1" ] || exit 2
            printf '%s' "${stdin_payload}" | grep -q '"p1"' || exit 2
        fi
        case "${report}" in
            *room-dryrun.json) phase="room-dryrun" ;;
            *room-apply.json) phase="room-apply" ;;
            *acl-dryrun.json) phase="acl-dryrun" ;;
            *acl-apply.json) phase="acl-apply" ;;
            *) exit 2 ;;
        esac
        case "${scenario}:${phase}" in
            room_dryrun_fail:room-dryrun) exit 1 ;;
            room_apply_fail:room-apply) exit 1 ;;
            acl_dryrun_fail:acl-dryrun) exit 1 ;;
            acl_apply_fail:acl-apply) exit 1 ;;
        esac
        mkdir -p "$(dirname "${STUB_ROOT}${report}")"
        if [ "${bin}" = "project-room-migrate" ]; then
            dry="true"
            [ "${phase}" = "room-apply" ] && dry="false"
            created=0
            if [ "${phase}" = "room-apply" ]; then
                case "${scenario}" in
                    create_rooms|unexpected_create) created=2 ;;
                esac
            fi
            cat > "${STUB_ROOT}${report}" <<JSON
{"generated_at":"2026-12-15T00:00:00Z","dry_run":${dry},"projects":2,"tasks":3,"matrix_rooms":4,"bindings":1,"orphan_tasks":0,"created_rooms":${created},"actions":[{"action":"bind","entity":"project","entity_id":"p1"}],"room_kinds":{"project_room":1}}
JSON
        else
            dry="true"
            [ "${phase}" = "acl-apply" ] && dry="false"
            needs_owner=0
            needs_team=0
            case "${scenario}" in
                needs_owner) needs_owner=2 ;;
                needs_team) needs_team=1 ;;
            esac
            cat > "${STUB_ROOT}${report}" <<JSON
{"generated_at":"2026-12-15T00:00:00Z","dry_run":${dry},"projects":2,"excluded":0,"owner_inserted":2,"team_inserted":1,"already_owner":0,"already_team":0,"needs_owner":${needs_owner},"needs_team":${needs_team},"existing_member_conflicts":0,"actions":[{"action":"owner.insert","project_uid":"p1"}],"needs_owner_projects":[],"excluded_projects":[],"unmatched_exclusions":[]}
JSON
        fi
        exit 0
        ;;
    cp)
        shift
        src="$1"
        dst="$2"
        case "${src}" in
            *:*)
                cpath="${src#*:}"
                [ -f "${STUB_ROOT}${cpath}" ] || exit 1
                mkdir -p "$(dirname "${dst}")"
                cp "${STUB_ROOT}${cpath}" "${dst}" || exit 1
                ;;
            *)
                cpath="${dst#*:}"
                mkdir -p "$(dirname "${STUB_ROOT}${cpath}")"
                cp "${src}" "${STUB_ROOT}${cpath}" || exit 1
                ;;
        esac
        exit 0
        ;;
    ps)
        printf '%s\n%s\n' "${service_name}" "${controller_name}"
        exit 0
        ;;
    stop|start|restart|rename|rm|run|create)
        echo "UNEXPECTED docker $*" >> "${REC}.unexpected"
        exit 1
        ;;
    *)
        exit 0
        ;;
esac
STUB
chmod +x "${BIN}/docker"
export PATH="${BIN}:${PATH}"

RC=0
OUT="${TMP}/out"

run_case() {
    local scenario="$1"
    shift
    : > "${REC}"
    rm -f "${REC}.unexpected"
    STUB_SCENARIO="${scenario}" bash "${UPGRADE}" migrate "$@" > "${OUT}" 2>&1
    RC=$?
}

fail() {
    echo "FAIL $1"
    echo "--- output ---"
    cat "${OUT}" 2>/dev/null || true
    exit 1
}

assert_eq() {
    if [ "$1" != "$2" ]; then
        echo "FAIL $3: expected [$2], got [$1]"
        echo "--- output ---"
        cat "${OUT}"
        exit 1
    fi
}

assert_contains() {
    if ! grep -q -- "$1" "$2"; then
        echo "FAIL $3: [$1] not found in $2"
        echo "--- output ---"
        cat "${OUT}"
        exit 1
    fi
}

assert_contains_fixed() {
    if ! grep -qF -- "$1" "$2"; then
        echo "FAIL $3: [$1] not found in $2"
        echo "--- output ---"
        cat "${OUT}"
        exit 1
    fi
}

assert_not_contains() {
    if grep -q -- "$1" "$2"; then
        echo "FAIL $3: [$1] unexpectedly found in $2"
        echo "--- output ---"
        cat "${OUT}"
        exit 1
    fi
}

assert_not_contains_fixed() {
    if grep -qF -- "$1" "$2"; then
        echo "FAIL $3: [$1] unexpectedly found in $2"
        echo "--- output ---"
        cat "${OUT}"
        exit 1
    fi
}

assert_json() {
    if ! python3 -m json.tool "$1" >/dev/null 2>&1; then
        echo "FAIL $2: invalid JSON in $1"
        cat "$1"
        exit 1
    fi
}

assert_no_secret() {
    if grep -RF -- "$1" "$2" >/dev/null 2>&1; then
        echo "FAIL $3: secret [$1] leaked into $2"
        exit 1
    fi
}

assert_clean_docker() {
    if [ -f "${REC}.unexpected" ]; then
        echo "FAIL $1: unexpected docker command"
        cat "${REC}.unexpected"
        exit 1
    fi
}

ORDER_LINE=0
next_line() {
    local line
    line="$(grep -nF -- "$1" "${REC}" | head -n 1 | cut -d: -f1)"
    [ -n "${line}" ] || { echo "FAIL order: missing [$1]"; cat "${REC}"; exit 1; }
    if [ "${line}" -le "${ORDER_LINE}" ]; then
        echo "FAIL order: [$1] is out of order"
        cat "${REC}"
        exit 1
    fi
    ORDER_LINE="${line}"
}

OWNER_MAP="${TMP}/owner-map.json"
printf '{"p1":"alice"}\n' > "${OWNER_MAP}"
BACKUP="${TMP}/backup"

# 1. dedicated migrate help
STUB_SCENARIO=ok bash "${UPGRADE}" migrate --help > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "0" "migrate help rc"
assert_contains 'Explicit legacy 1.2.8' "${OUT}" "migrate help header"
assert_contains '--service-container' "${OUT}" "migrate help service container"
assert_contains '--accept-needs-owner' "${OUT}" "migrate help accept needs owner"
assert_contains 'NOT run legacy-corpus-merge' "${OUT}" "migrate help corpus boundary"

# 2. apply must be explicitly confirmed and acknowledged
run_case ok --apply --report-dir "${TMP}/val1"
assert_eq "${RC}" "2" "apply without yes rc"
assert_contains 'requires explicit --yes' "${OUT}" "apply without yes message"
assert_eq "$([ -e "${TMP}/val1/state.json" ] && echo exists || echo absent)" "absent" "apply validation leaves no state"

run_case ok --apply --yes --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/val2"
assert_eq "${RC}" "2" "apply without maintenance ack rc"
assert_contains '--maintenance-ack' "${OUT}" "apply maintenance ack message"

run_case ok --apply --yes --maintenance-ack --backup-ack --backup-path "${TMP}/does-not-exist" --report-dir "${TMP}/val3"
assert_eq "${RC}" "2" "apply bad backup path rc"
assert_contains 'not an existing directory' "${OUT}" "apply bad backup path message"

run_case ok --apply --dry-run --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/val4"
assert_eq "${RC}" "2" "apply+dry-run rc"
assert_contains 'mutually exclusive' "${OUT}" "apply+dry-run message"

run_case ok --skip-rooms --create-rooms --report-dir "${TMP}/val5"
assert_eq "${RC}" "2" "skip-rooms+create-rooms rc"
assert_contains 'cannot be combined' "${OUT}" "skip-rooms+create-rooms message"

run_case ok --owner-map "${TMP}/missing-owner-map.json" --report-dir "${TMP}/val6"
assert_eq "${RC}" "2" "missing owner map rc"
assert_contains 'owner-map file not found' "${OUT}" "missing owner map message"

# normal commands still reject migration-only flags
: > "${REC}"
STUB_SCENARIO=ok bash "${UPGRADE}" preflight --apply > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "preflight --apply remains unknown"
assert_contains 'unknown option' "${OUT}" "preflight --apply message"

# 3. cutover gate fails closed; explicit emergency override is recorded
run_case cutover --report-dir "${TMP}/cut1"
assert_eq "${RC}" "3" "cutover gate rc"
assert_contains 'refusing migration while AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER is enabled' "${OUT}" "cutover gate message"
assert_contains '"status": "blocked"' "${TMP}/cut1/state.json" "cutover gate state blocked"
assert_contains '"cutover_enabled": true' "${TMP}/cut1/state.json" "cutover gate state value"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "cutover gate no room tool"
assert_clean_docker "cutover gate"

run_case cutover --allow-cutover --report-dir "${TMP}/cut2"
assert_eq "${RC}" "0" "cutover allow rc"
assert_contains 'continuing because --allow-cutover' "${OUT}" "cutover allow warning"
assert_contains '"allow_cutover": true' "${TMP}/cut2/state.json" "cutover allow recorded"
assert_contains '"cutover_enabled": true' "${TMP}/cut2/state.json" "cutover allow cutover recorded"
assert_clean_docker "cutover allow"

# 4. default mode is read-only preflight + dry-run with hashes and no secret leak
DRY="${TMP}/dry1"
run_case ok --report-dir "${DRY}"
assert_eq "${RC}" "0" "dry-run rc"
assert_contains 'migration complete' "${OUT}" "dry-run complete"
for f in preflight.json room-dryrun.json acl-dryrun.json state.json; do
    [ -s "${DRY}/${f}" ] || fail "dry-run missing ${f}"
    assert_json "${DRY}/${f}" "dry-run ${f}"
done
[ ! -e "${DRY}/room-apply.json" ] || fail "dry-run wrote room-apply.json"
[ ! -e "${DRY}/acl-apply.json" ] || fail "dry-run wrote acl-apply.json"
assert_contains '"mode": "dry-run"' "${DRY}/state.json" "dry-run state mode"
assert_contains '"status": "done"' "${DRY}/state.json" "dry-run state done"
assert_contains '"room_dryrun": {"status": "done"' "${DRY}/state.json" "dry-run room phase"
assert_contains '"room_apply": {"status": "skipped"' "${DRY}/state.json" "dry-run room apply skipped"
assert_contains '"acl_dryrun": {"status": "done"' "${DRY}/state.json" "dry-run acl phase"
assert_contains '"acl_apply": {"status": "skipped"' "${DRY}/state.json" "dry-run acl apply skipped"
assert_contains '"dryrun_projects": 2' "${DRY}/state.json" "dry-run room project summary"
assert_contains '"dryrun_needs_owner": 0' "${DRY}/state.json" "dry-run ACL owner summary"
assert_contains '"dryrun_needs_team": 0' "${DRY}/state.json" "dry-run ACL team summary"
assert_contains 'exec agentteams-service project-room-migrate -report' "${REC}" "dry-run room invocation"
assert_contains 'exec agentteams-service project-acl-migrate -report' "${REC}" "dry-run acl invocation"
assert_not_contains 'project-room-migrate -apply' "${REC}" "dry-run no room apply"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "dry-run no acl apply"
assert_clean_docker "dry-run"

room_sha="$(sha256sum "${DRY}/room-dryrun.json" | awk '{print $1}')"
acl_sha="$(sha256sum "${DRY}/acl-dryrun.json" | awk '{print $1}')"
assert_contains "\"sha256\": \"${room_sha}\"" "${DRY}/state.json" "room report hash recorded"
assert_contains "\"sha256\": \"${acl_sha}\"" "${DRY}/state.json" "acl report hash recorded"

for secret in super-secret-work-dsn super-secret-res-dsn super-secret-ops-dsn super-secret-matrix-token; do
    assert_not_contains_fixed "${secret}" "${OUT}" "dry-run secret stdout"
    assert_no_secret "${secret}" "${DRY}" "dry-run secret report"
done

# 5. --skip-rooms does not require Matrix env and does not invoke the room tool
SKIP="${TMP}/skip"
run_case missing_matrix --skip-rooms --report-dir "${SKIP}"
assert_eq "${RC}" "0" "skip-rooms missing matrix rc"
assert_contains '"skip_rooms": true' "${SKIP}/state.json" "skip-rooms recorded"
assert_contains '"room_dryrun": {"status": "skipped"' "${SKIP}/state.json" "skip-rooms room dryrun skipped"
assert_contains '"room_apply": {"status": "skipped"' "${SKIP}/state.json" "skip-rooms room apply skipped"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "skip-rooms no room tool"
assert_contains 'exec agentteams-service project-acl-migrate' "${REC}" "skip-rooms ACL still runs"
assert_clean_docker "skip-rooms"

# missing Matrix env without --skip-rooms fails closed
run_case missing_matrix --report-dir "${TMP}/nomx"
assert_eq "${RC}" "3" "missing matrix rc"
assert_contains 'AGENTTEAMS_MATRIX_URL' "${OUT}" "missing matrix message"
assert_contains '"status": "failed"' "${TMP}/nomx/state.json" "missing matrix state"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "missing matrix no room tool"

# 6. preflight checks: binaries, service state, relationship, env
run_case missing_acl --report-dir "${TMP}/bin"
assert_eq "${RC}" "3" "missing acl binary rc"
assert_contains 'missing /usr/local/bin/project-acl-migrate' "${OUT}" "missing acl binary message"
assert_contains '"status": "failed"' "${TMP}/bin/state.json" "missing acl state"
assert_not_contains 'exec agentteams-service project-room-migrate -report' "${REC}" "missing acl no tool run"

run_case stopped_service --report-dir "${TMP}/stopped"
assert_eq "${RC}" "3" "stopped service rc"
assert_contains 'service container is not running' "${OUT}" "stopped service message"
assert_contains '"status": "failed"' "${TMP}/stopped/state.json" "stopped service state"

run_case rel_mismatch --report-dir "${TMP}/rel1"
assert_eq "${RC}" "3" "relationship mismatch rc"
assert_contains 'relationship mismatch' "${OUT}" "relationship mismatch message"
assert_contains '"status": "failed"' "${TMP}/rel1/state.json" "relationship mismatch state"

run_case missing_work --report-dir "${TMP}/nowork"
assert_eq "${RC}" "3" "missing work dsn rc"
assert_contains 'AGENTTEAMS_SERVICE_WORK_DSN' "${OUT}" "missing work dsn message"
assert_contains '"status": "failed"' "${TMP}/nowork/state.json" "missing work dsn state"

# 7. tool failures stop the sequence and record the phase
run_case room_dryrun_fail --report-dir "${TMP}/failroom"
assert_eq "${RC}" "3" "room dry-run tool failure rc"
assert_contains 'project-room-migrate dry-run failed' "${OUT}" "room dry-run tool failure message"
assert_contains '"status": "failed"' "${TMP}/failroom/state.json" "room dry-run failure state"
assert_contains '"phase": "room_dryrun"' "${TMP}/failroom/state.json" "room dry-run failure phase"
assert_not_contains 'exec agentteams-service project-acl-migrate' "${REC}" "room dry-run failure stops acl"

run_case acl_dryrun_fail --report-dir "${TMP}/failacl"
assert_eq "${RC}" "3" "acl dry-run tool failure rc"
assert_contains 'project-acl-migrate dry-run failed' "${OUT}" "acl dry-run tool failure message"
assert_contains '"status": "failed"' "${TMP}/failacl/state.json" "acl dry-run failure state"
assert_contains '"phase": "acl_dryrun"' "${TMP}/failacl/state.json" "acl dry-run failure phase"

run_case room_apply_fail --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/failroomapply"
assert_eq "${RC}" "3" "room apply tool failure rc"
assert_contains '"status": "failed"' "${TMP}/failroomapply/state.json" "room apply failure state"
assert_contains '"phase": "room_apply"' "${TMP}/failroomapply/state.json" "room apply failure phase"
assert_not_contains 'exec agentteams-service project-acl-migrate' "${REC}" "room apply failure stops acl"

# 8. apply runs room dry/apply then ACL dry/apply (no implicit create-rooms)
APPLY="${TMP}/apply1"
run_case ok --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${APPLY}"
assert_eq "${RC}" "0" "apply rc"
assert_contains 'migration complete' "${OUT}" "apply complete"
for f in preflight.json room-dryrun.json room-apply.json acl-dryrun.json acl-apply.json state.json; do
    [ -s "${APPLY}/${f}" ] || fail "apply missing ${f}"
    assert_json "${APPLY}/${f}" "apply ${f}"
done
assert_contains '"mode": "apply"' "${APPLY}/state.json" "apply state mode"
assert_contains '"status": "done"' "${APPLY}/state.json" "apply state done"
assert_contains '"room_apply": {"status": "done"' "${APPLY}/state.json" "apply room phase"
assert_contains '"acl_apply": {"status": "done"' "${APPLY}/state.json" "apply acl phase"
assert_contains '"maintenance_ack": true' "${APPLY}/state.json" "apply maintenance ack recorded"
assert_contains '"backup_ack": true' "${APPLY}/state.json" "apply backup ack recorded"
assert_contains "\"backup_path\": \"${BACKUP}\"" "${APPLY}/state.json" "apply backup path recorded"
assert_not_contains '-create-rooms' "${REC}" "apply default no create-rooms"
assert_not_contains 'project-room-migrate -apply -create-rooms' "${REC}" "apply default no create-rooms arg"
ORDER_LINE=0
next_line 'exec agentteams-service project-room-migrate -report'
next_line 'exec agentteams-service project-room-migrate -apply -report'
next_line 'exec agentteams-service project-acl-migrate -report'
next_line 'exec agentteams-service project-acl-migrate -apply -report'
assert_clean_docker "apply"

# 9. ACL gate: needs_team blocks before ACL apply (room apply already ran)
run_case needs_team --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/teamgate"
assert_eq "${RC}" "3" "needs_team gate rc"
assert_contains 'ACL gate: needs_team=1' "${OUT}" "needs_team gate message"
assert_contains '"status": "blocked"' "${TMP}/teamgate/state.json" "needs_team gate blocked state"
assert_contains '"phase": "acl_gate"' "${TMP}/teamgate/state.json" "needs_team gate phase"
assert_contains '"room_apply": {"status": "done"' "${TMP}/teamgate/state.json" "needs_team room apply done"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "needs_team blocks acl apply"
[ ! -e "${TMP}/teamgate/acl-apply.json" ] || fail "needs_team wrote acl-apply.json"

# 10. ACL gate: needs_owner requires an explicit decision
run_case needs_owner --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/ownergate"
assert_eq "${RC}" "3" "needs_owner gate rc"
assert_contains 'ACL gate: needs_owner=2' "${OUT}" "needs_owner gate message"
assert_contains '"status": "blocked"' "${TMP}/ownergate/state.json" "needs_owner gate blocked state"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "needs_owner blocks acl apply"

run_case needs_owner --accept-needs-owner --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/owneraccept"
assert_eq "${RC}" "0" "needs_owner accepted rc"
assert_contains 'continuing with needs_owner=2 because --accept-needs-owner' "${OUT}" "needs_owner accept warning"
assert_contains '"accept_needs_owner": true' "${TMP}/owneraccept/state.json" "needs_owner accept recorded"
assert_contains '"acl_apply": {"status": "done"' "${TMP}/owneraccept/state.json" "needs_owner accepted apply done"
assert_contains '"apply_needs_owner": 2' "${TMP}/owneraccept/state.json" "needs_owner apply summary"
assert_contains 'exec agentteams-service project-acl-migrate -apply -report' "${REC}" "needs_owner accepted acl apply ran"

# 11. --create-rooms is explicit; accidental creation is blocked
run_case create_rooms --create-rooms --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/create"
assert_eq "${RC}" "0" "create-rooms rc"
assert_contains 'project-room-migrate -apply -create-rooms' "${REC}" "create-rooms passed to apply"
assert_contains '"create_rooms": true' "${TMP}/create/state.json" "create-rooms state"
assert_contains '"apply_created_rooms": 2' "${TMP}/create/state.json" "create-rooms recorded count"

run_case unexpected_create --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${TMP}/unexpectedcreate"
assert_eq "${RC}" "3" "unexpected create rc"
assert_contains 'without an explicit --create-rooms' "${OUT}" "unexpected create message"
assert_contains '"status": "blocked"' "${TMP}/unexpectedcreate/state.json" "unexpected create state"
assert_contains '"phase": "room_apply"' "${TMP}/unexpectedcreate/state.json" "unexpected create phase"
assert_not_contains 'exec agentteams-service project-acl-migrate' "${REC}" "unexpected create stops acl"

# 12. owner map/exclude are copied and forwarded without exposing contents
OWNERDIR="${TMP}/ownermap"
run_case owner_map_required --owner-map "${OWNER_MAP}" --exclude-projects 'p1,p2' --report-dir "${OWNERDIR}"
assert_eq "${RC}" "0" "owner map rc"
assert_contains 'exec -i agentteams-service project-acl-migrate -owner-map /proc/self/fd/0' "${REC}" "owner map streamed on stdin"
assert_contains '-exclude-projects p1,p2' "${REC}" "exclude projects forwarded"
assert_contains "\"owner_map\": \"${OWNER_MAP}\"" "${OWNERDIR}/state.json" "owner map state path"
assert_contains '"exclude_projects": "p1,p2"' "${OWNERDIR}/state.json" "exclude projects state"
assert_no_secret '"p1":"alice"' "${OWNERDIR}" "owner map not copied to host reports"

# 13. rerun/state: same inputs may resume; changed inputs need a new dir;
# an apply run rejects a later dry-run in the same dir
RERUN="${TMP}/rerun"
run_case ok --report-dir "${RERUN}"
assert_eq "${RC}" "0" "rerun first dry-run rc"
assert_contains '"attempt": 1' "${RERUN}/state.json" "rerun first attempt"

run_case ok --report-dir "${RERUN}"
assert_eq "${RC}" "0" "rerun second dry-run rc"
assert_contains '"attempt": 2' "${RERUN}/state.json" "rerun second attempt"
assert_contains 'migration complete' "${OUT}" "rerun second complete"

run_case ok --skip-rooms --report-dir "${RERUN}"
assert_eq "${RC}" "3" "rerun changed input rc"
assert_contains 'migration inputs changed' "${OUT}" "rerun changed input message"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "rerun changed input no tool"
assert_contains '"attempt": 2' "${RERUN}/state.json" "rerun changed input keeps old state"

run_case ok --apply --yes --maintenance-ack --backup-ack --backup-path "${BACKUP}" --report-dir "${RERUN}"
assert_eq "${RC}" "0" "apply after dry-run rc"
assert_contains '"attempt": 3' "${RERUN}/state.json" "apply after dry-run attempt"
assert_contains '"mode": "apply"' "${RERUN}/state.json" "apply after dry-run mode"

run_case ok --report-dir "${RERUN}"
assert_eq "${RC}" "3" "dry-run after apply rc"
assert_contains 'already contains an apply run' "${OUT}" "dry-run after apply message"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "dry-run after apply no tool"

# 14. --json prints the final state JSON to stdout and logs to stderr
JSONDIR="${TMP}/json"
STUB_SCENARIO=ok bash "${UPGRADE}" migrate --json --skip-rooms --report-dir "${JSONDIR}" > "${TMP}/json.out" 2> "${TMP}/json.err"
RC=$?
assert_eq "${RC}" "0" "json rc"
first="$(head -c 1 "${TMP}/json.out")"
assert_eq "${first}" "{" "json stdout starts with object"
assert_json "${TMP}/json.out" "json stdout"
assert_contains '"status": "done"' "${TMP}/json.out" "json stdout state"
assert_contains 'migration complete' "${TMP}/json.err" "json logs on stderr"

# 15. AGENTTEAMS_CONTAINER_CMD override is honored for migrate
USED="${TMP}/override-used"
cat > "${BIN}/mydocker" <<EOF
#!/usr/bin/env bash
echo used >> "${USED}"
exec "${BIN}/docker" "\$@"
EOF
chmod +x "${BIN}/mydocker"
: > "${REC}"
AGENTTEAMS_CONTAINER_CMD=mydocker STUB_SCENARIO=ok bash "${UPGRADE}" migrate --skip-rooms --report-dir "${TMP}/override" > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "0" "container cmd override rc"
[ -s "${USED}" ] || fail "AGENTTEAMS_CONTAINER_CMD was not used"

# 16. custom service/controller container names are accepted and verified
run_case custom_service --service-container migrate-svc --skip-rooms --report-dir "${TMP}/svcname"
assert_eq "${RC}" "0" "custom service container rc"
assert_contains '"service_container": "migrate-svc"' "${TMP}/svcname/state.json" "custom service name recorded"
assert_contains 'exec migrate-svc project-acl-migrate' "${REC}" "custom service container used"

run_case custom_controller --controller-name migrate-ctrl --skip-rooms --report-dir "${TMP}/ctrlnam"
assert_eq "${RC}" "0" "custom controller container rc"
assert_contains '"controller_container": "migrate-ctrl"' "${TMP}/ctrlnam/state.json" "custom controller name recorded"

echo "PASS test-upgrade-migrate ($(grep -c '^run_case ' "${BASH_SOURCE[0]}") scenarios)"
