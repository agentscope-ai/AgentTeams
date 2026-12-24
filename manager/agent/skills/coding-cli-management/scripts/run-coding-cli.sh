#!/bin/bash
# Execute an AI coding CLI tool in a given workspace
# Usage: run-coding-cli.sh --cli <tool> --workspace <dir> --prompt-file <file> [--timeout <secs>]
#        [--model <name>] [--allowed-tools <csv>] [--allowed-mcp <csv>] [--safe-mode] [--bare] [--json-file <path>]
#        [--approval-mode <tier>] [--max-wall-time <val>]
#        [--task-dir <dir>] [--processor <name>] [--run-id <id>] [--worker <name>]
# (governance flags apply to the qwen runner; other runners warn and ignore them)

set -e

# Coding-CLI home: QwenPaw only persists QWENPAW_WORKING_DIR (/app/working)
# plus .backups/.secret — so use it as HOME for the CLI there. OpenClaw/Hermes
# have no QWENPAW_WORKING_DIR; their $HOME is the MinIO-synced agent home.
_orig_home="${HOME:-}"
if [ -n "${QWENPAW_WORKING_DIR:-}" ]; then
    HOME="$QWENPAW_WORKING_DIR"
    export HOME
    if [ -n "$_orig_home" ] && [ -f "$_orig_home/.gitconfig" ] && [ -z "${GIT_CONFIG_GLOBAL:-}" ]; then
        GIT_CONFIG_GLOBAL="$_orig_home/.gitconfig"
        export GIT_CONFIG_GLOBAL
    fi
fi
_cli_prefix="${AGENTTEAMS_CODING_CLI_PREFIX:-${QWENPAW_WORKING_DIR:-$HOME}/.coding-cli}"
if [ -d "$_cli_prefix/bin" ]; then
    PATH="$_cli_prefix/bin:$PATH"
    export PATH
fi

cli=""
workspace=""
prompt_file=""
# Default wall-clock bound for an unattended run. Field data (delegated
# coding runs) shows hour-plus runs are normal, not the tail — size for the
# long tail, not the common case.
timeout_secs=3600
g_model=""
g_allowed_tools=""
g_allowed_mcp=""
g_safe_mode=0
g_bare=0
g_json_file=""
# Execution boundary (qwen only): approval tier (plan/default/auto-edit/auto/
# yolo) and native wall budget (qwen formats: 90/30s/5m/1h/1.5h). Both resolve
# per-run flag > config (approval_mode / max_wall_time) > default (yolo / unset).
g_approval_mode=""
g_max_wall_time=""
# .processing guard: task root (where the marker lives — see task-coordination
# create/check/remove-processing-marker.sh) and this run's processor identity.
# Ownership requires both the processor name and the unique run ID used when
# creating your marker. A shared processor name alone cannot identify your run.
g_task_dir=""
g_processor=""
g_run_id=""
# The worker this coding task serves (passed by the delegating agent, who
# knows it from the coding-request). Recorded in runs.jsonl only; the run's
# own container identity is the AGENTTEAMS_WORKER_NAME env var (runner).
g_worker=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --cli)         cli="$2";         shift 2 ;;
        --workspace)   workspace="$2";   shift 2 ;;
        --prompt-file) prompt_file="$2"; shift 2 ;;
        --timeout)     timeout_secs="$2"; shift 2 ;;
        --model)       g_model="$2";       shift 2 ;;
        --allowed-tools) g_allowed_tools="$2"; shift 2 ;;
        --allowed-mcp) g_allowed_mcp="$2"; shift 2 ;;
        --safe-mode)   g_safe_mode=1;      shift ;;
        --bare)        g_bare=1;           shift ;;
        --json-file)   g_json_file="$2";   shift 2 ;;
        --approval-mode) g_approval_mode="$2"; shift 2 ;;
        --max-wall-time) g_max_wall_time="$2"; shift 2 ;;
        --task-dir)    g_task_dir="$2";    shift 2 ;;
        --processor)   g_processor="$2";   shift 2 ;;
        --run-id)      g_run_id="$2";      shift 2 ;;
        --worker)      g_worker="$2";      shift 2 ;;
        *) echo "Unknown argument: $1" >&2; exit 1 ;;
    esac
done

if [ -z "$cli" ] || [ -z "$workspace" ] || [ -z "$prompt_file" ]; then
    echo "Usage: $0 --cli <tool> --workspace <dir> --prompt-file <file> [--timeout <secs>]" >&2
    exit 1
fi

if [ ! -f "$prompt_file" ]; then
    echo "Prompt file not found: $prompt_file" >&2
    exit 1
fi

if [ ! -d "$workspace" ]; then
    echo "Workspace directory not found: $workspace" >&2
    exit 1
fi

# ── The run's artifacts: one transcript + one record ────────────────────────
# The run is identified from here on: it owns a transcript (the log the CLI
# tees into, or the diagnostic prose when a pre-flight guard refuses the run)
# and one appended runs.jsonl line naming that transcript. EVERY exit path
# below finalizes both. The read API enumerates transcripts, so an outcome
# recorded in the index without a transcript would be invisible — a blocked
# attempt must leave a readable artifact, not just metadata.
started_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
log_dir="$workspace/coding-cli-logs"
if ! mkdir -p "$log_dir"; then
    echo "[run-coding-cli] ERROR: cannot create the run-log directory '${log_dir}' — no run was started." >&2
    exit 1
fi
runs_jsonl="$log_dir/runs.jsonl"

# claim_transcript fixes this run's transcript path. The create is exclusive
# (noclobber) so a transcript from the same wall-clock second is never
# clobbered — the run that holds the task is exactly the one a blocked
# attempt collides with. ONLY an existing name counts as a collision: the
# candidate then steps FORWARD one second at a time, so a burst of runs within
# one second each gets its own transcript. Any other create failure (read-only
# or unwritable directory, full disk) refuses the run at once with a visible
# diagnostic instead of retrying: a retry loop here would sit before the
# pre-flight guards and outside the CLI timeout, so --timeout could not bound
# it. The attempt cap is a safety net only (a monotonic step terminates on its
# own; the cap guards against a pathological clock).
claim_transcript() {
    local epoch attempts=0
    epoch=$(date +%s)
    timestamp=$(date +%Y%m%d-%H%M%S)
    while true; do
        run_name="run-${timestamp}.log"
        log_file="$log_dir/${run_name}"
        # The read API only enumerates run-YYYYMMDD-HHMMSS.log, so never claim
        # a name outside that shape: a clock/date that cannot produce one would
        # otherwise leave a transcript no reader (and no index lookup) can see.
        if [[ ! "${run_name}" =~ ^run-[0-9]{8}-[0-9]{6}\.log$ ]]; then
            echo "[run-coding-cli] ERROR: unusable run transcript name '${run_name}' — the clock/date" >&2
            echo "[run-coding-cli] produced a stamp that run-YYYYMMDD-HHMMSS.log cannot match, so no" >&2
            echo "[run-coding-cli] reader could enumerate it. No run was started." >&2
            exit 1
        fi
        if ( set -C; : > "$log_file" ) 2>/dev/null; then
            return 0
        fi
        if [ ! -e "$log_file" ]; then
            echo "[run-coding-cli] ERROR: cannot create the run transcript '${log_file}'." >&2
            echo "[run-coding-cli] The coding-cli-logs directory must be writable — a read-only" >&2
            echo "[run-coding-cli] filesystem, directory permissions or a full disk blocks this run." >&2
            echo "[run-coding-cli] No run was started; fix the directory and retry." >&2
            exit 1
        fi
        attempts=$(( attempts + 1 ))
        if [ "$attempts" -ge 64 ]; then
            echo "[run-coding-cli] ERROR: no free run transcript name in '${log_dir}' after" >&2
            echo "[run-coding-cli] ${attempts} same-second collisions — refusing to run." >&2
            exit 1
        fi
        epoch=$(( epoch + 1 ))
        timestamp=$(date -d "@${epoch}" +%Y%m%d-%H%M%S)
    done
}
claim_transcript

# Open the transcript with the run metadata header so the log itself records
# which workspace/prompt/timeout this run used — for every exit path below,
# a blocked attempt included.
echo "[run-coding-cli] cli=$cli workspace=$workspace prompt_file=$prompt_file timeout=${timeout_secs}s" | tee -a "$log_file"
echo "[run-coding-cli] Log: $log_file"

# The script's exit code -> the recorded status (the two-guard 125s are
# "blocked, retry later"; 124 is the outer timeout; anything else failed).
status_of_exit() {
    case "$1" in
        0)   echo "ok" ;;
        124) echo "timeout" ;;
        125) echo "blocked" ;;
        *)   echo "failed" ;;
    esac
}

# fail_run <status> <reason> <exit_code> <message line>...
# Finalize a refusing/failing exit: the diagnostic lands in the transcript AND
# on stderr (so the run explains itself both in storage and to the caller),
# then the record is appended and the script exits with that code.
fail_run() {
    local rec_status="$1" rec_reason="$2" rec_exit="$3"
    shift 3
    local line
    for line in "$@"; do
        # Best-effort: the run's exit code must not depend on the log write.
        echo "$line" | tee -a "$log_file" >&2 || true
    done
    append_run_record "$rec_status" "$rec_reason" "$rec_exit"
    exit "$rec_exit"
}

# append_run_record <status> <reason> <exit_code>
# Empty values are omitted (aligned with the API's omitempty contract).
# Best-effort: a metadata failure must never change the run's outcome, so
# every step degrades and the function always returns 0.
append_run_record() {
    local rec_status="$1" rec_reason="$2" rec_exit="$3"
    command -v python3 >/dev/null 2>&1 || return 0
    local ended_at log_bytes="" prompt_sha="" prompt_summary=""
    ended_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    if [ -f "$log_file" ]; then
        log_bytes=$(wc -c < "$log_file" 2>/dev/null | tr -d '[:space:]') || log_bytes=""
    fi
    if [ -f "$prompt_file" ]; then
        prompt_sha=$(sha256sum "$prompt_file" 2>/dev/null | awk '{print $1}') || prompt_sha=""
        prompt_summary=$(head -c 200 "$prompt_file" 2>/dev/null | tr '\n\r' '  ' | sed -e 's/[[:space:]]*$//') || prompt_summary=""
    fi
    RUN_REC_RUN="$run_name" RUN_REC_CLI="$cli" RUN_REC_WORKER="$g_worker" \
    RUN_REC_RUNNER="${AGENTTEAMS_WORKER_NAME:-}" RUN_REC_STATUS="$rec_status" \
    RUN_REC_REASON="$rec_reason" RUN_REC_EXIT_CODE="$rec_exit" \
    RUN_REC_TIMEOUT_SECS="$timeout_secs" RUN_REC_STARTED_AT="$started_at" \
    RUN_REC_ENDED_AT="$ended_at" RUN_REC_LOG_BYTES="$log_bytes" \
    RUN_REC_PROMPT_FILE="$prompt_file" RUN_REC_PROMPT_SHA256="$prompt_sha" \
    RUN_REC_PROMPT_SUMMARY="$prompt_summary" \
    RUN_REC_JSON_FILE="$g_json_file" \
    python3 -c '
import json, os
e = os.environ
def opt(k):
    v = e.get("RUN_REC_" + k, "")
    return v if v != "" else None
rec = {"v": 1, "run": e["RUN_REC_RUN"], "cli": e["RUN_REC_CLI"]}
for k in ("WORKER", "RUNNER", "STATUS", "REASON"):
    v = opt(k)
    if v is not None:
        rec[k.lower()] = v
rec["exit_code"] = int(e["RUN_REC_EXIT_CODE"])
rec["timeout_secs"] = int(e["RUN_REC_TIMEOUT_SECS"])
rec["started_at"] = e["RUN_REC_STARTED_AT"]
rec["ended_at"] = e["RUN_REC_ENDED_AT"]
v = opt("LOG_BYTES")
if v is not None:
    rec["log_bytes"] = int(v)
for k in ("PROMPT_FILE", "PROMPT_SHA256", "PROMPT_SUMMARY"):
    v = opt(k)
    if v is not None:
        rec[k.lower()] = v
v = opt("JSON_FILE")
if v is not None:
    rec["json_file"] = v
print(json.dumps(rec, ensure_ascii=False))
' >> "$runs_jsonl" 2>/dev/null || true
    return 0
}

# Pre-flight guard: a .processing marker at the TASK ROOT means another
# operation holds the task. The marker lives at <task-root>/.processing (see
# task-coordination create/check/remove-processing-marker.sh) — NOT in the
# workspace (the workspace is <task-root>/workspace), so we must check the
# task root. You can pass through your own marker only when BOTH the processor
# and its non-empty run ID match. Active legacy markers without run IDs also
# block execution. An expired marker is ignored (matches check-processing-marker.sh
# TTL). Prompt discipline drops (small models skip the SKILL's check — the
# 10-10 QC git-write incident is the standing evidence), so this hard-fails in
# code before the CLI is invoked: exit 125 is the "blocked, retry later"
# contract (same code as the missing-CLI guard).
task_dir="${g_task_dir:-$(dirname "$workspace")}"
marker_file="${task_dir}/.processing"
if [ -f "$marker_file" ]; then
    marker_processor=$(jq -r '.processor // "unknown"' "$marker_file" 2>/dev/null || echo "unknown")
    marker_run_id=$(jq -r '.run_id // empty' "$marker_file" 2>/dev/null || true)
    marker_expires=$(jq -r '.expires_at // empty' "$marker_file" 2>/dev/null || true)
    marker_expired=false
    if [ -n "$marker_expires" ]; then
        if exp_epoch=$(date -d "$marker_expires" +%s 2>/dev/null); then
            [ "$(date -u +%s)" -ge "$exp_epoch" ] && marker_expired=true
        fi
    fi
    if ! $marker_expired && { [ -z "$g_processor" ] || [ "$marker_processor" != "$g_processor" ] || [ -z "$g_run_id" ] || [ "$marker_run_id" != "$g_run_id" ]; }; then
        fail_run blocked marker-conflict 125 \
            "[run-coding-cli] ERROR: ${marker_file} is held by '${marker_processor}'" \
            "[run-coding-cli] and does not match this run's ownership — a conflicting" \
            "[run-coding-cli] operation is in progress. Refusing to run; retry after the holder" \
            "[run-coding-cli] removes the marker or it expires."
    fi
    # Expired marker, or matching processor AND run ID -> proceed.
fi

# Pre-flight: the configured CLI binary must be available. `stepcode` is the
# logical runner name; StepFun Step Code installs `step`, either on PATH or
# directly under STEP_INSTALL_DIR (default ~/.stepcode/bin; the official
# installer writes ${INSTALL_DIR}/step). The agent dir
# (STEP_CODING_AGENT_DIR) holds agent state and is NOT the install dir.
# All other runners use their own name as the binary.
cli_bin="$cli"
if [ "$cli" = "stepcode" ]; then
    # Env overrides follow the official .trim() semantics (Unicode whitespace
    # + BOM); jq is already required to parse the stepcode argv contract.
    stepcode_trim_env() {
        local v="${1:-}"
        [ -n "$v" ] || { printf ''; return 0; }
        if command -v jq >/dev/null 2>&1; then
            printf '%s' "$v" | jq -Rsr 'gsub("^[\\s\uFEFF]+|[\\s\uFEFF]+$";"")'
            return 0
        fi
        v="${v#"${v%%[![:space:]]*}"}"
        v="${v%"${v##*[![:space:]]}"}"
        printf '%s' "$v"
    }
    step_install_dir="$(stepcode_trim_env "${STEP_INSTALL_DIR:-}")"
    [ -n "$step_install_dir" ] || step_install_dir="${HOME}/.stepcode/bin"
    while [ "${#step_install_dir}" -gt 1 ] && [ "${step_install_dir%/}" != "$step_install_dir" ]; do
        step_install_dir="${step_install_dir%/}"
    done
    cli_bin="step"
    if ! command -v step >/dev/null 2>&1; then
        if [ -x "${step_install_dir}/step" ]; then
            cli_bin="${step_install_dir}/step"
        fi
    fi
fi
# The worker image bakes in the default Qwen Code CLI (worker/Dockerfile,
# QWEN_CODE_VERSION), so a plain container recreation keeps it. A missing
# binary here means the image does not carry this CLI (or it was uninstalled):
# install/upgrade via POST /api/v1/workers/{name}/coding-cli/$cli/install and
# retry. Auth settings live in the agent home; probe the settings endpoint
# after a recreation.
if ! command -v "$cli_bin" >/dev/null 2>&1; then
    fail_run blocked cli-missing 125 \
        "[run-coding-cli] ERROR: coding CLI '$cli' is configured but its binary ('$cli_bin') is not on PATH" \
        "[run-coding-cli] and was not found under its data directory." \
        "[run-coding-cli] The worker image bakes in Qwen Code (QWEN_CODE_VERSION);" \
        "[run-coding-cli] another CLI/version is not in this image. Install/upgrade via" \
        "[run-coding-cli] POST /api/v1/workers/{name}/coding-cli/$cli/install, then retry." \
        "[run-coding-cli] Auth settings live in the agent home — probe settings after a" \
        "[run-coding-cli] recreation and re-apply if the probe shows them missing."
fi

# Governance flags are defined by the qwen runner; other runners have no
# equivalent surface, so warn and ignore rather than fail the run.
if [ "$cli" != "qwen" ] && { [ -n "$g_model" ] || [ -n "$g_allowed_tools" ] || [ -n "$g_allowed_mcp" ] || [ "$g_safe_mode" = "1" ] || [ "$g_bare" = "1" ] || [ -n "$g_json_file" ] || [ -n "$g_approval_mode" ] || [ -n "$g_max_wall_time" ]; }; then
    echo "[run-coding-cli] note: governance flags (--model/--allowed-tools/--allowed-mcp/--safe-mode/--bare/--json-file/--approval-mode/--max-wall-time) are qwen-specific and were ignored for cli=$cli" >&2
fi

# Optional per-runner budget/boundary fields from the delegating agent's
# control config. The HOME override above moves HOME to the persisted
# runtime home (CLI installation and auth belong there); the control
# config belongs to the delegating agent, so its default path is resolved
# against the ORIGINAL home captured before that override — otherwise an
# existing config in the original home would be hidden by the move.
# Backward compatible: a config created in the effective (persisted) home
# after the move is still honoured when the original home has none.
# Override with CODING_CLI_CONFIG for tests. Only the qwen case consumes
# these today; absent/0/false -> no extra flags.
if [ -n "${CODING_CLI_CONFIG:-}" ]; then
    config_file="$CODING_CLI_CONFIG"
elif [ -n "${_orig_home:-}" ] && [ -f "${_orig_home}/coding-cli-config.json" ]; then
    config_file="${_orig_home}/coding-cli-config.json"
elif [ -f "${HOME}/coding-cli-config.json" ]; then
    config_file="${HOME}/coding-cli-config.json"
else
    config_file="${_orig_home:-$HOME}/coding-cli-config.json"
fi
max_session_turns=""
sandbox_setting=""
approval_mode_setting=""
max_wall_time_setting=""
if command -v jq >/dev/null 2>&1 && [ -f "${config_file}" ]; then
    max_session_turns=$(jq -r '.max_session_turns // empty' "${config_file}" 2>/dev/null || true)
    sandbox_setting=$(jq -r '.sandbox // empty' "${config_file}" 2>/dev/null || true)
    approval_mode_setting=$(jq -r '.approval_mode // empty' "${config_file}" 2>/dev/null || true)
    max_wall_time_setting=$(jq -r '.max_wall_time // empty' "${config_file}" 2>/dev/null || true)
fi

cd "$workspace"

# ── stepcode runner helpers (fail-closed contract) ─────────────────────────
# The stepcode branch guesses no flag, so it needs a real argv decoder and a
# single argv logger that masks credentials. Both are used only by that
# branch today; any future argv logging must go through redact_argv().

# is_sensitive_name <name>: true when a flag/assignment name can carry a
# credential value. Matching is case-insensitive and deliberately broad:
# key/token/secret/pass/auth/credential/header/cookie (a header value can be
# "Authorization: Bearer <token>"), plus pat/bearer and the short -k/-h/-H.
is_sensitive_name() {
    local name
    name="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
    case "$name" in
        *key*|*token*|*secret*|*pass*|*auth*|*credential*) return 0 ;;
        *header*|*cookie*) return 0 ;;
        pat|bearer|k|h) return 0 ;;
    esac
    return 1
}

# has_non_space <value>: true when the value contains a non-whitespace
# character. jq 1.6's `-e` exits 0 with NO output for whitespace-only input,
# so a whitespace value would otherwise decode to an empty argv and read as an
# explicit `[]`; callers test this BEFORE parsing.
has_non_space() {
    case "$1" in
        *[![:space:]]*) return 0 ;;
    esac
    return 1
}

# prompt_has_content <file>: false for a missing/unreadable/empty file and for
# content that is whitespace-only after the official .trim() (Unicode
# whitespace + BOM). `step -p` with empty stdin exits 0 without running the
# model, so the stepcode preflight must reject that before invoking it.
prompt_has_content() {
    local f="$1"
    [ -f "$f" ] && [ -r "$f" ] || return 1
    if command -v jq >/dev/null 2>&1; then
        jq -Rse 'test("[^\\s\uFEFF]")' "$f" >/dev/null 2>&1
        return $?
    fi
    LC_ALL=C grep -q '[^[:space:]]' "$f" >/dev/null 2>&1
}

# redact_argv <argv...>: THE argv logger. Prints the args space-joined with
# credential-bearing values masked. Covered forms:
#   --flag VALUE / -k VALUE   the following token is masked
#   --flag=VALUE / -k=VALUE   the part after '=' is masked
#   NAME=VALUE                the value is masked for ANY assignment name
#   --api-keyVALUE / -kVALUE  the glued value is masked (including a value
#                             that itself starts with a sensitive word, e.g.
#                             --api-keySECRET or -KSECRET)
# Names match case-insensitively: key/token/secret/pass/auth/credential/
# header/cookie (header values commonly carry "Authorization: Bearer ..."),
# plus pat/bearer and the short -k/-K/-h/-H. A sensitive flag followed by
# another flag is treated as a malformed value and keeps masking until a
# non-flag token, so the real value cannot trail into the log. The caller
# substitutes the prompt with "<prompt>". Every log line that records argv
# must use this function (coding-cli-logs/ is mirrored to shared storage).
# Not covered: credential text inside the CLI's own stdout/stderr.
redact_argv() {
    local out="" arg body lower dashes prefix idx end rest word masked
    local first_idx first_end mask_next=0
    for arg in "$@"; do
        if [ "$mask_next" = "1" ]; then
            out="${out} ***"
            case "$arg" in
                -*) mask_next=1 ;;
                *)  mask_next=0 ;;
            esac
            continue
        fi
        case "$arg" in
            -*=*)
                body="${arg%%=*}"
                body="${body#-}"; body="${body#-}"
                if is_sensitive_name "$body"; then
                    out="${out} ${arg%%=*}=***"
                else
                    out="${out} ${arg}"
                fi
                continue
                ;;
        esac
        case "$arg" in
            -*)
                dashes="-"
                body="${arg#-}"
                case "$body" in
                    -*) dashes="--"; body="${body#-}" ;;
                esac
                lower="$(printf '%s' "$body" | tr '[:upper:]' '[:lower:]')"
                # Earliest sensitive-word match (longest word at that index):
                # "password" must win over "pass", and in a glued value such
                # as --api-keySECRET the FIRST match (key) marks where the
                # flag name ends, so the trailing value is still masked.
                masked=0
                first_idx=-1
                first_end=0
                for word in credential password passphrase passwd header cookie secret token auth key pass pat bearer; do
                    case "$lower" in
                        *"$word"*) ;;
                        *) continue ;;
                    esac
                    prefix="${lower%%"$word"*}"
                    idx=${#prefix}
                    end=$((idx + ${#word}))
                    if [ "$first_idx" -lt 0 ] \
                        || [ "$idx" -lt "$first_idx" ] \
                        || { [ "$idx" -eq "$first_idx" ] && [ "$end" -gt "$first_end" ]; }; then
                        first_idx=$idx
                        first_end=$end
                    fi
                done
                # Short -k/-K glued value, including a value that itself starts
                # with another sensitive word (-KSECRET, -ksecretABC).
                if [ "$dashes" = "-" ] && [ "${lower:0:1}" = "k" ] && [ "${#body}" -gt 1 ]; then
                    if [ "$first_idx" -gt 0 ]; then
                        out="${out} ${dashes}${body:0:1}***"
                        continue
                    fi
                    if [ "$first_idx" -lt 0 ]; then
                        case "${body:1}" in
                            [A-Za-z0-9]*)
                                out="${out} ${dashes}k***"
                                case "${body:1}" in
                                    [a-z]*) mask_next=1 ;;
                                esac
                                continue
                                ;;
                        esac
                    fi
                fi
                if [ "$first_idx" -ge 0 ] && [ "$first_end" -lt "${#body}" ]; then
                    rest="${body:first_end}"
                    case "$rest" in
                        [-_.]*)
                            : # part of the flag name
                            ;;
                        *)
                            out="${out} ${dashes}${body:0:first_end}***"
                            masked=1
                            # A lowercase remainder is ambiguous (name tail
                            # vs glued value): keep masking the next token.
                            case "$rest" in
                                [a-z]*) mask_next=1 ;;
                            esac
                            ;;
                    esac
                fi
                if [ "$masked" = "1" ]; then
                    continue
                fi
                if is_sensitive_name "$body"; then
                    out="${out} ${arg}"
                    mask_next=1
                else
                    out="${out} ${arg}"
                fi
                ;;
            *=*)
                # Bare NAME=VALUE (env-style) in argv: mask the value for any
                # assignment name, so an unanticipated credential variable
                # cannot leak.
                out="${out} ${arg%%=*}=***"
                ;;
            *)
                out="${out} ${arg}"
                ;;
        esac
    done
    printf '%s' "${out# }"
}

# escape_log_text <text>: render control characters as escapes so an argv
# value cannot break the single transcript line (log-injection surface).
escape_log_text() {
    local s="$1"
    s="${s//$'\n'/\\n}"
    s="${s//$'\r'/\\r}"
    s="${s//$'\t'/\\t}"
    printf '%s' "$s"
}

# now_ms: wall-clock milliseconds, used to tell a real --kill-after SIGKILL
# (the process outlived timeout_secs + kill_after) from an unrelated 137
# (OOM, external kill, the CLI killing itself).
now_ms() {
    local t
    t=$(date +%s%3N 2>/dev/null)
    case "$t" in
        ''|*[!0-9]*) echo $(( $(date +%s) * 1000 )) ;;
        *) printf '%s' "$t" ;;
    esac
}

# parse_json_argv <json> <array-name>: decode a JSON array of strings into the
# named array. NUL-delimited decoding preserves spaces, quotes and newlines
# verbatim — no eval and no IFS field splitting. Returns 1 for invalid
# JSON/shape, 2 when jq is unavailable.
parse_json_argv() {
    local json="$1" target="$2" item valid
    local -n out="$target"
    out=()
    command -v jq >/dev/null 2>&1 || return 2
    valid=$(jq -e 'type == "array" and all(.[]; type == "string" and (explode | any(. == 0) | not))' <<<"$json" 2>/dev/null) || return 1
    [ "$valid" = "true" ] || return 1
    while IFS= read -r -d '' item; do
        out+=("$item")
    done < <(jq -j '.[] | (. + "\u0000")' <<<"$json")
    return 0
}

case "$cli" in
    claude)
        timeout "$timeout_secs" claude -p "$(cat "$prompt_file")" \
            --dangerously-skip-permissions --output-format text 2>&1 | tee -a "$log_file"
        exit_code=${PIPESTATUS[0]}
        ;;
    gemini)
        timeout "$timeout_secs" gemini -p "$(cat "$prompt_file")" -y 2>&1 | tee -a "$log_file"
        exit_code=${PIPESTATUS[0]}
        ;;
    qodercli)
        timeout "$timeout_secs" qodercli -p "$(cat "$prompt_file")" \
            --yolo -w "$workspace" 2>&1 | tee -a "$log_file"
        exit_code=${PIPESTATUS[0]}
        ;;
    qwen)
        # qwen has no workspace flag (verified through qwen 0.25.0); its workspace is the
        # process cwd, so pin the run to $workspace explicitly.
        cd "$workspace"
        # Execution boundary (see SKILL.md "Execution boundary"): approval
        # tier and native wall budget, each resolving per-run flag > config
        # field > default. Defaults are byte-compatible with the pre-boundary
        # wrapper (yolo, no wall flag), so an unchanged caller gets an
        # identical qwen argv. Only yolo and plan are usable in a
        # non-interactive one-shot run — default/auto-edit/auto route
        # would-ask calls to an approver that is never present headless, so
        # the run would stall; they are deliberately not a default here.
        approval_mode="${g_approval_mode:-${approval_mode_setting}}"
        if [ -z "${approval_mode}" ]; then
            approval_mode="yolo"
        fi
        case "${approval_mode}" in
            plan|default|auto-edit|auto|yolo) ;;
            *)
                if [ -n "${g_approval_mode}" ]; then
                    approval_source="[run-coding-cli] source: --approval-mode"
                else
                    approval_source="[run-coding-cli] source: approval_mode in ${config_file}"
                fi
                fail_run failed invalid-approval-mode 1 \
                    "[run-coding-cli] ERROR: invalid approval mode '${approval_mode}'" \
                    "${approval_source}" \
                    "[run-coding-cli] Valid values: plan, default, auto-edit, auto, yolo"
                ;;
        esac
        max_wall_time="${g_max_wall_time:-${max_wall_time_setting}}"
        # Optional budget flags from the config (see "Config File" in
        # SKILL.md): max_session_turns -> --max-session-turns N (absent/0
        # = omit); sandbox: true -> --sandbox (Docker-backed, requires
        # docker at the execution site). No other runner consumes these.
        qwen_args=()
        if [ "${approval_mode}" = "yolo" ]; then
            qwen_args+=(--yolo)
        else
            qwen_args+=(--approval-mode "${approval_mode}")
        fi
        # Native wall budget (qwen value formats: 90/30s/5m/1h/1.5h); an
        # over-budget qwen run aborts with exit 55. The outer --timeout above
        # remains the hard backstop for every runner.
        if [ -n "${max_wall_time}" ]; then
            qwen_args+=(--max-wall-time "${max_wall_time}")
        fi
        if [ -n "${max_session_turns}" ] && [ "${max_session_turns}" != "0" ]; then
            qwen_args+=(--max-session-turns "${max_session_turns}")
        fi
        if [ "${sandbox_setting}" = "true" ]; then
            qwen_args+=(--sandbox)
        fi
        # Governance passthrough (delegating agent's per-run control surface):
        # --model <name>       per-run model override (two-tier model control)
        # --allowed-tools <csv> tool allowlist (code-level permission boundary)
        # --allowed-mcp <csv>   MCP server allowlist (scenario isolation)
        # --safe-mode / --bare  clean / minimal config loading
        # (--approval-mode / --max-wall-time are resolved above — they carry
        #  config-backed defaults, so they are not plain passthroughs.)
        if [ -n "${g_model}" ]; then
            qwen_args+=(-m "${g_model}")
        fi
        if [ -n "${g_allowed_tools}" ]; then
            qwen_args+=(--allowed-tools "${g_allowed_tools}")
        fi
        if [ -n "${g_allowed_mcp}" ]; then
            qwen_args+=(--allowed-mcp-server-names "${g_allowed_mcp}")
        fi
        if [ "${g_safe_mode}" = "1" ]; then
            qwen_args+=(--safe-mode)
        fi
        if [ "${g_bare}" = "1" ]; then
            qwen_args+=(--bare)
        fi
        # --json-file: the wrapper's external contract is "the run ends with
        # a parseable JSON audit file at <path>". Measured 2026-10-30 with
        # the real CLI (headless one-shot, isolated HOME with a working
        # ~/.qwen/settings.json): NO published qwen writes the native
        # --json-file file — 0.24.7, 0.25.0, 0.25.1 and 0.25.2 all exit 0
        # and produce no file (--yolo and -o json change nothing), matching
        # the previously known 0.25.3 and 0.26.3; 0.25.1/0.25.2 --help
        # already describe --json-file as dual output (TUI renders on
        # stdout, JSON events go to the file) that never lands headless.
        # The capture branch is therefore the DEFAULT for every version,
        # and the pass-through is reachable only through an explicit
        # operator override (CODING_CLI_JSON_BOUNDARY) pinning an older
        # CLI — a branch with no supported version, whose post-run
        # assertion fails loudly (JSON-FILE-DRIFT) when the file does not
        # land:
        #   json-out : -o json (the stdout event array — NOT stream-json)
        #              and the wrapper captures the file itself; stderr is
        #              diverted so the captured JSON stays pure. Default
        #              for every version, including one the detection
        #              probe cannot read.
        #   legacy   : original passthrough — the CLI itself writes the
        #              file. Reached only when CODING_CLI_JSON_BOUNDARY is
        #              set and the detected version sorts below it (or
        #              detection fails with the override set).
        json_branch="none"
        qwen_version=""
        json_cap_tmp=""
        if [ -n "${g_json_file}" ]; then
            qwen_version="$(qwen --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1)" || true
            if [ -z "${CODING_CLI_JSON_BOUNDARY:-}" ]; then
                # No explicit boundary override: capture is the default
                # for every version (see the measured facts above).
                json_branch="json-out"
                qwen_args+=(-o json)
            elif [ -n "${qwen_version}" ] && [ "$(printf '%s\n%s\n' "${CODING_CLI_JSON_BOUNDARY}" "${qwen_version}" | sort -V | tail -1)" = "${qwen_version}" ]; then
                json_branch="json-out"
                qwen_args+=(-o json)
            else
                json_branch="legacy"
                # The CLI writes a unique per-run capture in the TARGET'S
                # directory (so the post-run mv onto the contract path is an
                # atomic rename) — never the target itself: handing
                # ${g_json_file} to the CLI let a valid audit left by a
                # previous run pass the post-run assertion for a CLI that
                # wrote nothing (the maintainer's 0.24.0 repro).
                json_cap_tmp="${g_json_file}.run-$$-$(date +%s)-${RANDOM}.tmp"
                qwen_args+=(--json-file "${json_cap_tmp}")
            fi
        fi
        # Both branches deliver the target via the wrapper's own validated
        # move (legacy per-run capture, or the json-out stdout capture), so a
        # pre-existing non-regular target (FIFO, /dev/fd/N, device) would
        # block the delivery: the contract covers regular file paths only —
        # refuse before the run starts.
        if [ "${json_branch}" != "none" ] && [ -e "${g_json_file}" ] && [ ! -f "${g_json_file}" ]; then
            fail_run failed json-file-not-regular 1 \
                "[run-coding-cli] ERROR: --json-file target '${g_json_file}' is not a regular file (FIFO/device?)." \
                "[run-coding-cli] The ${json_branch} branch only guarantees regular file paths — the" \
                "[run-coding-cli] target is delivered by a validated move onto that path." \
                "[run-coding-cli] No run was started; point --json-file at a regular file path and retry."
        fi
        # Governance visibility (code-level signal, NOT a hard gate): an
        # unattended qwen run that has none of a turn budget / sandbox / tool
        # allowlist is "ungoverned" — all tools, no container isolation, bounded
        # only by the wall-clock timeout above. Surface it in the run log (the
        # durable record) so the risk is visible even if the caller never set
        # the config. Tighten via ${config_file} (max_session_turns / sandbox)
        # or the per-run flags above. A bare run stays a deliberate option —
        # this only makes it visible, it never blocks it.
        ungoverned=1
        if [ -n "${max_session_turns}" ] && [ "${max_session_turns}" != "0" ]; then ungoverned=0; fi
        if [ "${sandbox_setting}" = "true" ]; then ungoverned=0; fi
        if [ -n "${g_allowed_tools}" ]; then ungoverned=0; fi
        # The read-only `plan` tier is governance in its own right: a plan run
        # neither mutates files nor executes tools, so the unattended run is
        # bounded even without a turn/sandbox/allowlist budget.
        if [ "${approval_mode}" = "plan" ]; then ungoverned=0; fi
        if [ "$ungoverned" = "1" ]; then
            echo "[run-coding-cli] WARNING: unattended qwen run is UNGOVERNED (no turn budget, no --sandbox, no tool allowlist) — bounded only by the ${timeout_secs}s wall-clock timeout. Tighten via ${config_file} (max_session_turns/sandbox) or --allowed-tools." | tee -a "$log_file"
        fi
        if [ "${json_branch}" = "json-out" ]; then
            # stdout -> tee (run log) + a TEMP capture file, never the target:
            # the post-run section validates the capture (non-empty,
            # parseable) and only then moves it into place, so a run that
            # exits 0 with an empty or malformed capture cannot leave a
            # zero-byte/invalid audit at the contract path while being
            # recorded as ok. stderr -> a temp file merged into the log
            # afterwards, so the captured stdout stays pure JSON (the
            # contract is the parseable audit file).
            json_err_tmp="$(mktemp "${log_dir}/.json-err-XXXXXX")"
            json_cap_tmp="$(mktemp "${log_dir}/.json-cap-XXXXXX")"
            # Capture under set +e: a failed write (tee or the redirect)
            # must reach the post-run failure path below, not abort the
            # script here, which would skip the runs.jsonl record.
            # PIPESTATUS is read in ONE array assignment — each subsequent
            # command resets the array, so splitting the read across
            # statements would silently clobber the elements.
            json_cap_write_failed=0
            set +e
            timeout "$timeout_secs" qwen "${qwen_args[@]}" "$(cat "$prompt_file")" 2>"${json_err_tmp}" | tee -a "$log_file" > "${json_cap_tmp}"
            json_cap_status=("${PIPESTATUS[@]}")
            set -e
            exit_code="${json_cap_status[0]}"
            if [ "${json_cap_status[1]}" -ne 0 ] || [ ! -e "${json_cap_tmp}" ]; then
                # The capture write failed: discard the partial capture, keep
                # the target untouched, and let the post-run section fail the
                # run (json-capture-failed) instead of recording ok.
                json_cap_write_failed=1
                rm -f "${json_cap_tmp}"
                json_cap_tmp=""
            fi
            cat "${json_err_tmp}" >> "${log_file}" 2>/dev/null || true
            rm -f "${json_err_tmp}"
        else
            timeout "$timeout_secs" qwen "${qwen_args[@]}" "$(cat "$prompt_file")" 2>&1 | tee -a "$log_file"
            exit_code=${PIPESTATUS[0]}
        fi
        ;;
    opencode)
        # `opencode run --dir <path>` is the native working-directory flag
        # (opencode.ai/docs/cli); pin the run to $workspace explicitly.
        cd "$workspace"
        timeout "$timeout_secs" opencode run --auto --dir "$workspace" "$(cat "$prompt_file")" 2>&1 | tee -a "$log_file"
        exit_code=${PIPESTATUS[0]}
        ;;
    stepcode)
        # `stepcode` is AgentTeams' logical runner name for StepFun Step Code;
        # the installed binary is `step`. Official contract
        # (stepfun-ai/Step-Code@e40270c):
        #   -p/--print is a boolean one-shot switch. This wrapper always sends
        #   the prompt on stdin (`< "$prompt_file"`) with no message argument:
        #   `--` terminates option parsing, and a positional prompt starting
        #   with '@' or '-' is re-parsed as an at-file/option by step. Stdin
        #   keeps every prompt byte literal.
        #   --approval-mode confirm|auto and --non-interactive-approval
        #   allow|deny are last-wins; --non-interactive-denial
        #   terminate|continue refines denial behavior.
        #   Without a UI, only a defaulted policy (no approval flag at all) or
        #   an explicit deny is downgraded to confirm/deny. An explicit
        #   --approval-mode auto OR an explicit --non-interactive-approval
        #   allow yields auto/allow and is accepted here.
        #   Auth: STEP_API_KEY or <config-root>/auth.json (or
        #   STEPCODE_AUTH_PATH). The config root is the PARENT of the agent
        #   dir (STEP_CODING_AGENT_DIR, default ~/.stepcode/agent);
        #   config.toml and models.json live there. STEPCODE_CONFIG_PATH is
        #   Step's own external JSON model config; this wrapper never reads or
        #   writes it.
        # The wrapper constructs the argv itself:
        #   step -p <extra...> <approval...>
        # Approval is last so no later flag can override it. EXTRA_ARGS is an
        # allowlist (--model/--provider/--thinking); `--`, approval flags,
        # prompt flags and every other option are refused. The final last-wins
        # policy must be auto/allow. `[]` is refused as a wrapper policy: it
        # is Step's defaulted policy, which headless Step downgrades to
        # confirm/deny.
        #
        # Env contract (exported by the caller; AGENTTEAMS_STEP_* is
        # deliberately distinct from Step's own STEPCODE_* namespace):
        #   AGENTTEAMS_STEP_PROMPT_FLAG    REQUIRED. Exactly -p or --print.
        #   AGENTTEAMS_STEP_APPROVAL_ARGS  REQUIRED. JSON array of strings;
        #                           only --approval-mode,
        #                           --non-interactive-approval and
        #                           --non-interactive-denial (with values) are
        #                           accepted. Final last-wins policy must be
        #                           auto/allow.
        #   AGENTTEAMS_STEP_EXTRA_ARGS     Optional JSON array of strings
        #                           (default []); an allowlist: only --model,
        #                           --provider and --thinking (each with a
        #                           value) are forwarded. Any other flag,
        #                           positional or `--` is refused here.
        #   AGENTTEAMS_STEP_KILL_AFTER     Optional positive integer seconds
        #                           (default 10, no leading zero) for
        #                           timeout --kill-after.
        # JSON contract: UTF-8, top-level array whose elements are strings.
        # Spaces, tabs, quotes and non-ASCII are preserved per element;
        # backslash escapes are JSON escapes (\" \\ \n \uXXXX). NUL is
        # refused (it would split one element into two tokens). No shell
        # evaluation and no IFS splitting: one array element = one argv token.
        # Credential-bearing argv values are masked by redact_argv() in the
        # transcript; control characters are escaped so argv cannot inject a
        # line. Exit 137 is preserved as the real code; status/reason record
        # timeout/timeout-sigkill only when the measured window proves it.
        stepcode_legacy_hint=""
        if [ -n "${STEPCODE_PROMPT_FLAG:-}${STEPCODE_APPROVAL_ARGS:-}${STEPCODE_EXTRA_ARGS:-}${STEPCODE_KILL_AFTER:-}" ]; then
            stepcode_legacy_hint="[run-coding-cli] note: the old STEPCODE_* variables are ignored; rename them to AGENTTEAMS_STEP_*."
        fi
        stepcode_fail() {
            local rec_status="$1" rec_reason="$2" rec_exit="$3"
            shift 3
            if [ -n "$stepcode_legacy_hint" ]; then
                fail_run "$rec_status" "$rec_reason" "$rec_exit" "$@" "$stepcode_legacy_hint"
            else
                fail_run "$rec_status" "$rec_reason" "$rec_exit" "$@"
            fi
        }
        if [ -z "${AGENTTEAMS_STEP_PROMPT_FLAG:-}" ]; then
            stepcode_fail blocked stepcode-prompt-flag-missing 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_PROMPT_FLAG is not set — the stepcode headless" \
                "[run-coding-cli] contract requires -p or --print and this runner does not guess one." \
                "[run-coding-cli] Set AGENTTEAMS_STEP_PROMPT_FLAG=-p (or --print) and retry." \
                "[run-coding-cli] No run was started."
        fi
        case "${AGENTTEAMS_STEP_PROMPT_FLAG}" in
            *[[:space:]]*)
                stepcode_fail blocked stepcode-prompt-flag-invalid 125 \
                    "[run-coding-cli] ERROR: AGENTTEAMS_STEP_PROMPT_FLAG must be a single argv token (no whitespace)." \
                    "[run-coding-cli] No run was started; fix the value and retry."
                ;;
        esac
        case "${AGENTTEAMS_STEP_PROMPT_FLAG}" in
            -p|--print) ;;
            *)
                stepcode_fail blocked stepcode-prompt-flag-invalid 125 \
                    "[run-coding-cli] ERROR: AGENTTEAMS_STEP_PROMPT_FLAG must be exactly -p or --print." \
                    "[run-coding-cli] --yolo is not a Step prompt flag. No run was started."
                ;;
        esac
        # `step -p` with empty stdin exits 0 without executing a model turn, so
        # an empty/whitespace-only prompt would be recorded as ok. Reject it
        # before the CLI starts.
        if ! prompt_has_content "$prompt_file"; then
            stepcode_fail blocked stepcode-prompt-empty 125 \
                "[run-coding-cli] ERROR: the prompt file is missing, unreadable, empty, or contains only" \
                "[run-coding-cli] whitespace. With -p, step exits 0 without running a model turn on empty" \
                "[run-coding-cli] stdin, so this run would be recorded as ok without doing any work." \
                "[run-coding-cli] Provide a non-empty prompt and retry. No run was started."
        fi
        if [ -z "${AGENTTEAMS_STEP_APPROVAL_ARGS:-}" ] || ! has_non_space "${AGENTTEAMS_STEP_APPROVAL_ARGS}"; then
            stepcode_fail blocked stepcode-approval-missing 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_APPROVAL_ARGS is unset, empty or whitespace-only —" \
                "[run-coding-cli] unattended step requires an explicit approval policy and this runner" \
                "[run-coding-cli] will not start a run that may stall on an approval prompt." \
                "[run-coding-cli] Use a JSON array such as" \
                "[run-coding-cli] '[\"--approval-mode\",\"auto\",\"--non-interactive-approval\",\"allow\"]'." \
                "[run-coding-cli] No run was started."
        fi
        stepcode_kill_after="${AGENTTEAMS_STEP_KILL_AFTER:-10}"
        case "${stepcode_kill_after}" in
            ''|*[!0-9]*|0*)
                stepcode_fail blocked stepcode-invalid-kill-after 125 \
                    "[run-coding-cli] ERROR: AGENTTEAMS_STEP_KILL_AFTER must be a positive integer (seconds," \
                    "[run-coding-cli] no leading zero). No run was started; fix the value and retry."
                ;;
        esac
        if [ -n "${AGENTTEAMS_STEP_EXTRA_ARGS:-}" ] && ! has_non_space "${AGENTTEAMS_STEP_EXTRA_ARGS}"; then
            stepcode_fail blocked stepcode-invalid-argv 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_EXTRA_ARGS is whitespace-only, not a JSON array." \
                "[run-coding-cli] Use [] for no extra argv (unset is equivalent). No run was started."
        fi
        stepcode_approval_args=()
        stepcode_extra_args=()
        if ! parse_json_argv "${AGENTTEAMS_STEP_APPROVAL_ARGS}" stepcode_approval_args; then
            stepcode_fail blocked stepcode-invalid-argv 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_APPROVAL_ARGS is not a JSON array of strings" \
                "[run-coding-cli] (or jq is unavailable to parse it)." \
                "[run-coding-cli] Example: AGENTTEAMS_STEP_APPROVAL_ARGS='[\"--approval-mode\",\"auto\"]'." \
                "[run-coding-cli] No run was started."
        fi
        if ! parse_json_argv "${AGENTTEAMS_STEP_EXTRA_ARGS:-[]}" stepcode_extra_args; then
            stepcode_fail blocked stepcode-invalid-argv 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_EXTRA_ARGS is not a JSON array of strings" \
                "[run-coding-cli] (or jq is unavailable to parse it)." \
                "[run-coding-cli] Example: AGENTTEAMS_STEP_EXTRA_ARGS='[\"--model\",\"a b\"]'. No run was started."
        fi
        # Approval is parsed strictly (only the three policy flags with valid
        # values) and the FINAL value of each flag wins, matching args.ts.
        stepcode_mode=""
        stepcode_nia=""
        stepcode_nid=""
        stepcode_i=0
        stepcode_argc=${#stepcode_approval_args[@]}
        while [ "$stepcode_i" -lt "$stepcode_argc" ]; do
            stepcode_arg="${stepcode_approval_args[$stepcode_i]}"
            stepcode_val=""
            case "$stepcode_arg" in
                --approval-mode|--non-interactive-approval|--non-interactive-denial)
                    stepcode_next=$(( stepcode_i + 1 ))
                    if [ "$stepcode_next" -ge "$stepcode_argc" ]; then
                        stepcode_fail blocked stepcode-invalid-argv 125 \
                            "[run-coding-cli] ERROR: ${stepcode_arg} in AGENTTEAMS_STEP_APPROVAL_ARGS has no value." \
                            "[run-coding-cli] No run was started."
                    fi
                    stepcode_val="${stepcode_approval_args[$stepcode_next]}"
                    stepcode_i=$(( stepcode_i + 2 ))
                    ;;
                --approval-mode=*|--non-interactive-approval=*|--non-interactive-denial=*)
                    stepcode_arg="${stepcode_arg%%=*}"
                    stepcode_val="${stepcode_approval_args[$stepcode_i]#*=}"
                    stepcode_i=$(( stepcode_i + 1 ))
                    ;;
                --)
                    stepcode_fail blocked stepcode-invalid-argv 125 \
                        "[run-coding-cli] ERROR: '--' is not allowed in AGENTTEAMS_STEP_APPROVAL_ARGS." \
                        "[run-coding-cli] '--' terminates option parsing, so later approval flags would not take effect." \
                        "[run-coding-cli] No run was started."
                    ;;
                --yolo|--yolo=*)
                    stepcode_fail blocked stepcode-invalid-argv 125 \
                        "[run-coding-cli] ERROR: step has no --yolo flag; unattended approval is" \
                        "[run-coding-cli] --approval-mode auto and/or --non-interactive-approval allow." \
                        "[run-coding-cli] No run was started."
                    ;;
                *)
                    stepcode_fail blocked stepcode-invalid-argv 125 \
                        "[run-coding-cli] ERROR: AGENTTEAMS_STEP_APPROVAL_ARGS contains an unsupported token at index ${stepcode_i};" \
                        "[run-coding-cli] only --approval-mode, --non-interactive-approval and --non-interactive-denial are allowed." \
                        "[run-coding-cli] No run was started."
                    ;;
            esac
            case "$stepcode_arg" in
                --approval-mode)
                    case "$stepcode_val" in
                        auto|confirm) stepcode_mode="$stepcode_val" ;;
                        *)
                            stepcode_fail blocked stepcode-invalid-argv 125 \
                                "[run-coding-cli] ERROR: --approval-mode must be auto or confirm." \
                                "[run-coding-cli] No run was started."
                            ;;
                    esac
                    ;;
                --non-interactive-approval)
                    case "$stepcode_val" in
                        allow|deny) stepcode_nia="$stepcode_val" ;;
                        *)
                            stepcode_fail blocked stepcode-invalid-argv 125 \
                                "[run-coding-cli] ERROR: --non-interactive-approval must be allow or deny." \
                                "[run-coding-cli] No run was started."
                            ;;
                    esac
                    ;;
                --non-interactive-denial)
                    case "$stepcode_val" in
                        terminate|continue) stepcode_nid="$stepcode_val" ;;
                        *)
                            stepcode_fail blocked stepcode-invalid-argv 125 \
                                "[run-coding-cli] ERROR: --non-interactive-denial must be terminate or continue." \
                                "[run-coding-cli] No run was started."
                            ;;
                    esac
                    ;;
            esac
        done
        # Without an explicit approval mode or an explicit allow, the official
        # headless path is the defaulted policy, which Step downgrades to
        # confirm/deny. Allow-only is a valid official authorization (it clears
        # `defaulted`); an explicit auto is not required by Step itself.
        if [ -z "$stepcode_mode" ] && [ -z "$stepcode_nia" ]; then
            stepcode_fail blocked stepcode-approval-policy 125 \
                "[run-coding-cli] ERROR: AGENTTEAMS_STEP_APPROVAL_ARGS yields no automatic headless policy." \
                "[run-coding-cli] With no approval flag, step's defaulted policy is downgraded to confirm/deny" \
                "[run-coding-cli] without a UI. Use --approval-mode auto and/or --non-interactive-approval allow." \
                "[run-coding-cli] No run was started."
        fi
        if [ "$stepcode_mode" = "confirm" ]; then
            stepcode_fail blocked stepcode-approval-policy 125 \
                "[run-coding-cli] ERROR: the effective --approval-mode is confirm (last value wins);" \
                "[run-coding-cli] an unattended run needs auto. No run was started."
        fi
        if [ "$stepcode_nia" = "deny" ]; then
            stepcode_fail blocked stepcode-approval-policy 125 \
                "[run-coding-cli] ERROR: the effective --non-interactive-approval is deny (last value wins);" \
                "[run-coding-cli] an unattended run needs allow. No run was started."
        fi
        # EXTRA_ARGS is an ALLOWLIST. Only the model-selection flags below are
        # forwarded. Other step flags can short-circuit the run (--version,
        # --help, --list-models), switch transport/mode (--mode rpc,
        # --sdk-stdio), move the working directory or load extra resources
        # (--cwd/-C, --extension/-e, --skill), or override the approval
        # policy; a run that never executes a model turn can still exit 0 and
        # be recorded as ok, so they are refused instead of relying on rc.
        stepcode_extra_i=0
        stepcode_extra_argc=${#stepcode_extra_args[@]}
        while [ "$stepcode_extra_i" -lt "$stepcode_extra_argc" ]; do
            stepcode_arg="${stepcode_extra_args[$stepcode_extra_i]}"
            stepcode_next=$(( stepcode_extra_i + 1 ))
            case "$stepcode_arg" in
                --model|--provider|--thinking)
                    if [ "$stepcode_next" -ge "$stepcode_extra_argc" ]; then
                        stepcode_fail blocked stepcode-invalid-argv 125 \
                            "[run-coding-cli] ERROR: ${stepcode_arg} in AGENTTEAMS_STEP_EXTRA_ARGS has no value." \
                            "[run-coding-cli] No run was started."
                    fi
                    stepcode_val="${stepcode_extra_args[$stepcode_next]}"
                    case "$stepcode_val" in
                        ''|-*)
                            stepcode_fail blocked stepcode-invalid-argv 125 \
                                "[run-coding-cli] ERROR: ${stepcode_arg} in AGENTTEAMS_STEP_EXTRA_ARGS must be" \
                                "[run-coding-cli] followed by a non-empty value that does not start with '-'." \
                                "[run-coding-cli] No run was started."
                            ;;
                    esac
                    stepcode_extra_i=$(( stepcode_extra_i + 2 ))
                    ;;
                *)
                    stepcode_fail blocked stepcode-invalid-argv 125 \
                        "[run-coding-cli] ERROR: AGENTTEAMS_STEP_EXTRA_ARGS contains an unsupported token at index ${stepcode_extra_i}." \
                        "[run-coding-cli] Only --model, --provider and --thinking (each followed by a value) are allowed;" \
                        "[run-coding-cli] other step flags can short-circuit the run, change the working directory" \
                        "[run-coding-cli] or override the approval policy. No run was started."
                    ;;
            esac
        done
        stepcode_prompt_flag="${AGENTTEAMS_STEP_PROMPT_FLAG}"
        stepcode_argv_line="$(redact_argv \
            "$stepcode_prompt_flag" "${stepcode_extra_args[@]}" "${stepcode_approval_args[@]}")"
        stepcode_argv_line="$(escape_log_text "${stepcode_argv_line}")"
        echo "[run-coding-cli] stepcode argv: ${stepcode_argv_line} < <prompt-file> (prompt on stdin; credential values redacted)" | tee -a "$log_file"
        # set +e: a caller-exported pipefail must not abort the script before
        # the exit status is captured (the qwen json-out branch has the same
        # guard).
        stepcode_status_override=""
        stepcode_reason_override=""
        stepcode_fifo="${log_dir}/.stepcode-stdio.$$"
        if mkfifo "$stepcode_fifo" 2>/dev/null; then
            tee -a "$log_file" < "$stepcode_fifo" &
            stepcode_tee_pid=$!
            stepcode_started_ms="$(now_ms)"
            set +e
            timeout --kill-after="${stepcode_kill_after}" "$timeout_secs" "$cli_bin" \
                "$stepcode_prompt_flag" "${stepcode_extra_args[@]}" "${stepcode_approval_args[@]}" \
                < "$prompt_file" > "$stepcode_fifo" 2>&1
            exit_code=$?
            # Stop the clock when the CLI (timeout) exits, NOT when tee sees
            # EOF: a background child that inherited stdout keeps the FIFO
            # open, and waiting for tee would stretch the wall clock enough to
            # misread a SIGKILL as a timeout.
            stepcode_ended_ms="$(now_ms)"
            set -e
            wait "$stepcode_tee_pid" 2>/dev/null || true
            rm -f "$stepcode_fifo"
        else
            # FIFO unavailable (unusual filesystem): capture to a temp file so
            # the clock still covers only the CLI process, then append it.
            stepcode_capture="${log_dir}/.stepcode-stdio.$$"
            stepcode_started_ms="$(now_ms)"
            set +e
            timeout --kill-after="${stepcode_kill_after}" "$timeout_secs" "$cli_bin" \
                "$stepcode_prompt_flag" "${stepcode_extra_args[@]}" "${stepcode_approval_args[@]}" \
                < "$prompt_file" > "$stepcode_capture" 2>&1
            exit_code=$?
            stepcode_ended_ms="$(now_ms)"
            set -e
            cat "$stepcode_capture" >> "$log_file" 2>/dev/null || true
            rm -f "$stepcode_capture"
        fi
        # A 137 is NOT rewritten: the real exit code is kept. GNU timeout
        # returns 137 only when --kill-after had to SIGKILL the command, but
        # an OOM kill, an external kill or the CLI killing itself also yield
        # 137. Only a process that outlived timeout_secs + kill_after is
        # recorded as a timeout; anything else is failed/sigkill.
        if [ "$exit_code" -eq 137 ]; then
            stepcode_elapsed_ms=$(( stepcode_ended_ms - stepcode_started_ms ))
            stepcode_window_ms=$(( (timeout_secs + stepcode_kill_after) * 1000 ))
            if [ "$stepcode_elapsed_ms" -ge $(( stepcode_window_ms - 1000 )) ]; then
                stepcode_status_override="timeout"
                stepcode_reason_override="timeout-sigkill"
                echo "[run-coding-cli] stepcode outlived SIGTERM and was SIGKILLed after ${stepcode_elapsed_ms}ms (timeout ${timeout_secs}s + kill-after ${stepcode_kill_after}s) - recording timeout/timeout-sigkill; real exit code 137 preserved" | tee -a "$log_file"
            else
                stepcode_status_override="failed"
                stepcode_reason_override="sigkill"
                echo "[run-coding-cli] stepcode exited 137 after ${stepcode_elapsed_ms}ms, before the timeout/kill-after window - external/self SIGKILL, recording failed/sigkill (not a timeout); real exit code 137 preserved" | tee -a "$log_file"
            fi
        fi
        ;;
    *)
        fail_run failed unknown-cli 1 \
            "Unknown CLI tool: $cli. Supported: claude, gemini, qodercli, qwen, opencode, stepcode"
        ;;
esac

# --json-file contract post-processing (qwen only, when the flag is set):
# one structured log line per json run — the legacy trigger rate is the
# drift-severity metric the log pipeline can aggregate — and, on exit 0, the
# post-run proof that the audit file is a usable artifact on BOTH branches:
#   legacy   : the CLI wrote the wrapper's per-run capture path — assert
#              that capture is non-empty parseable, then move it into place
#              (atomic replace; the target only ever holds a validated
#              capture, so a stale file at the target can never pass).
#   json-out : the wrapper captured stdout — assert the capture is non-empty
#              parseable JSON, then move it into place (atomic replace; the
#              target only ever holds a validated capture).
# A capture WRITE failure (tee or the redirect, or the move into place)
# fails the run as json-capture-failed regardless of the CLI's exit code —
# a run whose audit cannot be written must never be recorded as ok. An
# unknown version that drifted like 0.25.3 would exit 0 and leave nothing
# (or a zero-byte/malformed capture), and this turns that silent no-op into
# a loud one. It complements, not replaces, the "re-run verify on any
# version change" discipline. A non-zero run exit without a capture failure
# is left alone (the run already failed loudly; a missing file is a symptom,
# not drift), so the validation only fires on exit 0.
json_assert="n/a"
json_fail_reason=""
if [ "$cli" = "qwen" ] && [ -n "${g_json_file}" ]; then
    if [ "${json_cap_write_failed:-0}" = "1" ]; then
        json_assert="fail"
        json_fail_reason="json-capture-failed"
    elif [ "$exit_code" -eq 0 ]; then
        if [ "${json_branch}" = "legacy" ]; then
            # Validate the per-run capture BEFORE it becomes the target:
            # non-empty and parseable (python3 absent -> non-empty only, the
            # same degradation as before). The assertion is against THIS
            # run's capture, never against the target: a valid audit left
            # by a previous run at ${g_json_file} must not pass a CLI that
            # wrote nothing. An invalid or missing capture is discarded and
            # the target left exactly as found (the old file is neither
            # deleted nor treated as this run's artifact).
            if [ -n "${json_cap_tmp}" ] && [ -s "${json_cap_tmp}" ] && { ! command -v python3 >/dev/null 2>&1 || python3 -m json.tool "${json_cap_tmp}" >/dev/null 2>&1; }; then
                if mv "${json_cap_tmp}" "${g_json_file}" 2>/dev/null; then
                    json_assert="pass"
                else
                    json_assert="fail"
                    json_fail_reason="json-capture-failed"
                    rm -f "${json_cap_tmp}" 2>/dev/null || true
                fi
            else
                json_assert="fail"
                json_fail_reason="json-file-assertion"
                rm -f "${json_cap_tmp}" 2>/dev/null || true
            fi
        elif [ "${json_branch}" = "json-out" ]; then
            # Validate the capture BEFORE it becomes the target: non-empty
            # and parseable (python3 absent -> non-empty only, the same
            # degradation as the legacy assertion). An invalid capture is
            # discarded and the target left untouched.
            if [ -n "${json_cap_tmp:-}" ] && [ -s "${json_cap_tmp}" ] && { ! command -v python3 >/dev/null 2>&1 || python3 -m json.tool "${json_cap_tmp}" >/dev/null 2>&1; }; then
                if mv "${json_cap_tmp}" "${g_json_file}" 2>/dev/null; then
                    json_assert="pass"
                else
                    json_assert="fail"
                    json_fail_reason="json-capture-failed"
                    rm -f "${json_cap_tmp}" 2>/dev/null || true
                fi
            else
                json_assert="fail"
                json_fail_reason="json-file-assertion"
                rm -f "${json_cap_tmp}" 2>/dev/null || true
            fi
        fi
    fi
    printf '{"event":"coding-cli-json-branch","qwen_version":"%s","branch":"%s","assert":"%s"}\n' \
        "${qwen_version:-unknown}" "${json_branch}" "${json_assert}" >> "${log_file}"
    if [ "${json_assert}" = "fail" ]; then
        if [ "${json_fail_reason}" = "json-capture-failed" ]; then
            fail_run failed json-capture-failed 1 \
                "JSON-CAPTURE-FAILED: the captured JSON audit could not be delivered to '${g_json_file}' (qwen ${qwen_version:-unknown}, ${json_branch} branch)" \
                "[run-coding-cli] The per-run capture write failed or the validated move into place failed;" \
                "[run-coding-cli] no audit file was recorded and the run is not ok." \
                "[run-coding-cli] Check that the --json-file target's directory exists and is writable, then retry."
        elif [ "${json_branch}" = "json-out" ]; then
            fail_run failed json-file-assertion 1 \
                "JSON-FILE-DRIFT: the captured stdout is empty or unparseable (qwen ${qwen_version:-unknown}, json-out branch)" \
                "[run-coding-cli] The run exited 0 but no parseable JSON audit could be delivered to" \
                "'${g_json_file}' — the invalid capture was discarded and the target left untouched." \
                "[run-coding-cli] Either this qwen version changed -o json's stdout semantics (the" \
                "[run-coding-cli] capture branch is the default for every version — see 'qwen --version')" \
                "[run-coding-cli] or the CLI failed to emit its structured result." \
                "[run-coding-cli] Re-run verify-coding-cli.sh case g."
        else
            fail_run failed json-file-assertion 1 \
                "JSON-FILE-DRIFT: the per-run JSON capture is missing or unparseable (qwen ${qwen_version:-unknown}, legacy branch)" \
                "[run-coding-cli] The run exited 0 but the CLI wrote no parseable JSON audit for THIS run" \
                "[run-coding-cli] (its --json-file capture was empty or invalid); the capture was discarded" \
                "[run-coding-cli] and a file pre-existing at '${g_json_file}' was left untouched." \
                "[run-coding-cli] The legacy pass-through is only reachable through an explicit" \
                "[run-coding-cli] CODING_CLI_JSON_BOUNDARY override — and no published qwen (0.24.7-0.26.3," \
                "[run-coding-cli] headless one-shot) writes the native --json-file file, so this pinned CLI" \
                "[run-coding-cli] cannot produce the contract. Unset CODING_CLI_JSON_BOUNDARY to use the" \
                "[run-coding-cli] capture default. Re-run verify-coding-cli.sh case g."
        fi
    fi
    # A run that failed for its own reasons (CLI error, timeout) keeps no
    # capture temp behind — the target is never written on those paths, and
    # the log dir must hold no orphans. (The fail paths above have already
    # exited; this covers the surviving non-zero exits only.)
    if [ "$exit_code" -ne 0 ] && [ -n "${json_cap_tmp:-}" ] && [ -e "${json_cap_tmp}" ]; then
        rm -f "${json_cap_tmp}" 2>/dev/null || true
    fi
fi

if [ "$exit_code" -eq 124 ]; then
    echo "[run-coding-cli] TIMEOUT after ${timeout_secs}s" | tee -a "$log_file"
    append_run_record timeout "" 124
    exit 124
fi

echo "[run-coding-cli] Finished with exit code $exit_code" | tee -a "$log_file"
if [ -n "${stepcode_status_override:-}" ]; then
    # stepcode: keep the real exit code and carry the timeout/sigkill verdict
    # in status+reason instead of rewriting 137 to 124.
    append_run_record "$stepcode_status_override" "$stepcode_reason_override" "$exit_code"
else
    append_run_record "$(status_of_exit "$exit_code")" "" "$exit_code"
fi
exit "$exit_code"
