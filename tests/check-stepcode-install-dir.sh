#!/bin/bash
# check-stepcode-install-dir.sh — regression for the official StepCode
# install-dir layout: STEP_INSTALL_DIR is the directory that DIRECTLY contains
# `step` (install.sh: INSTALL_DIR=~/.stepcode/bin, writes ${INSTALL_DIR}/step).
#
# Usage:
#   bash tests/check-stepcode-install-dir.sh [--real]
#
# Without --real a stub `step` is placed at $STEP_INSTALL_DIR/step. With
# --real the official installer is downloaded and run with
# `--install-dir <dir>`; if that is unavailable (offline / installer failure)
# the test prints a NOTE and falls back to the stub, so the layout assertion
# still runs. Set STEPCODE_REAL_BIN_DIR=<dir> to reuse an existing official
# installation instead of downloading. Either way the test proves detection
# and execution find $STEP_INSTALL_DIR/step rather than the non-official
# $STEP_INSTALL_DIR/bin/step.
set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DETECT_SCRIPT="${REPO_ROOT}/manager/agent/skills/coding-cli-management/scripts/detect-available-cli.sh"
RUN_SCRIPT="${REPO_ROOT}/manager/agent/skills/coding-cli-management/scripts/run-coding-cli.sh"
for f in "${DETECT_SCRIPT}" "${RUN_SCRIPT}"; do
    [ -f "$f" ] || { echo "FAIL setup (missing $f)"; exit 1; }
done
command -v jq >/dev/null 2>&1 || { echo "[SKIP] check-stepcode-install-dir (jq not found)"; exit 0; }

MODE="stub"
[ "${1:-}" = "--real" ] && MODE="real"

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
HOME_DIR="${TMP}/home"
INSTALL_DIR="${TMP}/stepbin"
AGENT_DIR="${TMP}/agent"
WORKSPACE="${TMP}/ws"
AUTH_FILE="${TMP}/auth.json"
mkdir -p "${HOME_DIR}" "${INSTALL_DIR}" "${AGENT_DIR}" "${WORKSPACE}"
printf '{"step":{"type":"api_key","key":"stub-key"}}\n' > "${AUTH_FILE}"

REAL=0
if [ "${MODE}" = "real" ]; then
    if [ -n "${STEPCODE_REAL_BIN_DIR:-}" ] && [ -x "${STEPCODE_REAL_BIN_DIR}/step" ]; then
        # Reuse an existing official `--install-dir` installation (the dir
        # directly contains `step`) instead of re-downloading the release.
        INSTALL_DIR="${STEPCODE_REAL_BIN_DIR}"
        REAL=1
        echo "[INFO] real StepCode reused from \$STEPCODE_REAL_BIN_DIR: $("${INSTALL_DIR}/step" --version 2>/dev/null | head -1)"
    else
        INSTALLER="${TMP}/install.sh"
        if command -v curl >/dev/null 2>&1 \
            && curl -fsSL --max-time 90 https://static-openapi.stepfun.com/stepcode/install.sh -o "${INSTALLER}" \
            && HOME="${HOME_DIR}" STEP_INSTALL_DIR="${INSTALL_DIR}" \
                timeout 300 bash "${INSTALLER}" --install-dir "${INSTALL_DIR}" > "${TMP}/install.log" 2>&1 \
            && [ -x "${INSTALL_DIR}/step" ]; then
            REAL=1
            echo "[INFO] real StepCode installed: $(HOME="${HOME_DIR}" "${INSTALL_DIR}/step" --version 2>/dev/null | head -1)"
        else
            echo "[NOTE] real StepCode 0.1.9 install unavailable or too slow (offline / installer failure); using a stub at \$STEP_INSTALL_DIR/step"
            [ -f "${TMP}/install.log" ] && sed 's/^/    | /' "${TMP}/install.log" | tail -5
        fi
    fi
fi
if [ "${REAL}" = "0" ]; then
    cat > "${INSTALL_DIR}/step" <<'STEP_STUB'
#!/bin/bash
echo "STEP_STUB_EXECUTED"
exit 0
STEP_STUB
    chmod +x "${INSTALL_DIR}/step"
fi

TOOLPATH="$(dirname "$(command -v jq)")"
BASE_ENV=(HOME="${HOME_DIR}" PATH="${TOOLPATH}:/usr/bin:/bin"
    STEP_INSTALL_DIR="${INSTALL_DIR}"
    STEP_CODING_AGENT_DIR="${AGENT_DIR}"
    STEPCODE_AUTH_PATH="${AUTH_FILE}")

FAIL=0
DETECT_OUT="$(env -i "${BASE_ENV[@]}" bash "${DETECT_SCRIPT}" 2>&1)"
DETECT_RC=$?
AVAILABLE="$(printf '%s' "${DETECT_OUT}" | jq -r '.available | index("stepcode")' 2>/dev/null)"
BINARY="$(printf '%s' "${DETECT_OUT}" | jq -r '.details.stepcode.binary' 2>/dev/null)"
if [ "${DETECT_RC}" != "0" ] || [ "${AVAILABLE}" = "null" ] || [ "${BINARY}" != "true" ]; then
    echo "[FAIL] detect did not find \$STEP_INSTALL_DIR/step (rc=${DETECT_RC}, available=${AVAILABLE}, binary=${BINARY})"
    printf '%s\n' "${DETECT_OUT}" | sed 's/^/    | /'
    FAIL=1
else
    echo "[PASS] detect finds \$STEP_INSTALL_DIR/step"
fi

PROMPT_FILE="${TMP}/prompt.txt"
printf 'Reply with OK.\n' > "${PROMPT_FILE}"
RUN_OUT="$(env -i "${BASE_ENV[@]}" \
    AGENTTEAMS_STEP_PROMPT_FLAG="-p" \
    AGENTTEAMS_STEP_APPROVAL_ARGS='["--approval-mode","auto","--non-interactive-approval","allow"]' \
    bash "${RUN_SCRIPT}" --cli stepcode --workspace "${WORKSPACE}" \
        --prompt-file "${PROMPT_FILE}" --timeout 20 2>&1)"
RUN_RC=$?
case "${RUN_OUT}" in
    *cli-missing*|*"not found under its data directory"*)
        echo "[FAIL] runner reported cli-missing for \$STEP_INSTALL_DIR/step (rc=${RUN_RC})"
        printf '%s\n' "${RUN_OUT}" | sed 's/^/    | /' | tail -10
        FAIL=1
        ;;
    *STEP_STUB_EXECUTED*)
        if [ "${REAL}" = "1" ] || [ "${RUN_RC}" != "0" ]; then
            echo "[FAIL] stub sentinel appeared with the real binary or a non-zero rc (rc=${RUN_RC})"
            FAIL=1
        else
            echo "[PASS] runner executes \$STEP_INSTALL_DIR/step (stub, rc=0)"
        fi
        ;;
    *)
        if [ "${RUN_RC}" = "125" ]; then
            echo "[FAIL] runner refused the official install layout (rc=125)"
            printf '%s\n' "${RUN_OUT}" | sed 's/^/    | /' | tail -10
            FAIL=1
        elif [ "${REAL}" = "1" ]; then
            echo "[PASS] runner started the real step from \$STEP_INSTALL_DIR/step (rc=${RUN_RC}; a non-zero code is expected without a live credential)"
        else
            echo "[FAIL] stub was not executed (rc=${RUN_RC})"
            printf '%s\n' "${RUN_OUT}" | sed 's/^/    | /' | tail -10
            FAIL=1
        fi
        ;;
esac

exit "${FAIL}"
