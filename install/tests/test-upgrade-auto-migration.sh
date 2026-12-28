#!/usr/bin/env bash
# ============================================================================
# test-upgrade-auto-migration.sh — regression suite for the built-in automatic
# migration chain (install/agentteams-upgrade.sh: migrate-auto + upgrade).
#
# Pure bash + coreutils + tar (python3 only to validate generated JSON). A stub
# `docker` answers inspect/exec/cp/image/ps; it never touches a real engine.
# Scenarios drive classification, gates, failure injection and resume.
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
mkdir -p "${BIN}" "${TMP}/home" "${TMP}/containers" "${TMP}/state" "${TMP}/corpus/shared"
printf '{"project_id":"p1"}\n' > "${TMP}/corpus/shared/meta.json"
export HOME="${TMP}/home"
export REC="${TMP}/rec"
export STUB_ROOT="${TMP}/containers"
export STUB_STATE="${TMP}/state"
export STUB_SCENARIO="ok"
OWNER_MAP="${TMP}/owner-map.json"
printf '{"p1":"alice"}\n' > "${OWNER_MAP}"

cat > "${BIN}/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "${REC}"
scenario="${STUB_SCENARIO:-ok}"
root="${STUB_ROOT}"
state="${STUB_STATE}"

ctrl_env() {
    printf 'AGENTTEAMS_SERVICE_URL=http://agentteams-service:18080\n'
    printf 'AGENTTEAMS_INTERNAL_TOKEN=stub-internal-token-xyz\n'
    printf 'AGENTTEAMS_FS_BUCKET=agentteams-storage\n'
    printf 'AGENTTEAMS_FS_ENDPOINT=http://rustfs:9000\n'
    case "${STUB_KINE_ENV:-on}" in
        unset) ;;
        *) printf 'AGENTTEAMS_KINE=%s\n' "${STUB_KINE_ENV:-on}" ;;
    esac
    local f v
    if [ "${STUB_FLAGS:-on}" = "on" ]; then v=true; else v=0; fi
    for f in AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER AGENTTEAMS_SERVICE_HUMAN_WRITE_CUTOVER \
        AGENTTEAMS_SERVICE_WORKER_READ_CUTOVER AGENTTEAMS_SERVICE_WORKER_WRITE_CUTOVER \
        AGENTTEAMS_SERVICE_TEAM_READ_CUTOVER AGENTTEAMS_SERVICE_TEAM_WRITE_CUTOVER \
        AGENTTEAMS_SERVICE_MANAGER_CUTOVER AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER \
        AGENTTEAMS_TASKFORGE_READ_CUTOVER AGENTTEAMS_TASKFORGE_META_CUTOVER \
        AGENTTEAMS_TASKFORGE_RECOVERY_CUTOVER AGENTTEAMS_TASKFORGE_TASK_LIST_CUTOVER; do
        printf '%s=%s\n' "${f}" "${v}"
    done
    if [ "${STUB_MAT:-0}" = "1" ]; then
        printf 'AGENTTEAMS_SERVICE_MODEL_ACCESS_TABLE_CUTOVER=true\n'
    fi
}

svc_env() {
    local dsn="root:@tcp(agentteams-db:2881)/work"
    printf 'AGENTTEAMS_SERVICE_WORK_DSN=%s\n' "${dsn}"
    printf 'AGENTTEAMS_SERVICE_RES_DSN=root:@tcp(agentteams-db:2881)/res\n'
    printf 'AGENTTEAMS_SERVICE_OPS_DSN=root:@tcp(agentteams-db:2881)/ops\n'
    printf 'AGENTTEAMS_SERVICE_CFG_DSN=root:@tcp(agentteams-db:2881)/cfg\n'
    printf 'AGENTTEAMS_SERVICE_MEM_DSN=root:@tcp(agentteams-db:2881)/mem\n'
    printf 'AGENTTEAMS_SERVICE_MFGRAPH_DSN=root:@tcp(agentteams-db:2881)/mfgraph\n'
    printf 'AGENTTEAMS_SERVICE_CONTROLLER_URL=http://agentteams-controller:8090\n'
    printf 'AGENTTEAMS_CONTROLLER_URL=http://agentteams-controller:8090\n'
    printf 'AGENTTEAMS_SERVICE_INTERNAL_TOKEN=stub-internal-token-xyz\n'
    printf 'AGENTTEAMS_SERVICE_ENABLED=true\n'
    if [ "${STUB_MATRIX:-1}" = "1" ]; then
        printf 'AGENTTEAMS_MATRIX_URL=http://matrix.example\n'
        printf 'AGENTTEAMS_MATRIX_ADMIN_TOKEN=stub-matrix-token\n'
    fi
}

emit_db_counts() {
    sql="$1"
    w="${STUB_DB_WORKERS:-0}"; t="${STUB_DB_TEAMS:-0}"; h="${STUB_DB_HUMANS:-0}"
    mg="${STUB_DB_MANAGERS:-0}"; ea="${STUB_DB_EA:-0}"; mat="${STUB_DB_MAT:-0}"
    pj="${STUB_DB_PROJECTS:-0}"; tk="${STUB_DB_TASKS:-0}"
    if [ -f "${state}/import-applied" ] && [ "${STUB_IMPORT_FILL:-0}" = "1" ]; then
        w="${STUB_EXPORT_WORKERS:-0}"; t="${STUB_EXPORT_TEAMS:-0}"; h="${STUB_EXPORT_HUMANS:-0}"
        mg="${STUB_EXPORT_MANAGERS:-0}"; ea="${STUB_EXPORT_EA:-0}"; mat="${STUB_EXPORT_MAT:-0}"
        pj="${STUB_EXPORT_PROJECTS:-2}"; tk="${STUB_EXPORT_TASKS:-3}"
    fi
    for label in humans workers teams managers external_agents model_access_tables projects tasks; do
        printf '%s' "${sql}" | grep -q "'${label}'" || continue
        case "${label}" in
            humans) v="${h}" ;;
            workers) v="${w}" ;;
            teams) v="${t}" ;;
            managers) v="${mg}" ;;
            external_agents) v="${ea}" ;;
            model_access_tables) v="${mat}" ;;
            projects) v="${pj}" ;;
            tasks) v="${tk}" ;;
            *) v=0 ;;
        esac
        printf '%s\t%s\n' "${label}" "${v}"
    done
}

emit_kine_counts() {
    path="$1"
    if printf '%s' "${path}" | grep -q 'at-auto-kine'; then
        w="${STUB_SNAP_WORKERS:-${STUB_KINE_WORKERS:-0}}"; t="${STUB_SNAP_TEAMS:-${STUB_KINE_TEAMS:-0}}"
        h="${STUB_SNAP_HUMANS:-${STUB_KINE_HUMANS:-0}}"; mg="${STUB_SNAP_MANAGERS:-${STUB_KINE_MANAGERS:-0}}"
        l="${STUB_SNAP_LOOPS:-${STUB_KINE_LOOPS:-0}}"; mat="${STUB_SNAP_MAT:-${STUB_KINE_MAT:-0}}"
        ea="${STUB_SNAP_EA:-${STUB_KINE_EA:-0}}"
    else
        w="${STUB_KINE_WORKERS:-0}"; t="${STUB_KINE_TEAMS:-0}"; h="${STUB_KINE_HUMANS:-0}"
        mg="${STUB_KINE_MANAGERS:-0}"; l="${STUB_KINE_LOOPS:-0}"; mat="${STUB_KINE_MAT:-0}"
        ea="${STUB_KINE_EA:-0}"
    fi
    printf '{"workers": %s, "teams": %s, "humans": %s, "managers": %s, "loops": %s, "modelAccessTables": %s, "externalAgents": %s}\n' \
        "${w}" "${t}" "${h}" "${mg}" "${l}" "${mat}" "${ea}"
}

case "$1" in
    info)
        exit 0
        ;;
    image)
        fmt="$4"
        case "${fmt}" in
            *'{{.Id}}'*)
                case "$5" in
                    sha256:*) echo "$5" ;;
                    *) echo "sha256:stubimageid" ;;
                esac
                ;;
            *RepoDigests*) printf 'example/x@sha256:stubdigest\n' ;;
        esac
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
        case "${name}" in
            agentteams-controller|agentteams-service|agentteams-db) ;;
            *) [ -z "${fmt}" ] && exit 1; exit 0 ;;
        esac
        if [ -z "${fmt}" ]; then
            exit 0
        fi
        case "${fmt}" in
            *Config.Env*)
                case "${name}" in
                    agentteams-controller) ctrl_env ;;
                    agentteams-service) svc_env ;;
                    agentteams-db) ;;
                esac
                ;;
            *'{{.Image}}'*)
                case "${name}" in
                    agentteams-controller) echo "sha256:stubctrlimg" ;;
                    agentteams-service) echo "sha256:stubsvcimg" ;;
                    agentteams-db) echo "sha256:stubdbimg" ;;
                esac
                ;;
            *Config.Image*)
                case "${name}" in
                    agentteams-controller) echo "example/controller:old" ;;
                    agentteams-service) echo "example/service:cur" ;;
                    agentteams-db) echo "example/db:cur" ;;
                esac
                ;;
            *State.Running*)
                echo "true"
                ;;
            *State.StartedAt*)
                echo "2026-12-27T00:00:00Z"
                ;;
            *Config.Entrypoint*|*Config.Cmd*|*HostConfig*|*NetworkSettings*|*Mounts*|*PortBindings*)
                echo ""
                ;;
            *)
                echo ""
                ;;
        esac
        exit 0
        ;;
    cp)
        shift
        src="$1"
        dst="$2"
        case "${src}" in
            *:*)
                cpath="${src#*:}"
                case "${cpath}" in
                    */.)
                        cpath="${cpath%/.}"
                        mkdir -p "${dst}"
                        cp -a "${root}${cpath}/." "${dst}/" || exit 1
                        exit 0
                        ;;
                esac
                [ -f "${root}${cpath}" ] || exit 1
                mkdir -p "$(dirname "${dst}")"
                cp "${root}${cpath}" "${dst}" || exit 1
                ;;
            *)
                cpath="${dst#*:}"
                mkdir -p "$(dirname "${root}${cpath}")"
                cp "${src}" "${root}${cpath}" || exit 1
                ;;
        esac
        exit 0
        ;;
    exec)
        shift
        if [ "$1" = "-i" ]; then
            # no stub tool needs the streamed payload; drain it
            cat >/dev/null
            shift
        fi
        if [ "$1" = "-u" ]; then
            shift 2
        fi
        container="$1"
        shift
        cmd="$1"
        shift
        case "${cmd}" in
            test)
                if [ "$1" = "-x" ]; then
                    bin="${2##*/}"
                    case " ${STUB_MISSING_BINS:-} " in
                        *" ${bin} "*) exit 1 ;;
                    esac
                    exit 0
                fi
                if [ "$1" = "-f" ]; then
                    case "$2" in
                        */data/agentteams-controller/agentteams.db)
                            [ "${STUB_KINE_FILE:-1}" = "1" ] && exit 0 || exit 1 ;;
                    esac
                    exit 0
                fi
                exit 0
                ;;
            rm)
                target="${2:-}"
                [ -n "${target}" ] && rm -rf "${root}${target}" 2>/dev/null
                exit 0
                ;;
            python3)
                emit_kine_counts "${2:-}"
                exit 0
                ;;
            curl)
                [ "${STUB_HEALTH_RC:-0}" = "0" ] && exit 0 || exit 1
                ;;
            agt)
                [ "${STUB_HEALTH_RC:-0}" = "0" ] && exit 0 || exit 1
                ;;
            sh)
                shift
                script="$1"
                shift
                [ "${1:-}" = "sh" ] && shift
                case "${script}" in
                    *'command -v mysql'*)
                        [ "${STUB_DB_TOOLS:-1}" = "1" ] && exit 0 || exit 1
                        ;;
                    *'command -v tar'*)
                        exit 0
                        ;;
                    *'command -v curl'*)
                        exit 0
                        ;;
                    *'mkdir -p'*'tar -C'*)
                        dest="$1"
                        mkdir -p "${root}${dest}"
                        exit 0
                        ;;
                    *mysqldump*)
                        echo "-- stub mysqldump"
                        echo "CREATE DATABASE IF NOT EXISTS res;"
                        exit 0
                        ;;
                    *mysql*)
                        sql="$1"
                        case "${sql}" in
                            *information_schema.tables*)
                                if [ "${STUB_DB_TABLES:-full}" = "none" ]; then
                                    :
                                else
                                    printf '%s\n' res.humans res.workers res.teams res.managers \
                                        res.external_agents res.model_access_tables work.projects work.tasks
                                fi
                                ;;
                            *information_schema.schemata*)
                                printf 'res\nwork\nops\ncfg\nmem\nmfgraph\n'
                                ;;
                            *COUNT*)
                                emit_db_counts "${sql}"
                                ;;
                        esac
                        exit 0
                        ;;
                    *agentteams-export*)
                        [ "${STUB_EXPORT_RC:-0}" = "0" ] || exit 1
                        cpath="$2"
                        mkdir -p "${root}${cpath}"
                        printf '{"exportedAt":"2026-12-27T00:00:00Z","namespace":"default","counts":{"workers":%s,"teams":%s,"humans":%s,"managers":%s,"loops":%s,"modelAccessTables":%s,"externalAgents":%s}}\n' \
                            "${STUB_EXPORT_WORKERS:-0}" "${STUB_EXPORT_TEAMS:-0}" "${STUB_EXPORT_HUMANS:-0}" \
                            "${STUB_EXPORT_MANAGERS:-0}" "${STUB_EXPORT_LOOPS:-0}" "${STUB_EXPORT_MAT:-0}" \
                            "${STUB_EXPORT_EA:-0}" > "${root}${cpath}/manifest.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/humans.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/workers.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/teams.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/managers.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/loops.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/model-access-tables.json"
                        printf '{"items":[]}\n' > "${root}${cpath}/external-agents.json"
                        echo "exported workers=0 teams=0"
                        exit 0
                        ;;
                    *)
                        exit 0
                        ;;
                esac
                ;;
            agentteams-kine-backup)
                [ "${STUB_KINE_BACKUP_RC:-0}" = "0" ] || exit 1
                out=""
                prev=""
                for a in "$@"; do
                    [ "${prev}" = "-out" ] && out="$a"
                    prev="$a"
                done
                mkdir -p "$(dirname "${root}${out}")"
                printf 'stub-kine-snapshot\n' > "${root}${out}"
                sha="$(sha256sum "${root}${out}" | awk '{print $1}')"
                printf '{"source":"/data/agentteams-controller/agentteams.db","snapshot":"%s","createdAt":"2026-12-27T00:00:00Z","quickCheck":"ok","tables":2,"kineRows":%s,"sizeBytes":18,"sha256":"%s","sqliteVersion":"3"}\n' \
                    "${out}" "${STUB_KINE_ROWS:-100}" "${sha}" > "${root}${out%.db}.manifest.json"
                echo "snapshot ${out} sha256 ${sha} quick_check ok"
                exit 0
                ;;
            agentteams-import)
                dry=0
                for a in "$@"; do [ "$a" = "-dry-run" ] && dry=1; done
                if [ "${dry}" = "1" ]; then
                    [ "${STUB_IMPORT_DRY_RC:-0}" = "0" ] || exit 1
                    printf 'parsed humans=%s workers=%s teams=%s managers=%s modelAccessTables=%s loops=%s (dry-run)\n' \
                        "${STUB_EXPORT_HUMANS:-0}" "${STUB_EXPORT_WORKERS:-0}" "${STUB_EXPORT_TEAMS:-0}" \
                        "${STUB_EXPORT_MANAGERS:-0}" "${STUB_EXPORT_MAT:-0}" "${STUB_EXPORT_LOOPS:-0}"
                    exit 0
                fi
                if [ "${STUB_IMPORT_APPLY_RC:-0}" != "0" ]; then
                    echo "agentteams-import: stub apply failure"
                    exit "${STUB_IMPORT_APPLY_RC:-1}"
                fi
                printf 'imported humans: created=%s updated=0 unchanged=0 errors=0\n' "${STUB_IMPORT_CREATED_HUMANS:-0}"
                printf 'imported workers: created=%s updated=0 skipped=0 errors=0\n' "${STUB_IMPORT_CREATED_WORKERS:-0}"
                printf 'imported teams: created=%s updated=0 unchanged=0 errors=0\n' "${STUB_IMPORT_CREATED_TEAMS:-0}"
                printf 'imported managers: created=%s updated=0 unchanged=0 errors=0\n' "${STUB_IMPORT_CREATED_MANAGERS:-0}"
                touch "${state}/import-applied"
                exit 0
                ;;
            agentteams-ea-import)
                [ "${STUB_EA_RC:-0}" = "0" ] || exit 1
                apply=0
                report=""
                prev=""
                for a in "$@"; do
                    [ "$a" = "-apply" ] && apply=1
                    [ "${prev}" = "-report" ] && report="$a"
                    prev="$a"
                done
                if [ "${apply}" = "1" ]; then
                    applied=true
                    echo "external agents (applied): total=${STUB_EA_CREATED:-0} created=${STUB_EA_CREATED:-0} updated=0 unchanged=0 errors=0"
                    touch "${state}/ea-applied"
                else
                    applied=false
                    echo "external agents (dry-run): total=${STUB_EA_CREATED:-0} created=${STUB_EA_CREATED:-0} updated=0 unchanged=0 errors=0"
                fi
                if [ -n "${report}" ]; then
                    mkdir -p "$(dirname "${root}${report}")"
                    printf '{"applied":%s,"created":%s,"updated":0,"unchanged":0,"errors":0,"items":[]}\n' \
                        "${applied}" "${STUB_EA_CREATED:-0}" > "${root}${report}"
                fi
                exit 0
                ;;
            agentteams-verify)
                report=""
                prev=""
                for a in "$@"; do
                    [ "${prev}" = "-json-out" ] && report="$a"
                    prev="$a"
                done
                if [ "${STUB_VERIFY_OK:-1}" = "1" ]; then
                    ok=true; diffs=0; rc=0
                else
                    ok=false; diffs="${STUB_VERIFY_DIFFS:-2}"; rc=1
                fi
                if [ -n "${report}" ]; then
                    mkdir -p "$(dirname "${root}${report}")"
                    printf '{"ok":%s,"strict":false,"counts":{},"loops":{"inventory":0},"externalAgents":{"export":0,"db":0},"differences":[],"warnings":[],"summary":{"differences":%s,"warnings":0,"exportItems":0,"dbActiveItems":0}}\n' \
                        "${ok}" "${diffs}" > "${root}${report}"
                fi
                exit "${rc}"
                ;;
            legacy-corpus-merge)
                [ "${STUB_CORPUS_RC:-0}" = "0" ] || exit 1
                report=""
                prev=""
                for a in "$@"; do
                    [ "${prev}" = "-report" ] && report="$a"
                    prev="$a"
                done
                if [ -n "${report}" ]; then
                    mkdir -p "$(dirname "${root}${report}")"
                    printf '{"conflicts":0,"corpus":"/tmp/corpus","failed":%s,"imported":%s,"tasks_inserted":%s,"rooms_bound":%s,"rooms_skipped":0,"room_conflicts":0,"results":[]}\n' \
                        "${STUB_CORPUS_FAILED:-0}" "${STUB_CORPUS_IMPORTED:-2}" "${STUB_CORPUS_TASKS:-3}" "${STUB_CORPUS_ROOMS:-1}" > "${root}${report}"
                fi
                echo "corpus imported=${STUB_CORPUS_IMPORTED:-2} failed=${STUB_CORPUS_FAILED:-0}"
                exit 0
                ;;
            project-room-migrate|project-acl-migrate)
                report=""
                prev=""
                for a in "$@"; do
                    [ "${prev}" = "-report" ] && report="$a"
                    prev="$a"
                done
                case "${report}" in
                    *room-dryrun.json) phase="room-dryrun" ;;
                    *room-apply.json) phase="room-apply" ;;
                    *acl-dryrun.json) phase="acl-dryrun" ;;
                    *acl-apply.json) phase="acl-apply" ;;
                    *) exit 2 ;;
                esac
                case "${phase}" in
                    room-dryrun) [ "${STUB_ROOM_DRYRUN_RC:-0}" = "0" ] || exit 1 ;;
                    room-apply) [ "${STUB_ROOM_APPLY_RC:-0}" = "0" ] || exit 1 ;;
                    acl-dryrun) [ "${STUB_ACL_DRYRUN_RC:-0}" = "0" ] || exit 1 ;;
                    acl-apply) [ "${STUB_ACL_APPLY_RC:-0}" = "0" ] || exit 1 ;;
                esac
                mkdir -p "$(dirname "${root}${report}")"
                if [ "${cmd}" = "project-room-migrate" ]; then
                    dry=true
                    [ "${phase}" = "room-apply" ] && dry=false
                    created=0
                    [ "${phase}" = "room-apply" ] && created="${STUB_CREATED_ROOMS:-0}"
                    printf '{"generated_at":"2026-12-27T00:00:00Z","dry_run":%s,"projects":2,"tasks":3,"matrix_rooms":4,"bindings":1,"orphan_tasks":0,"created_rooms":%s,"actions":[{"action":"bind"}],"room_kinds":{"project_room":1}}\n' \
                        "${dry}" "${created}" > "${root}${report}"
                else
                    dry=true
                    [ "${phase}" = "acl-apply" ] && dry=false
                    printf '{"generated_at":"2026-12-27T00:00:00Z","dry_run":%s,"projects":2,"excluded":0,"owner_inserted":0,"team_inserted":0,"already_owner":2,"already_team":2,"needs_owner":%s,"needs_team":%s,"existing_member_conflicts":0,"actions":[]}\n' \
                        "${dry}" "${STUB_ACL_NEEDS_OWNER:-0}" "${STUB_ACL_NEEDS_TEAM:-0}" > "${root}${report}"
                fi
                exit 0
                ;;
            *)
                exit 0
                ;;
        esac
        ;;
    ps)
        printf '%s\n' agentteams-controller agentteams-service agentteams-db
        exit 0
        ;;
    logs)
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

reset_stub_vars() {
    unset STUB_FLAGS STUB_KINE_ENV STUB_KINE_FILE STUB_MATRIX STUB_MAT STUB_DB_TABLES \
        STUB_DB_HUMANS STUB_DB_WORKERS STUB_DB_TEAMS STUB_DB_MANAGERS STUB_DB_EA STUB_DB_MAT \
        STUB_DB_PROJECTS STUB_DB_TASKS STUB_EXPORT_HUMANS STUB_EXPORT_WORKERS STUB_EXPORT_TEAMS \
        STUB_EXPORT_MANAGERS STUB_EXPORT_LOOPS STUB_EXPORT_MAT STUB_EXPORT_EA STUB_EXPORT_PROJECTS \
        STUB_EXPORT_TASKS STUB_KINE_HUMANS STUB_KINE_WORKERS STUB_KINE_TEAMS STUB_KINE_MANAGERS \
        STUB_KINE_LOOPS STUB_KINE_MAT STUB_KINE_EA STUB_SNAP_HUMANS STUB_SNAP_WORKERS STUB_SNAP_TEAMS \
        STUB_SNAP_MANAGERS STUB_SNAP_LOOPS STUB_SNAP_MAT STUB_SNAP_EA STUB_IMPORT_FILL \
        STUB_IMPORT_CREATED_HUMANS STUB_IMPORT_CREATED_WORKERS STUB_IMPORT_CREATED_TEAMS \
        STUB_IMPORT_CREATED_MANAGERS STUB_IMPORT_DRY_RC STUB_IMPORT_APPLY_RC STUB_EA_CREATED STUB_EA_RC \
        STUB_CORPUS_FAILED STUB_CORPUS_IMPORTED STUB_CORPUS_TASKS STUB_CORPUS_ROOMS STUB_CORPUS_RC \
        STUB_ACL_NEEDS_OWNER STUB_ACL_NEEDS_TEAM STUB_ACL_APPLY_RC STUB_ACL_DRYRUN_RC STUB_ROOM_DRYRUN_RC \
        STUB_ROOM_APPLY_RC STUB_CREATED_ROOMS STUB_VERIFY_OK STUB_VERIFY_DIFFS STUB_MISSING_BINS \
        STUB_KINE_BACKUP_RC STUB_EXPORT_RC STUB_KINE_ROWS STUB_HEALTH_RC STUB_DB_TOOLS
}

preset_base() {
    export STUB_FLAGS=on STUB_KINE_ENV=on STUB_KINE_FILE=1 STUB_MATRIX=1 STUB_MAT=0
    export STUB_DB_TABLES=full
    export STUB_DB_HUMANS=0 STUB_DB_WORKERS=0 STUB_DB_TEAMS=0 STUB_DB_MANAGERS=0 STUB_DB_EA=0
    export STUB_DB_MAT=0 STUB_DB_PROJECTS=0 STUB_DB_TASKS=0
    export STUB_EXPORT_HUMANS=0 STUB_EXPORT_WORKERS=0 STUB_EXPORT_TEAMS=0 STUB_EXPORT_MANAGERS=0
    export STUB_EXPORT_LOOPS=0 STUB_EXPORT_MAT=0 STUB_EXPORT_EA=0 STUB_EXPORT_PROJECTS=2 STUB_EXPORT_TASKS=3
    export STUB_KINE_HUMANS=0 STUB_KINE_WORKERS=0 STUB_KINE_TEAMS=0 STUB_KINE_MANAGERS=0
    export STUB_KINE_LOOPS=0 STUB_KINE_MAT=0 STUB_KINE_EA=0
    export STUB_IMPORT_FILL=0
    export STUB_IMPORT_CREATED_HUMANS=0 STUB_IMPORT_CREATED_WORKERS=0 STUB_IMPORT_CREATED_TEAMS=0
    export STUB_IMPORT_CREATED_MANAGERS=0
    export STUB_EA_CREATED=0
    export STUB_CORPUS_FAILED=0 STUB_CORPUS_IMPORTED=2 STUB_CORPUS_TASKS=3 STUB_CORPUS_ROOMS=1
    export STUB_ACL_NEEDS_OWNER=0 STUB_ACL_NEEDS_TEAM=0
    export STUB_VERIFY_OK=1 STUB_VERIFY_DIFFS=0
    export STUB_HEALTH_RC=0 STUB_DB_TOOLS=1 STUB_KINE_ROWS=100
}

preset_legacy_export() {
    export STUB_EXPORT_HUMANS=2 STUB_EXPORT_WORKERS=5 STUB_EXPORT_TEAMS=2 STUB_EXPORT_MANAGERS=1
    export STUB_KINE_HUMANS=2 STUB_KINE_WORKERS=5 STUB_KINE_TEAMS=2 STUB_KINE_MANAGERS=1
    export STUB_IMPORT_CREATED_HUMANS=2 STUB_IMPORT_CREATED_WORKERS=5 STUB_IMPORT_CREATED_TEAMS=2
    export STUB_IMPORT_CREATED_MANAGERS=1 STUB_IMPORT_FILL=1
}

preset() {
    reset_stub_vars
    preset_base
    case "$1" in
        legacy_off)
            preset_legacy_export
            export STUB_FLAGS=off
            ;;
        legacy_on)
            preset_legacy_export
            export STUB_FLAGS=on
            ;;
        already)
            export STUB_FLAGS=on
            export STUB_EXPORT_HUMANS=2 STUB_EXPORT_WORKERS=5 STUB_EXPORT_TEAMS=2 STUB_EXPORT_MANAGERS=1
            export STUB_EXPORT_EA=1
            export STUB_KINE_HUMANS=2 STUB_KINE_WORKERS=5 STUB_KINE_TEAMS=2 STUB_KINE_MANAGERS=1
            export STUB_KINE_EA=1
            export STUB_DB_HUMANS=2 STUB_DB_WORKERS=5 STUB_DB_TEAMS=2 STUB_DB_MANAGERS=1
            export STUB_DB_EA=1 STUB_DB_PROJECTS=2 STUB_DB_TASKS=3
            ;;
        partial)
            export STUB_FLAGS=off
            export STUB_EXPORT_HUMANS=2 STUB_EXPORT_WORKERS=5 STUB_EXPORT_TEAMS=2 STUB_EXPORT_MANAGERS=1
            export STUB_KINE_HUMANS=2 STUB_KINE_WORKERS=5 STUB_KINE_TEAMS=2 STUB_KINE_MANAGERS=1
            export STUB_DB_HUMANS=2 STUB_DB_WORKERS=5 STUB_DB_TEAMS=2 STUB_DB_MANAGERS=1
            export STUB_DB_PROJECTS=2 STUB_DB_TASKS=3
            ;;
        drift)
            export STUB_FLAGS=on
            export STUB_EXPORT_HUMANS=2 STUB_EXPORT_WORKERS=5 STUB_EXPORT_TEAMS=2 STUB_EXPORT_MANAGERS=1
            export STUB_KINE_HUMANS=2 STUB_KINE_WORKERS=5 STUB_KINE_TEAMS=2 STUB_KINE_MANAGERS=1
            export STUB_DB_HUMANS=1 STUB_DB_WORKERS=2 STUB_DB_TEAMS=1 STUB_DB_MANAGERS=0
            export STUB_DB_PROJECTS=1 STUB_DB_TASKS=2
            export STUB_IMPORT_CREATED_HUMANS=1 STUB_IMPORT_CREATED_WORKERS=3 STUB_IMPORT_CREATED_TEAMS=1
            export STUB_IMPORT_CREATED_MANAGERS=1 STUB_IMPORT_FILL=1
            ;;
        no_kine)
            export STUB_FLAGS=on STUB_KINE_FILE=0 STUB_KINE_ENV=on
            export STUB_DB_HUMANS=2 STUB_DB_WORKERS=5 STUB_DB_TEAMS=2 STUB_DB_MANAGERS=1
            export STUB_DB_EA=1 STUB_DB_PROJECTS=2 STUB_DB_TASKS=3
            ;;
        fresh)
            export STUB_FLAGS=on STUB_KINE_FILE=0 STUB_KINE_ENV=on
            ;;
        kine_off_mode)
            export STUB_FLAGS=on STUB_KINE_FILE=1 STUB_KINE_ENV=off
            export STUB_DB_HUMANS=2 STUB_DB_WORKERS=5 STUB_DB_TEAMS=2 STUB_DB_MANAGERS=1
            export STUB_DB_EA=1 STUB_DB_PROJECTS=2 STUB_DB_TASKS=3
            ;;
        kine_off_unsupported)
            export STUB_FLAGS=on STUB_KINE_FILE=1 STUB_KINE_ENV=unset
            preset_legacy_export
            ;;
        kine_off_legacy)
            preset_legacy_export
            export STUB_FLAGS=off STUB_KINE_FILE=1 STUB_KINE_ENV=on
            ;;
        kine_drift)
            preset_legacy_export
            export STUB_FLAGS=on
            export STUB_SNAP_HUMANS=2 STUB_SNAP_WORKERS=4 STUB_SNAP_TEAMS=2 STUB_SNAP_MANAGERS=1
            ;;
        acl_owner)
            preset_legacy_export
            export STUB_FLAGS=on STUB_ACL_NEEDS_OWNER=2
            ;;
        acl_team)
            preset_legacy_export
            export STUB_FLAGS=on STUB_ACL_NEEDS_TEAM=1
            ;;
        corpus_fail)
            preset_legacy_export
            export STUB_FLAGS=on STUB_CORPUS_FAILED=1 STUB_CORPUS_IMPORTED=1
            ;;
        loops)
            preset_legacy_export
            export STUB_FLAGS=on STUB_EXPORT_LOOPS=1 STUB_KINE_LOOPS=1
            ;;
        ea_legacy)
            preset_legacy_export
            export STUB_FLAGS=on STUB_EXPORT_EA=1 STUB_KINE_EA=1 STUB_DB_EA=0 STUB_EA_CREATED=1
            ;;
        import_fail)
            export STUB_FLAGS=off STUB_IMPORT_APPLY_RC=1
            export STUB_EXPORT_HUMANS=2 STUB_EXPORT_WORKERS=5 STUB_EXPORT_TEAMS=2 STUB_EXPORT_MANAGERS=1
            export STUB_KINE_HUMANS=2 STUB_KINE_WORKERS=5 STUB_KINE_TEAMS=2 STUB_KINE_MANAGERS=1
            export STUB_IMPORT_FILL=1
            export STUB_IMPORT_CREATED_HUMANS=2 STUB_IMPORT_CREATED_WORKERS=5 STUB_IMPORT_CREATED_TEAMS=2
            ;;
        backup_fail)
            preset_legacy_export
            export STUB_FLAGS=off STUB_KINE_BACKUP_RC=1
            ;;
        no_matrix)
            preset_legacy_export
            export STUB_FLAGS=on STUB_MATRIX=0
            ;;
        missing_export)
            preset_legacy_export
            export STUB_FLAGS=on STUB_MISSING_BINS="agentteams-export"
            ;;
        verify_diff)
            preset_legacy_export
            export STUB_FLAGS=on STUB_VERIFY_OK=0 STUB_VERIFY_DIFFS=2
            ;;
        health_fail)
            preset_legacy_export
            export STUB_FLAGS=on STUB_HEALTH_RC=1
            ;;
        upgrade_legacy)
            preset_legacy_export
            export STUB_FLAGS=on
            ;;
        *)
            echo "unknown preset: $1" >&2
            exit 1
            ;;
    esac
}

run_case() {
    local scenario="$1"
    shift
    preset "${scenario}"
    rm -rf "${STUB_STATE}"
    mkdir -p "${STUB_STATE}"
    : > "${REC}"
    rm -f "${REC}.unexpected"
    STUB_SCENARIO="${scenario}" bash "${UPGRADE}" "$@" > "${OUT}" 2>&1
    RC=$?
}

fail() {
    echo "FAIL $1"
    echo "--- output ---"
    cat "${OUT}" 2>/dev/null || true
    [ -f "${REC}" ] && { echo "--- docker calls ---"; cat "${REC}"; }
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

assert_clean_docker() {
    if [ -f "${REC}.unexpected" ]; then
        echo "FAIL $1: unexpected docker command"
        cat "${REC}.unexpected"
        cat "${OUT}"
        exit 1
    fi
}

assert_no_secret() {
    if grep -RF -- "$1" "$2" >/dev/null 2>&1; then
        echo "FAIL $3: secret [$1] leaked into $2"
        exit 1
    fi
}

# ============================================================================
# 1. help text
# ============================================================================
STUB_SCENARIO=ok bash "${UPGRADE}" migrate-auto --help > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "0" "migrate-auto help rc"
assert_contains 'Automatic R3 migration chain' "${OUT}" "migrate-auto help header"
assert_contains '--apply-cutover' "${OUT}" "migrate-auto help cutover"
assert_contains 'already-migrated' "${OUT}" "migrate-auto help classification"
STUB_SCENARIO=ok bash "${UPGRADE}" upgrade --help > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "0" "upgrade help rc"
assert_contains 'Composite upgrade entry point' "${OUT}" "upgrade help header"
assert_contains '--controller-image' "${OUT}" "upgrade help controller image"
STUB_SCENARIO=ok bash "${UPGRADE}" migrate-auto --apply > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "apply without yes rc"
assert_contains 'requires explicit --yes' "${OUT}" "apply without yes message"
STUB_SCENARIO=ok bash "${UPGRADE}" migrate-auto --apply --dry-run > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "apply+dry-run rc"
assert_contains 'mutually exclusive' "${OUT}" "apply+dry-run message"
STUB_SCENARIO=ok bash "${UPGRADE}" migrate-auto --apply --yes > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "apply without maintenance-ack rc"
assert_contains '--maintenance-ack' "${OUT}" "apply maintenance-ack message"
STUB_SCENARIO=ok bash "${UPGRADE}" migrate-auto --skip-rooms --create-rooms > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "skip-rooms+create-rooms rc"
assert_contains 'cannot be combined' "${OUT}" "skip-rooms+create-rooms message"
STUB_SCENARIO=ok bash "${UPGRADE}" upgrade --apply > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "upgrade --apply rejected rc"
assert_contains 'unknown option' "${OUT}" "upgrade --apply message"
STUB_SCENARIO=ok bash "${UPGRADE}" upgrade --yes > "${OUT}" 2>&1
RC=$?
assert_eq "${RC}" "2" "upgrade yes without maintenance-ack rc"
assert_contains '--maintenance-ack' "${OUT}" "upgrade maintenance-ack message"

# ============================================================================
# 2. legacy dry-run: read-only plan, hashes, no writes, no secret leak
# ============================================================================
DRY="${TMP}/dry-legacy"
run_case legacy_off migrate-auto --dry-run --run-dir "${DRY}" --skip-rooms
assert_eq "${RC}" "0" "legacy dry-run rc"
assert_contains '"mode": "dry-run"' "${DRY}/state.json" "legacy dry-run state mode"
assert_contains '"status": "done"' "${DRY}/state.json" "legacy dry-run state done"
assert_contains '"classification": "legacy"' "${DRY}/state.json" "legacy dry-run classification"
assert_contains '"import_mode": "apply"' "${DRY}/reports/classify.json" "legacy dry-run import mode"
assert_contains '"corpus_mode": "required"' "${DRY}/reports/classify.json" "legacy dry-run corpus required"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "dry-run no kine snapshot"
assert_not_contains '--single-transaction' "${REC}" "dry-run no DB dump"
if grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run'; then
    fail "dry-run must only run agentteams-import -dry-run"
fi
assert_contains 'agentteams-import -humans' "${REC}" "dry-run import validate ran"
assert_not_contains 'legacy-corpus-merge -corpus' "${REC}" "dry-run no corpus call"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "dry-run no ACL apply"
assert_not_contains 'project-room-migrate -apply' "${REC}" "dry-run no room apply"
for f in reports/preflight.json reports/backup.json reports/export.json reports/classify.json \
    reports/import.json reports/import-dryrun.out reports/corpus.json reports/room-acl.json \
    reports/cutover.json reports/verify.json state.json; do
    [ -s "${DRY}/${f}" ] || fail "legacy dry-run missing ${f}"
done
for f in reports/preflight.json reports/backup.json reports/export.json reports/classify.json \
    reports/import.json reports/corpus.json reports/room-acl.json reports/cutover.json \
    reports/verify.json state.json; do
    assert_json "${DRY}/${f}" "legacy dry-run ${f}"
done
assert_contains '"status": "planned"' "${DRY}/state.json" "legacy dry-run backup planned"
assert_no_secret 'stub-internal-token-xyz' "${DRY}/reports" "legacy dry-run reports"
assert_no_secret 'stub-internal-token-xyz' "${OUT}" "legacy dry-run stdout"
assert_clean_docker "legacy dry-run"

# legacy dry-run without --corpus-dir warns about the corpus requirement but
# still completes read-only (apply would block before any write).
DRY2="${TMP}/dry-legacy-nocorpus"
run_case legacy_on migrate-auto --dry-run --run-dir "${DRY2}" --skip-rooms
assert_eq "${RC}" "0" "legacy dry-run no-corpus rc"
assert_contains 'would block' "${OUT}" "legacy dry-run no-corpus warning"
assert_contains '"would_block": true' "${DRY2}/reports/classify.json" "legacy dry-run no-corpus classify"
if grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run'; then
    fail "legacy dry-run no-corpus must only run import -dry-run"
fi
assert_clean_docker "legacy dry-run no-corpus"

# ============================================================================
# 3. legacy apply with flags ON: full chain completes (done)
# ============================================================================
FULL="${TMP}/full"
run_case legacy_on migrate-auto --apply --yes --maintenance-ack --run-dir "${FULL}" \
    --corpus-dir "${TMP}/corpus" --owner-map "${OWNER_MAP}" --skip-rooms
assert_eq "${RC}" "0" "full chain rc"
assert_contains '"status": "done"' "${FULL}/state.json" "full chain done"
assert_contains '"classification": "legacy"' "${FULL}/state.json" "full chain classification"
assert_contains 'step backup: done' "${OUT}" "full chain backup"
assert_contains 'step export: done' "${OUT}" "full chain export"
assert_contains 'step import: done' "${OUT}" "full chain import"
assert_contains 'step corpus: done' "${OUT}" "full chain corpus"
assert_contains 'step room_acl: done' "${OUT}" "full chain room_acl"
assert_contains 'step cutover: done' "${OUT}" "full chain cutover"
assert_contains 'step verify: done' "${OUT}" "full chain verify"
[ -f "${FULL}/backup/recovery-point.json" ] || fail "full chain recovery point missing"
assert_json "${FULL}/backup/recovery-point.json" "full chain recovery point"
assert_contains '"quick_check": "ok"' "${FULL}/backup/recovery-point.json" "full chain kine quick_check"
assert_contains '"dumped": true' "${FULL}/backup/recovery-point.json" "full chain DB dump"
[ -s "${FULL}/backup/kine/agentteams.db" ] || fail "full chain kine snapshot missing"
[ -s "${FULL}/backup/db/all.sql" ] || fail "full chain DB dump missing"
[ -s "${FULL}/backup/images.txt" ] || fail "full chain image inventory missing"
[ -s "${FULL}/backup/controller.env" ] || fail "full chain controller env missing"
assert_contains 'agentteams-controller: image=example/controller:old id=sha256:stubctrlimg' "${FULL}/backup/images.txt" "full chain image record"
assert_contains 'agentteams-service: image=example/service:cur id=sha256:stubsvcimg' "${FULL}/backup/images.txt" "full chain service image record"
assert_contains 'agentteams-kine-backup -source' "${REC}" "full chain kine backup ran"
assert_contains '--single-transaction' "${REC}" "full chain DB dump ran"
assert_contains 'agentteams-import -humans' "${REC}" "full chain import ran"
assert_contains 'agentteams-import -humans' "${REC}" "full chain import ran"
grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run' || fail "full chain import apply not found"
assert_contains 'legacy-corpus-merge -corpus' "${REC}" "full chain corpus ran"
assert_contains 'project-acl-migrate -apply' "${REC}" "full chain ACL apply ran"
assert_contains 'project-acl-migrate .*-report' "${REC}" "full chain ACL dry-run ran"
assert_not_contains 'exec agentteams-service project-room-migrate' "${REC}" "full chain skip-rooms no room tool"
assert_contains '"import_created_total": 10' "${FULL}/reports/import.json" "full chain import created total"
assert_contains '"corpus_failed": 0' "${FULL}/reports/corpus.json" "full chain corpus failed"
assert_contains '"room_acl_needs_owner": 0' "${FULL}/reports/room-acl.json" "full chain ACL owner gate"
assert_contains '"cutover_satisfied": true' "${FULL}/reports/cutover.json" "full chain cutover satisfied"
assert_contains '"verify_ok": true' "${FULL}/reports/verify.json" "full chain verify ok"
assert_contains '"verify_health": true' "${FULL}/reports/verify.json" "full chain verify health"
assert_contains '"verify_acl_checked": true' "${FULL}/reports/verify.json" "full chain verify ACL checked"
assert_contains '"verify_cutover_satisfied": true' "${FULL}/reports/verify.json" "full chain verify cutover"
assert_json "${FULL}/final.json" "full chain final"
assert_contains '"status": "done"' "${FULL}/final.json" "full chain final status"
assert_no_secret 'stub-internal-token-xyz' "${FULL}/reports" "full chain reports"
assert_no_secret 'stub-internal-token-xyz' "${OUT}" "full chain stdout"
assert_clean_docker "full chain"

# ============================================================================
# 4. rerun the same run-dir: already-done, no further writes
# ============================================================================
cp "${REC}" "${TMP}/rec-full-first"
run_case legacy_on migrate-auto --apply --yes --maintenance-ack --run-dir "${FULL}" \
    --corpus-dir "${TMP}/corpus" --owner-map "${OWNER_MAP}" --skip-rooms
assert_eq "${RC}" "0" "rerun rc"
assert_contains 'already-done' "${OUT}" "rerun already-done message"
assert_eq "$(grep -c 'agentteams-kine-backup -source' "${REC}")" "0" "rerun no kine backup"
assert_eq "$(grep -c 'agentteams-import -humans' "${REC}")" "0" "rerun no import"
assert_eq "$(grep -c 'legacy-corpus-merge -corpus' "${REC}")" "0" "rerun no corpus"
assert_eq "$(grep -c 'project-acl-migrate -apply' "${REC}")" "0" "rerun no ACL apply"
assert_clean_docker "rerun"

# changed inputs are refused (fingerprint)
run_case legacy_on migrate-auto --apply --yes --maintenance-ack --run-dir "${FULL}" \
    --corpus-dir "${TMP}/corpus" --skip-rooms
assert_eq "${RC}" "3" "changed inputs rc"
assert_contains 'inputs changed' "${OUT}" "changed inputs message"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "changed inputs no backup"
assert_clean_docker "changed inputs"

# an apply run rejects a later dry-run in the same dir
run_case legacy_on migrate-auto --dry-run --run-dir "${FULL}" \
    --corpus-dir "${TMP}/corpus" --owner-map "${OWNER_MAP}" --skip-rooms
assert_eq "${RC}" "3" "dry-run after apply rc"
assert_contains 'already contains an apply run' "${OUT}" "dry-run after apply message"
assert_clean_docker "dry-run after apply"

# ============================================================================
# 5. already-migrated: no import apply, but ACL backfill + verify; done
# ============================================================================
ALREADY="${TMP}/already"
run_case already migrate-auto --apply --yes --maintenance-ack --run-dir "${ALREADY}" --skip-rooms
assert_eq "${RC}" "0" "already rc"
assert_contains '"classification": "already-migrated"' "${ALREADY}/state.json" "already classification"
assert_contains '"import_mode": "dry-run"' "${ALREADY}/reports/classify.json" "already import mode"
assert_contains '"import_apply_ran": false' "${ALREADY}/reports/import.json" "already no import apply"
assert_contains 'agentteams-import -humans' "${REC}" "already import dry-run validate"
if grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run'; then
    fail "already-migrated must not apply agentteams-import"
fi
if grep 'agentteams-ea-import -export-dir' "${REC}" | grep -qv -- '-apply'; then :; fi
if grep 'agentteams-ea-import -export-dir' "${REC}" | grep -q -- '-apply'; then
    fail "already-migrated must not apply EA import when DB already covers it"
fi
assert_contains 'project-acl-migrate -apply' "${REC}" "already ACL backfill ran"
assert_contains '"room_acl_allow_cutover": true' "${ALREADY}/reports/room-acl.json" "already allow_cutover recorded"
assert_contains '"cutover_satisfied": true' "${ALREADY}/reports/cutover.json" "already cutover satisfied"
assert_contains '"status": "done"' "${ALREADY}/state.json" "already done"
assert_contains '"verify_ok": true' "${ALREADY}/reports/verify.json" "already verify ok"
assert_clean_docker "already"

# ============================================================================
# 6. drift: blocked before any write; explicit --reconcile-import backfills
# ============================================================================
DRIFT="${TMP}/drift"
run_case drift migrate-auto --apply --yes --maintenance-ack --run-dir "${DRIFT}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "drift blocked rc"
assert_contains '"status": "blocked"' "${DRIFT}/state.json" "drift blocked state"
assert_contains '"classification": "drift"' "${DRIFT}/state.json" "drift classification"
assert_contains 'classification=drift' "${OUT}" "drift message"
if grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run'; then
    fail "drift must block before import apply"
fi
assert_not_contains 'agentteams-import -humans' "${REC}" "drift blocks before import"
assert_contains '--single-transaction' "${REC}" "drift still takes the M0 DB dump before blocking"
assert_not_contains 'legacy-corpus-merge -corpus' "${REC}" "drift blocks before corpus"
assert_not_contains 'step cutover:' "${OUT}" "drift never reaches cutover"
assert_contains 'ROLLBACK:' "${OUT}" "drift rollback instructions"
assert_clean_docker "drift blocked"

# a plain rerun of the blocked drift stays blocked (no implicit reconcile)
run_case drift migrate-auto --apply --yes --maintenance-ack --run-dir "${DRIFT}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "drift rerun rc"
assert_contains '"status": "blocked"' "${DRIFT}/state.json" "drift rerun blocked"
assert_contains 'classification=drift' "${OUT}" "drift rerun message"
if grep 'agentteams-import -humans' "${REC}" | grep -qv -- '-dry-run'; then
    fail "blocked drift rerun must not apply import"
fi
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "drift rerun reuses M0 backup"
assert_clean_docker "drift rerun"

DRIFT2="${TMP}/drift-reconcile"
run_case drift migrate-auto --apply --yes --maintenance-ack --run-dir "${DRIFT2}" --skip-rooms --skip-corpus --reconcile-import
assert_eq "${RC}" "0" "drift reconcile rc"
assert_contains '"classification": "drift"' "${DRIFT2}/state.json" "drift reconcile classification"
assert_contains '"import_apply_ran": true' "${DRIFT2}/reports/import.json" "drift reconcile import applied"
assert_contains '"import_created_total": 6' "${DRIFT2}/reports/import.json" "drift reconcile created"
assert_contains '"status": "done"' "${DRIFT2}/state.json" "drift reconcile done"
assert_clean_docker "drift reconcile"

# ============================================================================
# 7. partial (DB covers export, flags still off): cutover prepared, verify ok
# ============================================================================
PARTIAL="${TMP}/partial"
run_case partial migrate-auto --apply --yes --maintenance-ack --run-dir "${PARTIAL}" --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "partial rc"
assert_contains '"classification": "partial"' "${PARTIAL}/state.json" "partial classification"
assert_contains '"status": "awaiting-cutover"' "${PARTIAL}/state.json" "partial awaiting cutover"
assert_contains '"cutover_prepared": true' "${PARTIAL}/reports/cutover.json" "partial cutover prepared"
assert_contains '"cutover_applied": false' "${PARTIAL}/reports/cutover.json" "partial cutover not applied"
[ -s "${PARTIAL}/cutover/cutover.env" ] || fail "partial cutover.env missing"
assert_contains 'AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER=true' "${PARTIAL}/cutover/cutover.env" "partial cutover env flag"
assert_contains '"verify_awaiting_cutover": true' "${PARTIAL}/reports/verify.json" "partial verify awaiting cutover"
assert_contains '"status": "awaiting-cutover"' "${PARTIAL}/final.json" "partial final awaiting"
assert_not_contains 'AGENTTEAMS_KINE=off' "${PARTIAL}/cutover/cutover.env" "partial default kine on"
assert_clean_docker "partial"

# ============================================================================
# 8. no-kine (file absent and KINE=off) and fresh: verify-only paths
# ============================================================================
NOKINE="${TMP}/nokine"
run_case no_kine migrate-auto --apply --yes --maintenance-ack --run-dir "${NOKINE}" --skip-rooms
assert_eq "${RC}" "0" "no-kine rc"
assert_contains '"classification": "no-kine"' "${NOKINE}/state.json" "no-kine classification"
assert_contains 'export skipped' "${OUT}" "no-kine export skipped"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "no-kine no kine snapshot"
assert_not_contains 'agentteams-export -controller' "${REC}" "no-kine no export"
assert_not_contains 'agentteams-import -humans' "${REC}" "no-kine no import"
assert_contains '--single-transaction' "${REC}" "no-kine still dumps the DB"
assert_contains '"status": "done"' "${NOKINE}/state.json" "no-kine done"
assert_contains '"verify_health": true' "${NOKINE}/reports/verify.json" "no-kine verify health"
assert_contains '"verify_tool_ran": false' "${NOKINE}/reports/verify.json" "no-kine verify tool skipped"
assert_json "${NOKINE}/reports/verify.json" "no-kine verify report"
assert_contains '"cutover_satisfied": true' "${NOKINE}/reports/cutover.json" "no-kine cutover already satisfied"
assert_clean_docker "no-kine"

FRESH="${TMP}/fresh"
run_case fresh migrate-auto --apply --yes --maintenance-ack --run-dir "${FRESH}" --skip-rooms
assert_eq "${RC}" "0" "fresh rc"
assert_contains '"classification": "fresh"' "${FRESH}/state.json" "fresh classification"
assert_contains 'step cutover: skipped' "${OUT}" "fresh cutover skipped"
assert_json "${FRESH}/reports/verify.json" "fresh verify report"
assert_contains '"status": "done"' "${FRESH}/state.json" "fresh done"
assert_not_contains 'agentteams-export -controller' "${REC}" "fresh no export"
assert_not_contains 'agentteams-import -humans' "${REC}" "fresh no import"
assert_clean_docker "fresh"

# KINE=off with a retained kine file is the no-kine path too.
KINEOFF="${TMP}/kine-off-mode"
run_case kine_off_mode migrate-auto --apply --yes --maintenance-ack --run-dir "${KINEOFF}" --skip-rooms
assert_eq "${RC}" "0" "kine-off mode rc"
assert_contains '"classification": "no-kine"' "${KINEOFF}/state.json" "kine-off mode classification"
assert_not_contains 'agentteams-export -controller' "${REC}" "kine-off mode no export"
assert_contains '"status": "done"' "${KINEOFF}/state.json" "kine-off mode done"
assert_clean_docker "kine-off mode"

# ============================================================================
# 9. kine=off cutover target: unsupported blocks; supported prepares env
# ============================================================================
run_case kine_off_unsupported migrate-auto --apply --yes --maintenance-ack --run-dir "${TMP}/koff-unsupported" \
    --skip-rooms --kine=off
assert_eq "${RC}" "3" "kine=off unsupported rc"
assert_contains 'AGENTTEAMS_KINE support' "${OUT}" "kine=off unsupported message"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "kine=off unsupported no backup"
assert_clean_docker "kine=off unsupported"

KOFF="${TMP}/koff-prepared"
run_case kine_off_legacy migrate-auto --apply --yes --maintenance-ack --run-dir "${KOFF}" \
    --skip-rooms --skip-corpus --kine=off
assert_eq "${RC}" "0" "kine=off prepared rc"
assert_contains '"status": "awaiting-cutover"' "${KOFF}/state.json" "kine=off awaiting cutover"
assert_contains 'AGENTTEAMS_KINE=off' "${KOFF}/cutover/cutover.env" "kine=off env file"
assert_contains '"cutover_missing": "AGENTTEAMS_SERVICE_HUMAN_READ_CUTOVER' "${KOFF}/reports/cutover.json" "kine=off missing keys"
assert_contains '"kine_target": "off"' "${KOFF}/state.json" "kine=off target recorded"
assert_contains 'cutover env prepared' "${OUT}" "kine=off prepared message"
assert_clean_docker "kine=off prepared"

# --apply-cutover with the target already satisfied is a no-op (no rebuild)
run_case already migrate-auto --apply --yes --maintenance-ack --run-dir "${TMP}/cutover-idem" \
    --skip-rooms --apply-cutover
assert_eq "${RC}" "0" "apply-cutover idempotent rc"
assert_contains 'cutover target already in effect' "${OUT}" "apply-cutover idempotent message"
assert_not_contains 'Unexpected' "${REC}" "apply-cutover idempotent no rebuild"
assert_clean_docker "apply-cutover idempotent"

# ============================================================================
# 10. fail-closed: backup failure; import failure + resume; corpus/ACL/loop/kine
# ============================================================================
BFAIL="${TMP}/backup-fail"
run_case backup_fail migrate-auto --apply --yes --maintenance-ack --run-dir "${BFAIL}" --skip-rooms
assert_eq "${RC}" "3" "backup fail rc"
assert_contains '"status": "failed"' "${BFAIL}/state.json" "backup fail state"
assert_contains 'agentteams-kine-backup failed' "${OUT}" "backup fail message"
assert_contains 'ROLLBACK:' "${OUT}" "backup fail rollback"
assert_not_contains 'agentteams-export -controller' "${REC}" "backup fail no export"
assert_not_contains 'agentteams-import -humans' "${REC}" "backup fail no import"
assert_not_contains 'project-acl-migrate -report' "${REC}" "backup fail no ACL"
assert_clean_docker "backup fail"

IFAIL="${TMP}/import-fail"
run_case import_fail migrate-auto --apply --yes --maintenance-ack --run-dir "${IFAIL}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "import fail rc"
assert_contains '"status": "failed"' "${IFAIL}/state.json" "import fail state"
assert_contains 'agentteams-import apply failed' "${OUT}" "import fail message"
assert_contains 'ROLLBACK:' "${OUT}" "import fail rollback"
assert_not_contains 'project-acl-migrate -report' "${REC}" "import fail no ACL"
assert_not_contains 'agentteams-verify -export-dir' "${REC}" "import fail no verify"
assert_clean_docker "import fail"
cp "${REC}" "${TMP}/rec-import-fail"
# resume: completed backup/export are reused (sha verified), import reruns
run_case legacy_off migrate-auto --apply --yes --maintenance-ack --run-dir "${IFAIL}" --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "import resume rc"
assert_contains 'checkpoint verified' "${OUT}" "import resume checkpoint reuse"
assert_contains 'step import: done' "${OUT}" "import resume import done"
assert_contains '"status": "awaiting-cutover"' "${IFAIL}/state.json" "import resume awaiting cutover"
assert_eq "$(grep -c 'agentteams-kine-backup -source' "${REC}")" "0" "import resume no second kine backup"
assert_eq "$(grep -c 'agentteams-export -controller' "${REC}")" "0" "import resume no second export"
assert_contains 'agentteams-import -humans' "${REC}" "import resume import reran"
assert_clean_docker "import resume"

# corpus failure: blocked before room/ACL/cutover
CFAIL="${TMP}/corpus-fail"
run_case corpus_fail migrate-auto --apply --yes --maintenance-ack --run-dir "${CFAIL}" \
    --corpus-dir "${TMP}/corpus" --skip-rooms
assert_eq "${RC}" "3" "corpus fail rc"
assert_contains '"status": "blocked"' "${CFAIL}/state.json" "corpus fail state"
assert_contains 'legacy corpus import failed' "${OUT}" "corpus fail message"
assert_contains 'idempotent' "${OUT}" "corpus fail remediation"
assert_not_contains 'project-acl-migrate -report' "${REC}" "corpus fail no ACL"
assert_not_contains 'agentteams-verify -export-dir' "${REC}" "corpus fail no verify"
assert_contains 'ROLLBACK:' "${OUT}" "corpus fail rollback"
assert_clean_docker "corpus fail"

# ACL needs_owner: the migrate sub-run blocks before ACL apply and cutover
ACLO="${TMP}/acl-owner"
run_case acl_owner migrate-auto --apply --yes --maintenance-ack --run-dir "${ACLO}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "ACL owner gate rc"
assert_contains '"status": "blocked"' "${ACLO}/state.json" "ACL owner gate state"
assert_contains 'ACL gate: needs_owner=2' "${OUT}" "ACL owner gate message"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "ACL owner gate no ACL apply"
assert_not_contains 'agentteams-verify -export-dir' "${REC}" "ACL owner gate no verify"
assert_contains 'ROLLBACK:' "${OUT}" "ACL owner gate rollback"
assert_clean_docker "ACL owner gate"

run_case acl_team migrate-auto --apply --yes --maintenance-ack --run-dir "${TMP}/acl-team" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "ACL team gate rc"
assert_contains 'ACL gate: needs_team=1' "${OUT}" "ACL team gate message"
assert_not_contains 'project-acl-migrate -apply' "${REC}" "ACL team gate no ACL apply"
assert_clean_docker "ACL team gate"

# Loop CRs present: blocked before import unless explicitly allowed
LOOPS="${TMP}/loops"
run_case loops migrate-auto --apply --yes --maintenance-ack --run-dir "${LOOPS}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "loops gate rc"
assert_contains '"status": "blocked"' "${LOOPS}/state.json" "loops gate state"
assert_contains 'Loop CRs are present' "${OUT}" "loops gate message"
assert_not_contains 'agentteams-import -humans' "${REC}" "loops gate no import"
assert_not_contains 'agentteams-verify -export-dir' "${REC}" "loops gate no verify"
assert_clean_docker "loops gate"

# kine snapshot vs export mismatch: cutover blocked after import, before env
KDRIFT="${TMP}/kine-drift"
run_case kine_drift migrate-auto --apply --yes --maintenance-ack --run-dir "${KDRIFT}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "kine drift rc"
assert_contains '"status": "blocked"' "${KDRIFT}/state.json" "kine drift state"
assert_contains 'writes detected between the kine snapshot and export' "${OUT}" "kine drift message"
assert_contains '"cutover_gate_ok": false' "${KDRIFT}/reports/cutover.json" "kine drift cutover gate"
[ ! -e "${KDRIFT}/cutover/cutover.env" ] || fail "kine drift must not write cutover.env"
assert_contains 'agentteams-import -humans' "${REC}" "kine drift import ran before gate"
assert_contains 'ROLLBACK:' "${OUT}" "kine drift rollback"
assert_clean_docker "kine drift"

# verify disagreement pre-cutover blocks the cutover as well
VDIFF="${TMP}/verify-diff"
run_case verify_diff migrate-auto --apply --yes --maintenance-ack --run-dir "${VDIFF}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "verify-diff rc"
assert_contains '"status": "blocked"' "${VDIFF}/state.json" "verify-diff state"
assert_contains 'agentteams-verify disagrees before cutover' "${OUT}" "verify-diff message"
[ ! -e "${VDIFF}/cutover/cutover.env" ] || fail "verify-diff must not write cutover.env"
assert_clean_docker "verify-diff"

# post-cutover verify health failure: state failed (cutover target was already
# satisfied, so no env/container change happened)
HFAIL="${TMP}/health-fail"
run_case health_fail migrate-auto --apply --yes --maintenance-ack --run-dir "${HFAIL}" --skip-rooms --skip-corpus
assert_eq "${RC}" "3" "health fail rc"
assert_contains '"status": "failed"' "${HFAIL}/state.json" "health fail state"
assert_contains 'verify failed' "${OUT}" "health fail message"
assert_contains 'ROLLBACK:' "${OUT}" "health fail rollback"
assert_clean_docker "health fail"

# Matrix env missing without --skip-rooms blocks before import (apply)
NOMX="${TMP}/no-matrix"
run_case no_matrix migrate-auto --apply --yes --maintenance-ack --run-dir "${NOMX}" --skip-corpus
assert_eq "${RC}" "3" "no-matrix rc"
assert_contains '"status": "blocked"' "${NOMX}/state.json" "no-matrix state"
assert_contains 'Matrix env is missing' "${OUT}" "no-matrix message"
assert_not_contains 'agentteams-import -humans' "${REC}" "no-matrix no import"
assert_clean_docker "no-matrix"

# missing export tool blocks at preflight
run_case missing_export migrate-auto --apply --yes --maintenance-ack --run-dir "${TMP}/missing-export" --skip-rooms
assert_eq "${RC}" "3" "missing export rc"
assert_contains 'missing /usr/local/bin/agentteams-export' "${OUT}" "missing export message"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "missing export no backup"
assert_clean_docker "missing export"

# ============================================================================
# 11. --stop-after backup pauses; resume completes without a second M0
# ============================================================================
STOP="${TMP}/stop-after"
run_case legacy_on migrate-auto --apply --yes --maintenance-ack --run-dir "${STOP}" \
    --skip-rooms --skip-corpus --stop-after backup
assert_eq "${RC}" "0" "stop-after backup rc"
assert_contains '"status": "paused"' "${STOP}/state.json" "stop-after paused state"
assert_contains 'step backup: done' "${OUT}" "stop-after backup done"
assert_not_contains 'agentteams-export -controller' "${REC}" "stop-after no export"
assert_not_contains 'agentteams-import -humans' "${REC}" "stop-after no import"
assert_clean_docker "stop-after backup"
cp "${REC}" "${TMP}/rec-stop"
run_case legacy_on migrate-auto --apply --yes --maintenance-ack --run-dir "${STOP}" \
    --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "stop-after resume rc"
assert_contains 'step backup: checkpoint verified' "${OUT}" "stop-after resume backup skipped"
assert_contains 'step import: done' "${OUT}" "stop-after resume import done"
assert_contains '"status": "done"' "${STOP}/state.json" "stop-after resume done"
assert_eq "$(grep -c 'agentteams-kine-backup -source' "${REC}")" "0" "stop-after resume no second kine backup"
assert_eq "$(grep -cF -- '--single-transaction' "${REC}")" "0" "stop-after resume no second DB dump"
assert_clean_docker "stop-after resume"

# ============================================================================
# 12. EA native import + loop allow flag
# ============================================================================
EA="${TMP}/ea"
run_case ea_legacy migrate-auto --apply --yes --maintenance-ack --run-dir "${EA}" --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "EA legacy rc"
assert_contains '"import_ea_apply_ran": true' "${EA}/reports/import.json" "EA apply ran"
assert_contains '"import_ea_created": 1' "${EA}/reports/import.json" "EA created"
assert_contains 'agentteams-ea-import -export-dir' "${REC}" "EA import invoked"
assert_contains 'agentteams-ea-import -export-dir .* -apply' "${REC}" "EA import apply invoked"
assert_contains '"status": "done"' "${EA}/state.json" "EA legacy done"
assert_clean_docker "EA legacy"

# loops present + --allow-unmigrated-loops: import/verify continue, KINE=on done
LOOPS2="${TMP}/loops-allowed"
run_case loops migrate-auto --apply --yes --maintenance-ack --run-dir "${LOOPS2}" \
    --skip-rooms --skip-corpus --allow-unmigrated-loops
assert_eq "${RC}" "0" "loops allowed kine=on rc"
assert_contains '"status": "done"' "${LOOPS2}/state.json" "loops allowed done"
assert_contains 'loops=1' "${OUT}" "loops allowed recorded"
assert_clean_docker "loops allowed kine=on"

# loops present + --allow-unmigrated-loops + kine=off: cutover stays blocked
run_case loops migrate-auto --apply --yes --maintenance-ack --run-dir "${TMP}/loops-koff" \
    --skip-rooms --skip-corpus --allow-unmigrated-loops --kine=off
assert_eq "${RC}" "3" "loops allowed kine=off rc"
assert_contains 'KINE=off cutover is refused' "${OUT}" "loops allowed kine=off message"
[ ! -e "${TMP}/loops-koff/cutover/cutover.env" ] || fail "loops+kine=off must not write cutover.env"
assert_clean_docker "loops allowed kine=off"

# ============================================================================
# 13. upgrade composite
# ============================================================================
UDRY="${TMP}/upgrade-dry"
run_case already upgrade --dry-run --run-dir "${UDRY}" --skip-rooms
assert_eq "${RC}" "0" "upgrade dry rc"
assert_contains 'upgrade plan (read-only)' "${OUT}" "upgrade dry plan"
assert_contains 'migrate-auto --dry-run' "${OUT}" "upgrade dry chain"
assert_not_contains 'agentteams-kine-backup -source' "${REC}" "upgrade dry no backup"
if grep -qE '^(create|run|rename) ' "${REC}"; then fail "upgrade dry must not rebuild the controller"; fi
assert_contains '"mode": "dry-run"' "${UDRY}/state.json" "upgrade dry chain mode"
assert_clean_docker "upgrade dry"

UAPPLY="${TMP}/upgrade-apply"
run_case upgrade_legacy upgrade --yes --maintenance-ack --run-dir "${UAPPLY}" --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "upgrade apply rc"
assert_contains 'step 1/3 preflight + M0 backup' "${OUT}" "upgrade apply step 1"
assert_contains 'step 2/3 skipped' "${OUT}" "upgrade apply step 2 skipped"
assert_contains 'step 3/3 migrate-auto' "${OUT}" "upgrade apply step 3"
assert_contains '"status": "done"' "${UAPPLY}/state.json" "upgrade apply done"
assert_contains 'step backup: done' "${OUT}" "upgrade apply backup done"
assert_contains 'step import: done' "${OUT}" "upgrade apply import done"
assert_contains 'step verify: done' "${OUT}" "upgrade apply verify done"
assert_contains 'agentteams-kine-backup -source' "${REC}" "upgrade apply backup ran"
assert_contains 'agentteams-export -controller' "${REC}" "upgrade apply export ran"
assert_contains 'agentteams-verify -export-dir' "${REC}" "upgrade apply verify ran"
assert_clean_docker "upgrade apply"

# rerun the same upgrade run-dir is already-done and does not redo M0/import
run_case upgrade_legacy upgrade --yes --maintenance-ack --run-dir "${UAPPLY}" --skip-rooms --skip-corpus
assert_eq "${RC}" "0" "upgrade rerun rc"
assert_contains 'already-done' "${OUT}" "upgrade rerun already-done"
assert_eq "$(grep -c 'agentteams-kine-backup -source' "${REC}")" "0" "upgrade rerun no backup"
assert_eq "$(grep -c 'agentteams-import -humans' "${REC}")" "0" "upgrade rerun no import"
assert_clean_docker "upgrade rerun"

# upgrade without --maintenance-ack is rejected before any docker call
: > "${REC}"
run_case upgrade_legacy upgrade --yes --run-dir "${TMP}/upgrade-noack"
assert_eq "${RC}" "2" "upgrade noack rc"
assert_contains '--maintenance-ack' "${OUT}" "upgrade noack message"
assert_eq "$(wc -l < "${REC}" | tr -d ' ')" "0" "upgrade noack no docker calls"

# ============================================================================
# 14. --json purity
# ============================================================================
: > "${REC}"
preset fresh
STUB_SCENARIO=fresh bash "${UPGRADE}" migrate-auto --dry-run --json --run-dir "${TMP}/json-fresh" --skip-rooms > "${TMP}/json.out" 2> "${TMP}/json.err"
RC=$?
assert_eq "${RC}" "0" "json rc"
first="$(head -c 1 "${TMP}/json.out")"
assert_eq "${first}" "{" "json stdout starts with object"
assert_json "${TMP}/json.out" "json stdout"
assert_contains '"status": "done"' "${TMP}/json.out" "json stdout state"
assert_contains 'migration chain done' "${TMP}/json.err" "json logs on stderr"

echo "PASS test-upgrade-auto-migration ($(grep -c '^run_case ' "${BASH_SOURCE[0]}") scenarios)"
