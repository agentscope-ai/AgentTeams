#!/bin/bash

# Coding-CLI home: QwenPaw persists QWENPAW_WORKING_DIR (not $HOME);
# OpenClaw/Hermes use their MinIO-synced $HOME.
if [ -n "${QWENPAW_WORKING_DIR:-}" ]; then HOME="$QWENPAW_WORKING_DIR"; export HOME; fi
_cli_prefix="${AGENTTEAMS_CODING_CLI_PREFIX:-${QWENPAW_WORKING_DIR:-$HOME}/.coding-cli}"
if [ -d "$_cli_prefix/bin" ]; then PATH="$_cli_prefix/bin:$PATH"; export PATH; fi
# Step Code layout (stepfun-ai/Step-Code, environment.ts / auth.ts / install.sh):
#   agent dir   = STEP_CODING_AGENT_DIR or <config-dir>/agent (default ~/.stepcode/agent)
#   config root = parent of the agent dir; auth.json/config.toml/models.json live there
#   auth path   = STEPCODE_AUTH_PATH or <config-root>/auth.json
#   install dir = STEP_INSTALL_DIR; the directory that DIRECTLY contains `step`
#                 (installer default ~/.stepcode/bin, not a parent directory)
#   binary      = PATH first, then <install-dir>/step (default ~/.stepcode/bin/step)
# Env overrides follow the official .trim() semantics (Unicode whitespace + BOM).
_step_trim() {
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
_step_home="${HOME:-/}"
while [ "${#_step_home}" -gt 1 ] && [ "${_step_home%/}" != "$_step_home" ]; do
    _step_home="${_step_home%/}"
done
_step_config_dir="$(_step_trim "${STEPCODE_CONFIG_DIR:-}")"
[ -n "$_step_config_dir" ] || _step_config_dir=".stepcode"
# Official uses path.join(HOME, configDir): an absolute configDir is appended
# under HOME rather than replacing it.
while [ "${_step_config_dir#/}" != "$_step_config_dir" ]; do
    _step_config_dir="${_step_config_dir#/}"
done
while [ "${#_step_config_dir}" -gt 1 ] && [ "${_step_config_dir%/}" != "$_step_config_dir" ]; do
    _step_config_dir="${_step_config_dir%/}"
done
if [ -z "$_step_config_dir" ]; then
    _step_default_root="$_step_home"
elif [ "$_step_home" = "/" ]; then
    _step_default_root="/$_step_config_dir"
else
    _step_default_root="$_step_home/$_step_config_dir"
fi
_step_agent_dir="$(_step_trim "${STEP_CODING_AGENT_DIR:-}")"
[ -n "$_step_agent_dir" ] || _step_agent_dir="$_step_default_root/agent"
while [ "${#_step_agent_dir}" -gt 1 ] && [ "${_step_agent_dir%/}" != "$_step_agent_dir" ]; do
    _step_agent_dir="${_step_agent_dir%/}"
done
case "$_step_agent_dir" in
    /)   _step_config_root="/" ;;
    */*) _step_config_root="${_step_agent_dir%/*}"; [ -n "$_step_config_root" ] || _step_config_root="/" ;;
    *)   _step_config_root="." ;;
esac
_step_auth_override="$(_step_trim "${STEPCODE_AUTH_PATH:-}")"
_step_auth_path="${_step_auth_override:-$_step_config_root/auth.json}"
_step_install_dir="$(_step_trim "${STEP_INSTALL_DIR:-}")"
[ -n "$_step_install_dir" ] || _step_install_dir="$_step_home/.stepcode/bin"
while [ "${#_step_install_dir}" -gt 1 ] && [ "${_step_install_dir%/}" != "$_step_install_dir" ]; do
    _step_install_dir="${_step_install_dir%/}"
done
# Append (not prepend) the install dir so a `step` already on PATH wins.
PATH="$PATH:$_step_install_dir"; export PATH
# Detect available AI coding CLI tools and their config/auth surfaces
# Output: JSON with available tools and details
# Usage: bash detect-available-cli.sh
#
# A CLI is "available" when its binary is on PATH AND at least one
# config/auth surface exists:
#   claude/gemini          : $HOME/.claude / $HOME/.gemini directory
#   qodercli               : $QODER_CONFIG_DIR (default $HOME/.qoder) directory,
#                            OR a non-empty QODER_PERSONAL_ACCESS_TOKEN (PAT)
#                            env var — presence = configured, not verified
#   qwen                   : $HOME/.qwen directory, OR env-based auth
#   opencode                : $HOME/.config/opencode directory,
#                             $HOME/.local/share/opencode/auth.json file
#                             (credentials from `opencode auth login`),
#                             OR env-based auth
#   stepcode (StepFun Step Code; binary `step`) : the `step` binary (PATH or
#                             <install-dir>/step),
#                             AND a parsed Step credential in
#                             <config-root>/auth.json (or STEPCODE_AUTH_PATH),
#                             OR a STEP_API_KEY env var with at least one
#                             non-whitespace character.
#                             agent dir = STEP_CODING_AGENT_DIR or
#                             <config-dir>/agent; config root is its PARENT.
#                             install dir = STEP_INSTALL_DIR (the directory
#                             that directly contains `step`; installer
#                             default ~/.stepcode/bin).
#                             auth.json must parse and contain a Step
#                             credential (`{}`/invalid/other-provider files and
#                             the `<your_api_key>` placeholder are not
#                             configured). The key value is never output.
#                             A non-empty ~/.stepcode directory alone is NOT
#                             evidence: the installer always creates bin/ and
#                             logs/.
#
# Env-based auth: only the presence of env var NAMES is checked, by listing
# current variable names with `printenv | cut -d= -f1` and comparing names.
# Values are never read into the output, echoed, or stored.
#
# Env var names checked (names only, never values):
#   qwen (verified against qwen 0.25.0):
#     DASHSCOPE_API_KEY        Qwen Cloud provider key; referenced by this
#                              repo's installer (bash <(curl -fsSL https://agentteams.cloud/install.sh))
#     QWEN_OAUTH_DYNAMIC_TOKEN OAuth dynamic-token form; found in the qwen
#                              0.25.0 CLI bundle
#     QWEN_API_KEY             provider key for the qwen endpoint; found in
#                              the qwen 0.25.0 CLI bundle
#     OPENAI_API_KEY           provider key for `qwen --auth-type openai`
#     ANTHROPIC_API_KEY        provider key for `qwen --auth-type anthropic`
#     GEMINI_API_KEY           provider key for `qwen --auth-type gemini`
#     GOOGLE_API_KEY           alternate Gemini provider key
#   opencode (per opencode.ai/docs/providers):
#     OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY,
#     GEMINI_API_KEY, XAI_API_KEY
#   stepcode (StepFun Step Code, verified against the official CLI contract):
#     STEP_API_KEY             the only Step credential env var - requires at
#                              least one non-whitespace character (not a
#                              names-only check), so an empty/blank value is
#                              not "configured". (The old STEPCODE_API_KEY
#                              name is NOT read by `step`.)
# (qodercli's QODER_PERSONAL_ACCESS_TOKEN is checked separately as a non-empty
#  -n test — not a names-only check — so an empty PAT is not "configured"; see
#  the qodercli case below.)
#
# `details` records which surface(s) matched: config_source.dir,
# config_source.share_file (opencode auth.json), config_source.env (array of
# matched env var NAMES). It never contains any credential value.

result='{"available":[],"details":{}}'

# Names of the env vars currently set (names only; values are discarded by cut).
current_env_names="$(printenv | cut -d= -f1)"

# env_names_set <space-separated names> -> the subset that is currently set
env_names_set() {
    local wanted="$1" name found=""
    for name in $wanted; do
        if printf '%s\n' "$current_env_names" | grep -qx -- "$name"; then
            found="${found} ${name}"
        fi
    done
    printf '%s' "$found"
}

# step_auth_has_credential <path> -> 0 only for a parsed auth.json with a
# Step credential. `{}`, malformed text, and files holding only other
# providers are logout/empty states, not authentication. Legacy top-level
# {"apiKey": "..."} files are accepted for migration; the current Pi-shaped
# form is {"step": {"access"|"key": "..."}}. Credential values are never
# printed.
step_auth_has_credential() {
    local path="$1"
    [ -f "$path" ] && [ -s "$path" ] || return 1
    jq -e '
      type == "object" and (
        ((.apiKey? | type) == "string"
          and (.apiKey | test("\\S"))
          and .apiKey != "<your_api_key>")
        or
        ((.step? | type) == "object" and (
          ((.step.access? | type) == "string"
            and (.step.access | test("\\S"))
            and .step.access != "<your_api_key>")
          or ((.step.key? | type) == "string"
            and (.step.key | test("\\S"))
            and .step.key != "<your_api_key>")
        ))
      )
    ' "$path" >/dev/null 2>&1
}

# to_json_array <space-separated names> -> JSON array literal of the names
to_json_array() {
    local name arr=""
    for name in $1; do
        arr="${arr}${arr:+, }\"$name\""
    done
    printf '[%s]' "$arr"
}

QWEN_ENV_NAMES="DASHSCOPE_API_KEY QWEN_OAUTH_DYNAMIC_TOKEN QWEN_API_KEY OPENAI_API_KEY ANTHROPIC_API_KEY GEMINI_API_KEY GOOGLE_API_KEY"
OPENCODE_ENV_NAMES="OPENAI_API_KEY ANTHROPIC_API_KEY OPENROUTER_API_KEY GEMINI_API_KEY XAI_API_KEY"

for cli in claude gemini qodercli qwen opencode stepcode; do
    binary="$cli"
    # `stepcode` is AgentTeams' logical runner name; the installed binary is
    # `step` (StepFun Step Code). Detection and execution both use `step`.
    [ "$cli" = "stepcode" ] && binary="step"
    binary_ok=false
    config_ok=false
    cfg_dir=false
    cfg_share_file=false
    env_found=""

    if command -v "$binary" &>/dev/null; then
        binary_ok=true
    fi

    case "$cli" in
        claude)   [ -d "$HOME/.claude" ]  && { config_ok=true; cfg_dir=true; } ;;
        gemini)   [ -d "$HOME/.gemini" ]  && { config_ok=true; cfg_dir=true; } ;;
        qodercli)
            # Qoder: config dir honors Qoder's QODER_CONFIG_DIR (default
            # ~/.qoder); a NON-EMPTY QODER_PERSONAL_ACCESS_TOKEN is env-based
            # PAT auth — an empty or unset value is NOT configured
            # (docs.qoder.com/cli/authentication). Test -n on the variable
            # directly (its value is never read into output) rather than
            # env_names_set, which only tests the variable name and would treat
            # an empty PAT as set. Matches the Worker-env flow (#1306) where the
            # PAT is injected into the executing Worker without interactive login.
            qoder_cfg_dir="${QODER_CONFIG_DIR:-$HOME/.qoder}"
            [ -d "$qoder_cfg_dir" ] && { config_ok=true; cfg_dir=true; }
            if [ -n "${QODER_PERSONAL_ACCESS_TOKEN:-}" ]; then
                config_ok=true
                env_found="QODER_PERSONAL_ACCESS_TOKEN"
            fi
            ;;
        qwen)
            [ -d "$HOME/.qwen" ] && { config_ok=true; cfg_dir=true; }
            env_found="$(env_names_set "$QWEN_ENV_NAMES")"
            [ -n "$env_found" ] && config_ok=true
            ;;
        opencode)
            [ -d "$HOME/.config/opencode" ] && { config_ok=true; cfg_dir=true; }
            [ -f "$HOME/.local/share/opencode/auth.json" ] && { config_ok=true; cfg_share_file=true; }
            env_found="$(env_names_set "$OPENCODE_ENV_NAMES")"
            [ -n "$env_found" ] && config_ok=true
            ;;
        stepcode)
            # Official contract (stepfun-ai/Step-Code): binary `step`; auth is
            # STEP_API_KEY or <config-root>/auth.json (or STEPCODE_AUTH_PATH).
            # The config root is the PARENT of the agent dir, not the agent
            # dir itself; the install dir is separate (STEP_INSTALL_DIR).
            # auth.json must parse and contain a Step credential: `{}`,
            # malformed text and other-provider files are logout/empty
            # states. The directory alone is never evidence.
            if step_auth_has_credential "$_step_auth_path"; then
                config_ok=true
                cfg_share_file=true
            fi
            if [ -n "${STEP_API_KEY:-}" ]; then
                case "${STEP_API_KEY}" in
                    *[![:space:]]*)
                        config_ok=true
                        env_found="STEP_API_KEY"
                        ;;
                esac
            fi
            ;;
    esac

    if $binary_ok && $config_ok; then
        result=$(echo "$result" | jq --arg c "$cli" '.available += [$c]')
    fi

    # Uniform details schema for all runners: config_source reports which
    # surface(s) matched (dir / share_file / env), so `config: true` is
    # never left unexplained.
    env_array=$(to_json_array "$env_found")
    result=$(echo "$result" | jq \
        --arg c "$cli" \
        --argjson b "$binary_ok" \
        --argjson co "$config_ok" \
        --argjson dir "$cfg_dir" \
        --argjson sf "$cfg_share_file" \
        --argjson env "$env_array" \
        '.details[$c] = {binary: $b, config: $co, config_source: {dir: $dir, share_file: $sf, env: $env}}')
done

echo "$result"
