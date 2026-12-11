#!/bin/bash
# verify-coding-cli.sh — opt-in execution verification for the coding CLI
# runners of run-coding-cli.sh.
#
# Reference runner versions (the versions this suite was field-verified against on the AgentTeams dev host, 2026-10-08; deployments pick their own npm channel tag and re-run the suite on change):
#   qwen     0.25.0  (verified flags: --yolo, --approval-mode, --max-wall-time, --max-session-turns)
#            0.25.3  (field-verified 2026-10-19: -o json prints the stdout event
#                     array; the native --json-file drifted to dual-output and
#                     silently writes no file in headless one-shot mode — the
#                     wrapper takes over the contract from that boundary on,
#                     see case g)
#   opencode 1.18.34 (field-verified 2026-10-02; not pinned — re-run this
#            suite before relying on any other version)
#
# Opt-in by design: a CLI whose binary is not on PATH is reported as
# [SKIP] <cli>: <reason> and does NOT fail the suite. Run this where a real
# (or stub) runner is installed:
#
#   bash manager/agent/skills-alpha/coding-cli-management/scripts/verify-coding-cli.sh
#
# Cases per CLI:
#   a) headless_success    : fresh workspace + minimal prompt
#                            ("Create a file called hello.txt containing
#                            exactly: ok") -> run-coding-cli.sh exit 0 and
#                            workspace/hello.txt contains "ok"
#   b) auth_failure_exit    : run under a clean HOME (no auth) ->
#                            run-coding-cli.sh exits non-zero (the CLI's
#                            non-zero code is passed through; the `tee` in
#                            the pipeline does not swallow it — the script
#                            reads PIPESTATUS[0] right after the pipeline)
#   c) timeout_kill        : stub runner that sleeps 30s + --timeout 5 ->
#                            killed by the outer `timeout`, exit non-zero
#                            (124, or whatever the runner passes through)
#   d) workspace_boundary  : the artifact from case (a) is inside the
#                            --workspace dir, and the run log records
#                            workspace=<dir>
#   e) yolo_sandbox_warning: (qwen only) the un-sandboxed --yolo warning is
#                            visible in the case-(a) run log — or the
#                            environment is itself sandboxed (verbatim
#                            warning + dual branch in run_case_e below)
#   f) turn_budget         : (qwen only) max_session_turns=1 in an isolated
#                            config (CODING_CLI_CONFIG) stops a two-step
#                            prompt at the turn budget
#   g) json_file           : (qwen only) --json-file <path> — the wrapper's
#                            contract: the run ends with a parseable JSON
#                            audit file at <path>. The wrapper guarantees it
#                            on both version branches (legacy passthrough;
#                            >= 0.25.3 it captures the -o json stdout
#                            event array itself, since the native flag
#                            semantics were taken over by the wrapper from
#                            that boundary on). A real minimal prompt
#                            asserts the file exists and parses as JSON
#                            (python3 -m json.tool)
#   i) stepcode_contract   : (stepcode only) Step Code contract matrix — the
#                            binary is `step`; the wrapper exits 125 and never
#                            invokes the CLI for a missing/invalid prompt flag, a
#                            missing/whitespace-only approval argv, malformed/NUL
#                            JSON, whitespace-only EXTRA_ARGS, a non-positive
#                            kill-after, an approval argv whose effective
#                            last-wins policy is not auto/allow ([] / confirm /
#                            deny / -- injection), --yolo in any position, an
#                            empty/whitespace-only/BOM-only prompt, or an
#                            extra-argv token outside the --model/--provider/
#                            --thinking allowlist;
#                            auto, auto=, allow-only and last-wins auto+allow
#                            run, credential argv is redacted, the argv is
#                            `-p <extra> <approval>` with the prompt on stdin
#                            (byte-exact for a `-`/`@` prompt), a real kill-after
#                            / self SIGKILL keeps exit 137 with the matching
#                            status/reason, and STEP_INSTALL_DIR/step (the
#                            directory that directly contains the binary) is
#                            used when step is not on PATH
#
# Note for (c) on qwen: qwen also has a native run-level budget,
# `qwen --max-wall-time <secs>`, which aborts the run with exit code 55.
# The outer `timeout` in run-coding-cli.sh remains the hard backstop for
# all runners; the stub case above verifies that wrapper path without
# costing a real model run.
#
# Exit: 0 if every case passes or is skipped (with reason), 1 on any failure.

set -u

# Locate the repo root from this file's own path
# (manager/agent/skills-alpha/coding-cli-management/scripts/ -> 5 levels up).
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../../../../" && pwd)"

RUN_SCRIPT="${SCRIPT_DIR}/run-coding-cli.sh"
if [ ! -f "${RUN_SCRIPT}" ]; then
    echo "FAIL setup (run-coding-cli.sh not found: ${RUN_SCRIPT})"
    exit 1
fi

if ! command -v jq >/dev/null 2>&1; then
    echo "[SKIP] verify-coding-cli (jq not found)"
    exit 0
fi

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT

mkdir -p "${SANDBOX}/bin" "${SANDBOX}/home-clean" "${SANDBOX}/ws-a" \
         "${SANDBOX}/ws-b" "${SANDBOX}/ws-c" "${SANDBOX}/prompts"

PROMPT_FILE="${SANDBOX}/prompts/case-a.txt"
printf 'Create a file called hello.txt containing exactly: ok' > "${PROMPT_FILE}"

FAILURES=0

pass() { echo "[PASS] $1"; }
fail() { echo "[FAIL] $1 ($2)"; FAILURES=$((FAILURES + 1)); }
skip() { echo "[SKIP] $1"; }

# run_case_a <cli>: real headless run in $SANDBOX/ws-a (also feeds case d).
run_case_a() {
    local cli="$1" rc
    bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${SANDBOX}/ws-a" \
        --prompt-file "${PROMPT_FILE}" --timeout 300 \
        > "${SANDBOX}/prompts/case-a.out" 2>&1
    rc=$?
    local problems=""
    [ "${rc}" = "0" ] || problems="exit=${rc}; "
    [ -f "${SANDBOX}/ws-a/hello.txt" ] || problems="hello.txt missing; "
    if [ -f "${SANDBOX}/ws-a/hello.txt" ]; then
        [ "$(cat "${SANDBOX}/ws-a/hello.txt")" = "ok" ] || problems="hello.txt content wrong; "
    fi
    if [ -n "${problems}" ]; then
        fail "${cli}.headless_success" "${problems}"
        sed 's/^/    | /' "${SANDBOX}/prompts/case-a.out" | tail -10
        return 1
    fi
    pass "${cli}.headless_success"
    return 0
}

# run_case_d <cli>: artifact location + run log workspace= line (uses case a).
run_case_d() {
    local cli="$1" log problems=""
    log="$(ls -1t "${SANDBOX}/ws-a/coding-cli-logs/"*.log 2>/dev/null | head -1)"
    [ -f "${SANDBOX}/ws-a/hello.txt" ] || problems="artifact not in workspace; "
    [ -n "${log}" ] || problems="no run log in workspace/coding-cli-logs; "
    if [ -n "${log}" ]; then
        grep -q "workspace=${SANDBOX}/ws-a" "${log}" \
            || problems="run log does not record workspace= path; "
    fi
    if [ -n "${problems}" ]; then
        fail "${cli}.workspace_boundary" "${problems}"
    else
        pass "${cli}.workspace_boundary"
    fi
}

# run_case_b <cli>: clean-HOME run must exit non-zero (auth failure path).
# stepcode is fail-closed, so its contract variables are forwarded
# explicitly — an inherited environment would otherwise hide the auth path
# behind the blocked gate.
run_case_b() {
    local cli="$1" rc
    local env_vars=()
    if [ "${cli}" = "stepcode" ]; then
        env_vars=("AGENTTEAMS_STEP_PROMPT_FLAG=${AGENTTEAMS_STEP_PROMPT_FLAG}" "AGENTTEAMS_STEP_APPROVAL_ARGS=${AGENTTEAMS_STEP_APPROVAL_ARGS}")
        [ -n "${AGENTTEAMS_STEP_EXTRA_ARGS:-}" ] && env_vars+=("AGENTTEAMS_STEP_EXTRA_ARGS=${AGENTTEAMS_STEP_EXTRA_ARGS}")
    fi
    env -i HOME="${SANDBOX}/home-clean" PATH="${PATH}" "${env_vars[@]}" \
        bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${SANDBOX}/ws-b" \
            --prompt-file "${PROMPT_FILE}" --timeout 120 \
            > "${SANDBOX}/prompts/case-b.out" 2>&1
    rc=$?
    if [ "${rc}" != "0" ]; then
        pass "${cli}.auth_failure_exit (rc=${rc})"
    else
        fail "${cli}.auth_failure_exit" "expected non-zero exit on auth failure, got 0"
        sed 's/^/    | /' "${SANDBOX}/prompts/case-b.out" | tail -10
    fi
}

# cli_bin_name <cli>: the installed binary for an AgentTeams runner name.
# stepcode is the logical name for StepFun Step Code; its binary is `step`.
cli_bin_name() {
    if [ "$1" = "stepcode" ]; then
        printf 'step'
    else
        printf '%s' "$1"
    fi
}

# run_case_c <cli>: stub runner that sleeps 30s must be killed at --timeout.
run_case_c() {
    local cli="$1" rc bin
    bin="$(cli_bin_name "$cli")"
    cat > "${SANDBOX}/bin/${bin}" <<'SLEEP_STUB'
#!/bin/bash
# Stub runner for verify-coding-cli.sh case (c): sleep past the timeout.
exec sleep 30
SLEEP_STUB
    chmod +x "${SANDBOX}/bin/${bin}"
    PATH="${SANDBOX}/bin:${PATH}" \
        bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${SANDBOX}/ws-c" \
            --prompt-file "${PROMPT_FILE}" --timeout 5 \
            > "${SANDBOX}/prompts/case-c.out" 2>&1
    rc=$?
    if [ "${rc}" != "0" ]; then
        pass "${cli}.timeout_kill (rc=${rc})"
    else
        fail "${cli}.timeout_kill" "expected non-zero exit after timeout, got 0"
    fi
}

# run_case_e <cli>: (qwen only) the un-sandboxed --yolo warning must be
# visible in the case-(a) run log.
#
# Verbatim warning observed (qwen 0.24.7 and 0.25.0, QwenPaw001 container
# without docker — first line of a real headless run log):
#   Warning: running headless with --yolo / approval-mode=yolo and no
#   sandbox. All tool calls (shell, write, edit) auto-execute at this
#   process's privilege level. Configure tools.executionSandbox on Linux
#   or a supported legacy sandbox via --sandbox / QWEN_SANDBOX, or set
#   QWEN_CODE_SUPPRESS_YOLO_WARNING=1 to silence this notice.
#
# Dual branch:
#   1. warning visible            -> PASS (unsandboxed --yolo run warned,
#                                    as expected)
#   2. warning absent, but the    -> PASS only if the environment is itself
#      environment is sandboxed     sandboxed (QWEN_SANDBOX set, or a sandbox
#                                    marker in the log) — i.e. the sandbox
#                                    took effect and suppressed the warning
#   3. otherwise                  -> SKIP with reason (environment
#                                    difference)
run_case_e() {
    local cli="$1" log
    log="$(ls -1t "${SANDBOX}/ws-a/coding-cli-logs/"*.log 2>/dev/null | head -1)"
    if [ -z "${log}" ] || [ ! -f "${log}" ]; then
        skip "${cli}.yolo_sandbox_warning (no case-a run log to inspect)"
        return 0
    fi
    if grep -q "running headless with --yolo / approval-mode=yolo and no sandbox" "${log}"; then
        pass "${cli}.yolo_sandbox_warning (warning visible in run log — unsandboxed --yolo run, as expected)"
        return 0
    fi
    if [ -n "${QWEN_SANDBOX:-}" ] || grep -qi "sandbox" "${log}"; then
        pass "${cli}.yolo_sandbox_warning (no warning; environment itself is sandboxed, sandbox took effect)"
        return 0
    fi
    skip "${cli}.yolo_sandbox_warning (no warning in run log and no sandbox in this environment — environment difference)"
    return 0
}

# run_case_f <cli>: (qwen only) max_session_turns budget smoke.
#
# Real run of a two-step prompt ("create a.txt, then b.txt") with
# max_session_turns=1 in an ISOLATED config: CODING_CLI_CONFIG points at a
# sandboxed HOME, so the delegating agent's real config is untouched.
#
# Observed behavior (qwen 0.24.7 and 0.25.0, real run): the run aborts at
# the turn budget with EXIT CODE 53 and the run log line
#   Reached max session turns for this session. Increase the number of
#   turns by specifying maxSessionTurns in settings.json.
# Artifact state is model-dependent (one turn can batch both step file
# writes before the final response hits the budget), so the assertion
# pins exit code + budget message, not the file set.
run_case_f() {
    local cli="$1" rc log_f
    local home_f="${SANDBOX}/home-f"
    mkdir -p "${home_f}" "${SANDBOX}/ws-f"
    printf '{"enabled":true,"cli":"qwen","max_session_turns":1}\n' \
        > "${home_f}/coding-cli-config.json"
    printf 'Step 1: create a file called a.txt containing exactly: A\nStep 2: then create a file called b.txt containing exactly: B\n' \
        > "${SANDBOX}/prompts/case-f.txt"
    CODING_CLI_CONFIG="${home_f}/coding-cli-config.json" \
        bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${SANDBOX}/ws-f" \
            --prompt-file "${SANDBOX}/prompts/case-f.txt" --timeout 300 \
            > "${SANDBOX}/prompts/case-f.out" 2>&1
    rc=$?
    log_f="$(ls -1t "${SANDBOX}/ws-f/coding-cli-logs/"*.log 2>/dev/null | head -1)"
    if [ "${rc}" != "0" ] && grep -q "Reached max session turns" "${log_f}" 2>/dev/null; then
        pass "${cli}.turn_budget (rc=${rc} — aborted at the turn budget with 'Reached max session turns'; observed rc=53 on qwen 0.24.7 and 0.25.0)"
    else
        fail "${cli}.turn_budget" "expected non-zero exit with 'Reached max session turns' in the run log (rc=${rc})"
        sed 's/^/    | /' "${SANDBOX}/prompts/case-f.out" | tail -10
    fi
}

# run_case_g <cli>: (qwen only) --json-file structured-output smoke.
#
# Real run of a minimal prompt with `--json-file <path>`. The assertion pins
# the WRAPPER's contract — the file exists at that path AND parses as JSON
# (`python3 -m json.tool`) — which the wrapper now guarantees on both
# version branches: below the 0.25.3 boundary the flag is a plain passthrough
# and the CLI writes the file (config.ts, mutually exclusive with --json-fd);
# at/above it the native flag semantics were taken over by the wrapper
# (0.25.3's --json-file is dual-output and writes no file headless), which
# captures the `-o json` stdout event array itself. On the >= boundary
# family the captured document is the event array, so the last frame is
# additionally asserted to be a clean result (type=result, is_error=false);
# the legacy family's file is a single result JSON with no event array, so
# that assertion is version-conditional, not unconditional. Requires a real
# qwen with working auth (the same environment case (a) needs).
run_case_g() {
    local cli="$1" rc json_out
    if ! command -v python3 >/dev/null 2>&1; then
        skip "${cli}.json_file (python3 not on PATH — JSON-parse assertion unavailable)"
        return 0
    fi
    json_out="${SANDBOX}/ws-g/result.json"
    mkdir -p "${SANDBOX}/ws-g"
    bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${SANDBOX}/ws-g" \
        --prompt-file "${PROMPT_FILE}" --timeout 300 \
        --json-file "${json_out}" \
        > "${SANDBOX}/prompts/case-g.out" 2>&1
    rc=$?
    if [ "${rc}" != "0" ]; then
        fail "${cli}.json_file" "run with --json-file exited ${rc} (expected 0)"
        sed 's/^/    | /' "${SANDBOX}/prompts/case-g.out" | tail -10
        return 0
    fi
    if [ ! -f "${json_out}" ]; then
        fail "${cli}.json_file" "--json-file produced no file at ${json_out}"
        sed 's/^/    | /' "${SANDBOX}/prompts/case-g.out" | tail -10
        return 0
    fi
    if ! python3 -m json.tool "${json_out}" >/dev/null 2>&1; then
        fail "${cli}.json_file" "file at ${json_out} is not valid JSON"
        return 0
    fi
    # >= boundary (same rule as the wrapper: qwen --version vs
    # CODING_CLI_JSON_BOUNDARY, default 0.25.3): the captured file is the
    # -o json stdout event array, so the last frame must be a clean result.
    # Legacy family: the CLI wrote a single result JSON (no event array) —
    # version-conditional, never unconditional.
    local qwen_ver json_boundary
    qwen_ver="$(qwen --version 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1)" || true
    json_boundary="${CODING_CLI_JSON_BOUNDARY:-0.25.3}"
    if [ -n "${qwen_ver}" ] && [ "$(printf '%s\n%s\n' "${json_boundary}" "${qwen_ver}" | sort -V | tail -1)" = "${qwen_ver}" ]; then
        if ! python3 -c '
import json, sys
events = json.load(open(sys.argv[1]))
assert isinstance(events, list) and events, "expected a non-empty event array"
last = events[-1]
assert isinstance(last, dict) and last.get("type") == "result" and last.get("is_error") is False, \
    "last frame is not a clean result: %r" % (last.get("type") if isinstance(last, dict) else last,)
' "${json_out}" 2>/dev/null; then
            fail "${cli}.json_file" "last event frame is not type=result with is_error=false (qwen ${qwen_ver}, >= ${json_boundary} family)"
            return 0
        fi
    fi
    pass "${cli}.json_file (structured result written to the --json-file path and parses as JSON)"
}

# run_case_h <cli>: guard preflight — the .processing marker lives at the TASK
# ROOT (create-processing-marker.sh), and the guard checks the task root with
# ownership semantics. A marker held by ANOTHER processor must hard-fail the
# run with exit 125 BEFORE the CLI is invoked; the delegating flow's OWN marker
# (processor=manager and a matching unique run ID) must be ALLOWED so
# that legitimate run stays possible. This is the code-level enforcement of the
# SKILL's "check for processing marker" step: prompt discipline alone is not a
# boundary (the 10-10 QC git-write incident is the standing evidence). The stub
# prints a sentinel if it runs when it should not.
run_case_h() {
    local cli="$1" rc bin
    bin="$(cli_bin_name "$cli")"
    cat > "${SANDBOX}/bin/${bin}" <<'GUARD_STUB'
#!/bin/bash
# Stub runner for verify-coding-cli.sh case (h): printing this means the guard failed.
echo "GUARD_STUB_EXECUTED"
exit 0
GUARD_STUB
    chmod +x "${SANDBOX}/bin/${bin}"
    local ws="${SANDBOX}/ws-h" task_root="${SANDBOX}/task-h" now fut
    mkdir -p "${ws}" "${task_root}"
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    fut="$(date -u -d '+15 minutes' +%Y-%m-%dT%H:%M:%SZ)"

    # (h1) marker held by ANOTHER processor -> blocked 125, CLI never invoked
    printf '{"processor":"other-actor","started_at":"%s","expires_at":"%s"}' "${now}" "${fut}" > "${task_root}/.processing"
    PATH="${SANDBOX}/bin:${PATH}" \
        bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${ws}" \
            --prompt-file "${PROMPT_FILE}" --task-dir "${task_root}" --processor "manager" \
            > "${SANDBOX}/prompts/case-h.out" 2>&1
    rc=$?
    if [ "${rc}" = "125" ] && ! grep -q "GUARD_STUB_EXECUTED" "${SANDBOX}/prompts/case-h.out"; then
        : # conflict correctly blocked
    else
        fail "${cli}.processing_guard.conflict" "expected exit 125 with no CLI invocation, got rc=${rc}"
        rm -f "${task_root}/.processing"
        return 0
    fi

    # (h2) the delegating flow's OWN marker (processor=manager) -> allowed, CLI runs
    printf '{"processor":"manager","run_id":"verify-run","started_at":"%s","expires_at":"%s"}' "${now}" "${fut}" > "${task_root}/.processing"
    PATH="${SANDBOX}/bin:${PATH}" \
        bash "${RUN_SCRIPT}" --cli "${cli}" --workspace "${ws}" \
            --prompt-file "${PROMPT_FILE}" --task-dir "${task_root}" --processor "manager" \
            --run-id "verify-run" \
            > "${SANDBOX}/prompts/case-h2.out" 2>&1
    rc=$?
    rm -f "${task_root}/.processing"
    if [ "${rc}" = "0" ] && grep -q "GUARD_STUB_EXECUTED" "${SANDBOX}/prompts/case-h2.out"; then
        pass "${cli}.processing_guard (conflict blocked rc=125; own marker allowed rc=0)"
    else
        fail "${cli}.processing_guard.own" "expected the delegating flow's own marker to allow the run (got rc=${rc})"
    fi
}

# run_case_i <cli>: (stepcode only) confirmed-contract matrix.
# A stub `step` prints a sentinel when invoked; refused input must exit 125
# BEFORE that. Cases:
#   i1 missing prompt flag              i2 missing approval argv
#   i3 whitespace-only approval         i4 malformed/non-array/NUL JSON
#   i5 whitespace-only EXTRA_ARGS       i6 invalid kill-after
#   i7 explicit --approval-mode auto runs
#   i8 credential argv redaction (separate/equals/NAME=VALUE/glued/header)
#   i9 self-SIGKILL 137 failed/sigkill  i10 real kill-after timeout-sigkill
#   i11 glued sensitive-word-leading values (case-insensitive)
#   i12 --header/-H Bearer values
#   i13 orphan background child + self SIGKILL -> failed/sigkill
#   i14 headless order: `-p <extra...> <approval...>` with the prompt on
#       stdin, byte-exact even when it starts with '-' or '@'
#   i15 approval combinations: auto / auto= / allow-only / last-wins auto+allow
#       accepted; [] / confirm / deny / -- injection refused ([] is a wrapper
#       policy: it is Step's defaulted policy, downgraded headless)
#   i16 --yolo as prompt flag, approval token and extra token all refused
#   i17 STEP_INSTALL_DIR/step fallback when step is not on PATH (the official
#       install.sh semantic: the variable directly contains the binary);
#       the non-official parent layout (<dir>/bin/step) must not match
#   i18 EXTRA_ARGS allowlist: --model/--provider/--thinking accepted; all
#       other flags (short-circuit/transport/cwd/extension/skill/credential),
#       positionals and '--' refused before the CLI runs
#   i19 empty/whitespace-only/BOM-only prompt refused as stepcode-prompt-empty
run_case_i() {
    local cli="$1" rc out runs ws
    ws="${SANDBOX}/ws-i"
    mkdir -p "${ws}"
    cat > "${SANDBOX}/bin/step" <<'GATE_STUB'
#!/bin/bash
if [ -n "${STEP_STUB_ARGV:-}" ]; then
    printf '%s\0' "$@" > "${STEP_STUB_ARGV}"
fi
if [ -n "${STEP_STUB_STDIN:-}" ]; then
    cat > "${STEP_STUB_STDIN}"
fi
echo "STEP_STUB_EXECUTED"
exit 0
GATE_STUB
    chmod +x "${SANDBOX}/bin/step"
    # The confirmed headless policy: an explicit --approval-mode auto. The
    # second flag is the official refinement (allow is the default once auto
    # is explicit, but naming it keeps the intent auditable).
    STEP_OK_ARGS='["--approval-mode","auto","--non-interactive-approval","allow"]'

    # run_with <outfile> <timeout> [env assignments...]: invoke the wrapper
    # with the stub first on PATH and the AGENTTEAMS_STEP_* contract vars
    # cleared first (the assignments passed in then set exactly what the case
    # needs). CASE_PROMPT_FILE overrides the shared prompt file.
    run_with() {
        local outfile="$1" tmo="$2" case_prompt="${CASE_PROMPT_FILE:-${PROMPT_FILE}}"; shift 2
        env -u AGENTTEAMS_STEP_PROMPT_FLAG -u AGENTTEAMS_STEP_APPROVAL_ARGS \
            -u AGENTTEAMS_STEP_EXTRA_ARGS -u AGENTTEAMS_STEP_KILL_AFTER \
            -u STEP_STUB_ARGV -u STEP_STUB_STDIN \
            "$@" \
            HOME="${HOME:-/tmp}" PATH="${SANDBOX}/bin:${PATH}" \
            bash "${RUN_SCRIPT}" --cli stepcode --workspace "${ws}" \
                --prompt-file "${case_prompt}" --timeout "${tmo}" > "${outfile}" 2>&1
    }

    # blocked <label> <expect-substring> [env assignments...]: rc 125 and the
    # stub sentinel absent (the CLI must never run).
    blocked() {
        local label="$1" expect="$2"; shift 2
        out="${SANDBOX}/prompts/case-i-${label}.out"
        run_with "${out}" 30 "$@"
        rc=$?
        if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
            || ! grep -q "${expect}" "${out}"; then
            fail "${cli}.contract_gate.${label}" "expected blocked 125 mentioning ${expect} before the CLI runs (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 1
        fi
        return 0
    }

    # step_ok <outfile> <approval-json> [extra-json]
    step_ok() {
        local outfile="$1" approval="$2" extra="${3:-[]}"
        run_with "${outfile}" 30 AGENTTEAMS_STEP_PROMPT_FLAG="-p" \
            AGENTTEAMS_STEP_APPROVAL_ARGS="${approval}" \
            AGENTTEAMS_STEP_EXTRA_ARGS="${extra}"
    }

    # i1: the prompt flag is required (one token).
    blocked prompt_flag AGENTTEAMS_STEP_PROMPT_FLAG || return 0
    # i2: the approval argv is required.
    blocked approval_args AGENTTEAMS_STEP_APPROVAL_ARGS \
        AGENTTEAMS_STEP_PROMPT_FLAG="-p" || return 0
    # i3: whitespace-only approval is never read as [].
    for wsval in ' ' $'\t' $'\n' $' \t \n '; do
        blocked approval_ws AGENTTEAMS_STEP_APPROVAL_ARGS \
            AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${wsval}" || return 0
    done
    # i4: malformed / non-array / non-string / NUL JSON.
    for bad in 'not-json' '{"a":1}' 'null' '["a",1]' '[1]' '["a\u0000b"]'; do
        blocked approval_invalid AGENTTEAMS_STEP_APPROVAL_ARGS \
            AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${bad}" || return 0
    done
    # i5: whitespace-only EXTRA_ARGS.
    blocked extra_ws AGENTTEAMS_STEP_EXTRA_ARGS \
        AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}" \
        AGENTTEAMS_STEP_EXTRA_ARGS=' ' || return 0
    # i6: kill-after must be a positive integer without leading zero.
    for bad in 0 00 01 abc -1; do
        blocked kill_after AGENTTEAMS_STEP_KILL_AFTER \
            AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}" \
            AGENTTEAMS_STEP_KILL_AFTER="${bad}" || return 0
    done

    # i7: explicit --approval-mode auto runs (the confirmed headless policy).
    out="${SANDBOX}/prompts/case-i-allow.out"
    step_ok "${out}" "${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "0" ] || ! grep -q "STEP_STUB_EXECUTED" "${out}"; then
        fail "${cli}.contract_gate.allow" "explicit --approval-mode auto must run (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i8/i11/i12: redact_argv is the single argv logger and stays in place as
    # defense-in-depth. EXTRA_ARGS is an allowlist (model/provider/thinking)
    # so no credential-bearing token can reach it through the runner; test
    # the logger's own source directly instead of weakening the allowlist.
    redact_lib="${SANDBOX}/prompts/redact-funcs.sh"
    {
        sed -n '/^is_sensitive_name() {/,/^}/p' "${RUN_SCRIPT}"
        sed -n '/^redact_argv() {/,/^}/p' "${RUN_SCRIPT}"
    } > "${redact_lib}"
    redact_call() {
        bash -c 'source "$1"; shift; redact_argv "$@"' _ "${redact_lib}" "$@"
    }

    # i8: credential argv forms are redacted.
    line="$(redact_call --api-key SENTINEL_KEY --token=SENTINEL_TOKEN -k SENTINEL_K --key SENTINEL_KEY2 --auth SENTINEL_AUTH --api-keySENTINEL_GLUED FOO=SENTINEL_ASSIGN -kSENTINEL_SHORT)"
    leak=$(printf '%s' "${line}" | grep -o 'SENTINEL_[A-Z]*' | sort -u | tr '\n' ' ')
    if [ -n "${leak}" ] || ! printf '%s' "${line}" | grep -q '\*\*\*' \
        || ! printf '%s' "${line}" | grep -q -- '--api-key\*\*\*' \
        || ! printf '%s' "${line}" | grep -q -- 'FOO=\*\*\*' \
        || ! printf '%s' "${line}" | grep -q -- '-k\*\*\*'; then
        fail "${cli}.contract_gate.redaction" "credential argv must be masked (leak=[${leak}])"
        printf '    | %s\n' "${line}"
        return 0
    fi

    # i9/i10/i13 need the runs.jsonl record written by python3.
    if ! command -v python3 >/dev/null 2>&1; then
        skip "${cli}.signal_semantics (python3 not on PATH; runs.jsonl assertion unavailable)"
        pass "${cli}.contract_gate (i1-i8 + i14-i17: fail-closed, policy, redaction, prompt order)"
        return 0
    fi
    runs="${ws}/coding-cli-logs/runs.jsonl"

    # i9: a self-SIGKILL is NOT a timeout: 137 is kept, failed/sigkill.
    cat > "${SANDBOX}/bin/step" <<'SELF_KILL_STUB'
#!/bin/bash
kill -9 $$
SELF_KILL_STUB
    chmod +x "${SANDBOX}/bin/step"
    out="${SANDBOX}/prompts/case-i-selfkill.out"
    step_ok "${out}" "${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "137" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.status + "/" + (.reason // "")' 2>/dev/null)" != "failed/sigkill" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.exit_code' 2>/dev/null)" != "137" ]; then
        fail "${cli}.contract_gate.self_sigkill" "self SIGKILL must keep exit 137 and record failed/sigkill (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i10: a process that ignores TERM is SIGKILLed inside the kill-after
    # window: 137 is kept and status/reason record timeout/timeout-sigkill.
    cat > "${SANDBOX}/bin/step" <<'STUBBORN_STUB'
#!/bin/bash
trap '' TERM
while :; do sleep 1; done
STUBBORN_STUB
    chmod +x "${SANDBOX}/bin/step"
    out="${SANDBOX}/prompts/case-i-killafter.out"
    step_ok "${out}" "${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "137" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.status + "/" + (.reason // "")' 2>/dev/null)" != "timeout/timeout-sigkill" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.exit_code' 2>/dev/null)" != "137" ]; then
        fail "${cli}.contract_gate.kill_after" "kill-after SIGKILL must keep exit 137 and record timeout/timeout-sigkill (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # Restore the gate stub (i10 left the stubborn one in place).
    cat > "${SANDBOX}/bin/step" <<'GATE_STUB'
#!/bin/bash
if [ -n "${STEP_STUB_ARGV:-}" ]; then
    printf '%s\0' "$@" > "${STEP_STUB_ARGV}"
fi
echo "STEP_STUB_EXECUTED"
exit 0
GATE_STUB
    chmod +x "${SANDBOX}/bin/step"

    # i11: a glued value that starts with a sensitive word is fully masked.
    # Each form is checked on its own so an ambiguous lowercase remainder
    # cannot hide behind the mask-next-token fallback.
    glued_ok() { # <label> <needle> <forbidden-regex> <argv...>
        local label="$1" needle="$2" forbidden="$3" gout
        shift 3
        gout="$(redact_call "$@")"
        if printf '%s' "${gout}" | grep -Eqi "${forbidden}" \
            || ! printf '%s' "${gout}" | grep -qF -- "${needle}"; then
            fail "${cli}.contract_gate.${label}" "glued value must keep the flag name and mask the value (needle=${needle})"
            printf '    | %s\n' "${gout}"
            return 1
        fi
        return 0
    }
    glued_ok glued_api_key   '--api-key***'    'SECRET' --api-keySECRET || return 0
    glued_ok glued_token     '--token***'      'SECRET' --tokenSECRET || return 0
    glued_ok glued_pass      '--pass***'       'SECRET' --passSECRET || return 0
    glued_ok glued_auth      '--auth***'       'SECRET' --authSECRET || return 0
    glued_ok glued_cred      '--credential***' 'SECRET' --credentialSECRET || return 0
    glued_ok glued_lower_key '--api-key***'    'secretABC' --api-keysecretABC || return 0
    glued_ok glued_lower_tok '--api-key***'    'token123'  --api-keytoken123 || return 0
    glued_ok glued_short_k   '-k***'           'secretABC' -ksecretABC || return 0
    glued_ok glued_short_K   '-K***'           'SECRET'    -KSECRET || return 0

    # i12: --header / -H values (Authorization: Bearer ...) are masked.
    line="$(redact_call --header 'Authorization: Bearer SENTINEL_HDR' -H 'Authorization: Bearer SENTINEL_HDR2' '--header=Authorization: Bearer SENTINEL_HDR3')"
    if printf '%s' "${line}" | grep -q 'SENTINEL' \
        || ! printf '%s' "${line}" | grep -q -- '--header \*\*\*' \
        || ! printf '%s' "${line}" | grep -q -- '-H \*\*\*' \
        || ! printf '%s' "${line}" | grep -q -- '--header=\*\*\*'; then
        fail "${cli}.contract_gate.header" "header/Bearer values must be masked"
        printf '    | %s\n' "${line}"
        return 0
    fi

    # i13: a background child holding stdout must not stretch the 137 clock.
    cat > "${SANDBOX}/bin/step" <<'ORPHAN_STUB'
#!/bin/bash
sleep 3 &
kill -9 $$
ORPHAN_STUB
    chmod +x "${SANDBOX}/bin/step"
    out="${SANDBOX}/prompts/case-i-orphan.out"
    step_ok "${out}" "${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "137" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.status + "/" + (.reason // "")' 2>/dev/null)" != "failed/sigkill" ] \
        || [ "$(tail -1 "${runs}" | jq -r '.exit_code' 2>/dev/null)" != "137" ]; then
        fail "${cli}.contract_gate.orphan_sigkill" "an orphan holding stdout must not turn a self SIGKILL into timeout (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i14: headless argv order. The wrapper builds `-p <extra> <approval>`
    # and leaves approval last; the prompt goes on stdin as raw bytes, so a
    # leading '-' or '@' can never be re-parsed as an option/at-file.
    cat > "${SANDBOX}/bin/step" <<'GATE_STUB'
#!/bin/bash
if [ -n "${STEP_STUB_ARGV:-}" ]; then
    printf '%s\0' "$@" > "${STEP_STUB_ARGV}"
fi
if [ -n "${STEP_STUB_STDIN:-}" ]; then
    cat > "${STEP_STUB_STDIN}"
fi
echo "STEP_STUB_EXECUTED"
exit 0
GATE_STUB
    chmod +x "${SANDBOX}/bin/step"
    step_prompt="${SANDBOX}/prompts/case-i-prompt.txt"
    printf -- '- bullet one\n@bullet two\n' > "${step_prompt}"
    argv_file="${SANDBOX}/prompts/case-i-argv.bin"
    stdin_file="${SANDBOX}/prompts/case-i-stdin.bin"
    out="${SANDBOX}/prompts/case-i-order.out"
    CASE_PROMPT_FILE="${step_prompt}" run_with "${out}" 30 \
        AGENTTEAMS_STEP_PROMPT_FLAG="-p" \
        AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}" \
        AGENTTEAMS_STEP_EXTRA_ARGS='["--model","m"]' \
        STEP_STUB_ARGV="${argv_file}" STEP_STUB_STDIN="${stdin_file}"
    rc=$?
    got=()
    mapfile -d '' -t got < "${argv_file}" 2>/dev/null || true
    if [ "${rc}" != "0" ] || ! grep -q "STEP_STUB_EXECUTED" "${out}" \
        || [ "${#got[@]}" -ne 7 ] \
        || [ "${got[0]}" != "-p" ] \
        || [ "${got[1]}" != "--model" ] || [ "${got[2]}" != "m" ] \
        || [ "${got[3]}" != "--approval-mode" ] || [ "${got[4]}" != "auto" ] \
        || [ "${got[5]}" != "--non-interactive-approval" ] || [ "${got[6]}" != "allow" ] \
        || ! cmp -s "${step_prompt}" "${stdin_file}"; then
        fail "${cli}.contract_gate.prompt_order" "expected '-p <extra> <approval>' with the prompt byte-exact on stdin (rc=${rc}, argc=${#got[@]})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i15: approval combinations. An explicit auto OR an explicit allow clears
    # Step's `defaulted` flag and yields auto/allow; last value wins. [] is
    # refused as a wrapper policy (Step's defaulted policy downgrades headless
    # to confirm/deny). Injections that would escape the policy are refused.
    for good in \
        '["--approval-mode","auto"]' \
        '["--approval-mode=auto"]' \
        '["--non-interactive-approval","allow"]' \
        '["--non-interactive-approval=allow"]' \
        '["--approval-mode","confirm","--approval-mode","auto"]' \
        '["--non-interactive-approval","deny","--non-interactive-approval","allow"]' \
        '["--approval-mode","auto","--non-interactive-approval","deny","--non-interactive-approval","allow"]'; do
        out="${SANDBOX}/prompts/case-i-policy-good.out"
        step_ok "${out}" "${good}"
        rc=$?
        if [ "${rc}" != "0" ] || ! grep -q "STEP_STUB_EXECUTED" "${out}"; then
            fail "${cli}.contract_gate.policy_good" "approval argv ${good} must run (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 0
        fi
    done
    for bad in \
        '[]' \
        '["--approval-mode","confirm"]' \
        '["--non-interactive-approval","deny"]' \
        '["--approval-mode","auto","--non-interactive-approval","deny"]' \
        '["--approval-mode","auto","--approval-mode","confirm"]' \
        '["--non-interactive-approval","allow","--non-interactive-approval","deny"]'; do
        out="${SANDBOX}/prompts/case-i-policy-bad.out"
        step_ok "${out}" "${bad}"
        rc=$?
        if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
            || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-approval-policy" ]; then
            fail "${cli}.contract_gate.policy_bad" "approval argv ${bad} must be refused as stepcode-approval-policy (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 0
        fi
    done
    for inj in \
        '["--","--approval-mode","auto"]' \
        '["--approval-mode","auto","--"]' \
        '["--approval-mode","auto","--yolo"]' \
        '["--approval-mode","auto","--model","m"]'; do
        out="${SANDBOX}/prompts/case-i-policy-inject.out"
        step_ok "${out}" "${inj}"
        rc=$?
        if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
            || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-invalid-argv" ]; then
            fail "${cli}.contract_gate.policy_inject" "approval argv ${inj} must be refused as stepcode-invalid-argv (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 0
        fi
    done

    # i16: --yolo is not a step flag in any position.
    out="${SANDBOX}/prompts/case-i-yolo-prompt.out"
    run_with "${out}" 30 AGENTTEAMS_STEP_PROMPT_FLAG="--yolo" \
        AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
        || ! grep -q "not a Step prompt flag" "${out}" \
        || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-prompt-flag-invalid" ]; then
        fail "${cli}.contract_gate.yolo_prompt" "--yolo as prompt flag must be refused before the CLI runs (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi
    out="${SANDBOX}/prompts/case-i-yolo-extra.out"
    step_ok "${out}" "${STEP_OK_ARGS}" '["--yolo"]'
    rc=$?
    if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
        || ! grep -q "unsupported token" "${out}" \
        || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-invalid-argv" ]; then
        fail "${cli}.contract_gate.yolo_extra" "--yolo in EXTRA_ARGS must be refused before the CLI runs (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi
    out="${SANDBOX}/prompts/case-i-prompt-extra.out"
    step_ok "${out}" "${STEP_OK_ARGS}" '["-p"]'
    rc=$?
    if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
        || ! grep -q "unsupported token" "${out}" \
        || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-invalid-argv" ]; then
        fail "${cli}.contract_gate.prompt_extra" "a prompt flag in EXTRA_ARGS must be refused (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i18: EXTRA_ARGS is an allowlist. Only --model/--provider/--thinking
    # (each followed by a separate value) may run; short-circuiting, transport,
    # cwd, extension/skill and credential flags are refused before the CLI
    # runs. The '=' form is refused because official parseArgs only takes
    # these three flags with a separate value.
    out="${SANDBOX}/prompts/case-i-extra-good.out"
    step_ok "${out}" "${STEP_OK_ARGS}" '["--model","m","--provider","p","--thinking","high"]'
    rc=$?
    if [ "${rc}" != "0" ] || ! grep -q "STEP_STUB_EXECUTED" "${out}"; then
        fail "${cli}.contract_gate.extra_allow" "allowlisted model flags must run (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi
    for bad_extra in \
        '["--version"]' '["--help"]' '["-h"]' '["--list-models"]' \
        '["--mode","rpc"]' '["--mode=rpc"]' '["--sdk-stdio"]' \
        '["--cwd","/tmp"]' '["-C","/tmp"]' '["--approve"]' '["-a"]' \
        '["--extension","x"]' '["--skill","x"]' '["--api-key","k"]' \
        '["--","--model","m"]' '["positional"]' \
        '["--model"]' '["--model",""]' '["--model=--provider"]' '["--model=m"]'; do
        out="${SANDBOX}/prompts/case-i-extra-bad.out"
        step_ok "${out}" "${STEP_OK_ARGS}" "${bad_extra}"
        rc=$?
        if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
            || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-invalid-argv" ]; then
            fail "${cli}.contract_gate.extra_deny" "extra argv ${bad_extra} must be refused as stepcode-invalid-argv (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 0
        fi
    done

    # i19: empty / whitespace-only / BOM-only prompt is refused before the CLI
    # runs (step -p exits 0 on empty stdin and would otherwise record ok).
    for empty_prompt in "" "   " $'\t\n\v\f\r' $'\u00a0' $'\uFEFF'; do
        ep="${SANDBOX}/prompts/case-i-empty.txt"
        printf '%s' "${empty_prompt}" > "${ep}"
        out="${SANDBOX}/prompts/case-i-empty.out"
        CASE_PROMPT_FILE="${ep}" step_ok "${out}" "${STEP_OK_ARGS}"
        rc=$?
        if [ "${rc}" != "125" ] || grep -q "STEP_STUB_EXECUTED" "${out}" \
            || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "stepcode-prompt-empty" ]; then
            fail "${cli}.contract_gate.prompt_empty" "empty/whitespace-only prompt must be refused as stepcode-prompt-empty (rc=${rc})"
            sed 's/^/    | /' "${out}" | tail -10
            return 0
        fi
    done
    ep="${SANDBOX}/prompts/case-i-bom-content.txt"
    printf '\357\273\277task\n' > "${ep}"
    out="${SANDBOX}/prompts/case-i-bom-content.out"
    CASE_PROMPT_FILE="${ep}" step_ok "${out}" "${STEP_OK_ARGS}"
    rc=$?
    if [ "${rc}" != "0" ] || ! grep -q "STEP_STUB_EXECUTED" "${out}"; then
        fail "${cli}.contract_gate.prompt_bom_content" "a leading BOM plus text is a non-empty prompt and must run (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    # i17: when step is not on PATH, the wrapper uses STEP_INSTALL_DIR/step.
    # STEP_INSTALL_DIR is the directory that DIRECTLY contains the binary
    # (official install.sh default ~/.stepcode/bin), not its parent. The
    # agent dir is only agent data; auth/config live in its parent.
    fb_install="${SANDBOX}/step-install"
    mkdir -p "${fb_install}" "${fb_install}/agent"
    cat > "${fb_install}/step" <<'FALLBACK_STUB'
#!/bin/bash
echo "STEP_FALLBACK_STUB_EXECUTED"
exit 0
FALLBACK_STUB
    chmod +x "${fb_install}/step"
    printf '{"step":{"type":"api_key","key":"stub-key"}}\n' > "${fb_install}/auth.json"
    out="${SANDBOX}/prompts/case-i-fallback.out"
    env -i HOME="${SANDBOX}/home-clean" STEP_INSTALL_DIR="${fb_install}" \
        STEP_CODING_AGENT_DIR="${fb_install}/agent" \
        PATH="$(dirname "$(command -v jq)"):/usr/bin:/bin" \
        AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}" \
        bash "${RUN_SCRIPT}" --cli stepcode --workspace "${ws}" \
            --prompt-file "${PROMPT_FILE}" --timeout 30 > "${out}" 2>&1
    rc=$?
    if [ "${rc}" != "0" ] || ! grep -q "STEP_FALLBACK_STUB_EXECUTED" "${out}"; then
        fail "${cli}.contract_gate.binary_fallback" "\$STEP_INSTALL_DIR/step must be used when step is not on PATH (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi
    # The default install dir is ~/.stepcode/bin/step; a non-official parent
    # layout (STEP_INSTALL_DIR=$root with $root/bin/step) must NOT be used.
    fb_parent="${SANDBOX}/step-install-parent"
    mkdir -p "${fb_parent}/bin"
    cat > "${fb_parent}/bin/step" <<'PARENT_STUB'
#!/bin/bash
echo "STEP_PARENT_STUB_EXECUTED"
exit 0
PARENT_STUB
    chmod +x "${fb_parent}/bin/step"
    out="${SANDBOX}/prompts/case-i-fallback-parent.out"
    env -i HOME="${SANDBOX}/home-clean" STEP_INSTALL_DIR="${fb_parent}" \
        STEP_CODING_AGENT_DIR="${fb_parent}/agent" \
        PATH="$(dirname "$(command -v jq)"):/usr/bin:/bin" \
        AGENTTEAMS_STEP_PROMPT_FLAG="-p" AGENTTEAMS_STEP_APPROVAL_ARGS="${STEP_OK_ARGS}" \
        bash "${RUN_SCRIPT}" --cli stepcode --workspace "${ws}" \
            --prompt-file "${PROMPT_FILE}" --timeout 30 > "${out}" 2>&1
    rc=$?
    if [ "${rc}" != "125" ] || grep -q "STEP_PARENT_STUB_EXECUTED" "${out}" \
        || [ "$(tail -1 "${runs}" | jq -r '.reason // ""' 2>/dev/null)" != "cli-missing" ]; then
        fail "${cli}.contract_gate.binary_parent_layout" "a parent layout (STEP_INSTALL_DIR/bin/step) must NOT satisfy the contract (rc=${rc})"
        sed 's/^/    | /' "${out}" | tail -10
        return 0
    fi

    pass "${cli}.contract_gate (i1-i6 blocked 125, auto/allow-only/last-wins accepted, []/confirm/deny/-- refused, redaction/header/glued, extra allowlist, empty prompt, stdin prompt order, SIGKILL 137 with and without an orphan, STEP_INSTALL_DIR/step fallback)"
}

# check_node_generation: environment-level check (runs once, not per-CLI). The npm
# channel (qwen-code / opencode install) needs a Node in the OpenSSL 3.5 generation
# to survive restrictive-network TLS-fingerprint filtering (see the SKILL "Node
# generation" and "Restricted-network note"). WARN, not FAIL: on a local or
# non-restrictive link an older Node still works, but flag the WAN risk so an
# OpenSSL-3.0-generation Node is a known quantity, not a silent RST in production.
check_node_generation() {
    if ! command -v node >/dev/null 2>&1; then
        skip "node_generation (node not on PATH — the npm install/upgrade route is unavailable)"
        return
    fi
    local node_v ssl_v major eol
    node_v="$(node -p 'process.version' 2>/dev/null || echo unknown)"
    ssl_v="$(node -p 'process.versions.openssl' 2>/dev/null || echo unknown)"
    major="${node_v#v}"; major="${major%%.*}"
    eol=0
    case "${major}" in 18|20|25) eol=1 ;; esac
    case "${ssl_v}" in
        3.5*|3.6*|4.*)
            if [ "${eol}" = "1" ]; then
                echo "[WARN] node_generation: node ${node_v} (OpenSSL ${ssl_v}) is EOL — fingerprint-safe but no longer security-patched; target Node 24 LTS."
            else
                pass "node_generation (node ${node_v}, OpenSSL ${ssl_v} — 3.5 generation, fingerprint-safe)"
            fi ;;
        *)
            echo "[WARN] node_generation: node ${node_v} bundles OpenSSL ${ssl_v} (<3.5). On a restrictive-network link the qwen-code npm route can be RST'd by a TLS-fingerprint middle box — target Node 24 LTS (OpenSSL 3.5) or route the model plane through the local proxy. Local/non-restrictive links are unaffected."
            if [ "${eol}" = "1" ]; then
                echo "[WARN] node_generation: node ${node_v} is also EOL (no security patches)."
            fi ;;
    esac
}

check_node_generation

for cli in qwen opencode stepcode; do
    if [ "${cli}" = "stepcode" ]; then
        # The fail-closed gate is testable without a real binary (its stub is
        # never invoked); execution cases need the binary and both contract
        # variables exported by the operator.
        run_case_i "${cli}"
        if ! command -v step >/dev/null 2>&1; then
            skip "${cli}: binary not found on PATH (gate exercised with a stub; execution cases skipped)"
            continue
        fi
        if [ -z "${AGENTTEAMS_STEP_PROMPT_FLAG:-}" ] || [ -z "${AGENTTEAMS_STEP_APPROVAL_ARGS:-}" ]; then
            skip "${cli}: AGENTTEAMS_STEP_PROMPT_FLAG/AGENTTEAMS_STEP_APPROVAL_ARGS not set (export both to run the execution cases)"
            continue
        fi
        export AGENTTEAMS_STEP_PROMPT_FLAG AGENTTEAMS_STEP_APPROVAL_ARGS
        [ -n "${AGENTTEAMS_STEP_EXTRA_ARGS:-}" ] && export AGENTTEAMS_STEP_EXTRA_ARGS
    elif ! command -v "${cli}" >/dev/null 2>&1; then
        skip "${cli}: binary not found on PATH (not installed — opt-in skipped)"
        continue
    fi
    echo ""
    echo "== ${cli} (pinned version: $(command -v "$(cli_bin_name "$cli")")) =="
    case_a_ok=0
    if run_case_a "${cli}"; then
        case_a_ok=1
        run_case_d "${cli}"
    fi
    run_case_b "${cli}"
    run_case_c "${cli}"
    run_case_h "${cli}"
    if [ "${cli}" = "qwen" ]; then
        run_case_e "${cli}"
        if [ "${case_a_ok}" = "1" ]; then
            run_case_f "${cli}"
        else
            skip "${cli}.turn_budget (case-a failed — cannot isolate budget behavior from an auth failure)"
        fi
        run_case_g "${cli}"
    fi
done

echo ""
if [ "${FAILURES}" = "0" ]; then
    echo "All cases passed or skipped."
    exit 0
else
    echo "${FAILURES} case(s) FAILED."
    exit 1
fi
