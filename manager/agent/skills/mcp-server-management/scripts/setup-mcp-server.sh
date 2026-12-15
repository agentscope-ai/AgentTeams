#!/bin/bash
# setup-mcp-server.sh - Create or update an MCP Server on Higress
#
# Unified script for all MCP server types. Handles:
#   1. DNS service source registration (auto-extracted from YAML or explicit)
#   2. YAML credential substitution (unified key: accessToken)
#   3. MCP Server creation/update via PUT (upsert)
#   4. Manager config/mcporter.json update
#   5. Worker consumer authorization + config/mcporter.json update/creation
#
# Usage:
#   bash setup-mcp-server.sh <server-name> --credential-file <path|-> [--yaml-file <path>] [--api-domain <domain>]
#
# Arguments:
#   server-name       MCP server name (e.g., "github", "weather").
#                     For built-in templates, looks up references/mcp-<server-name>.yaml.
#                     For custom services, use --yaml-file to provide the YAML config.
#   --credential-file  Read your credential from a private file or - for stdin.
#
# Options:
#   --yaml-file <path>      Path to a user-provided YAML config file. Required when no
#                           built-in template exists for the given server-name.
#   --api-domain <domain>   Explicit [http[s]://]host[:port] for your DNS service source.
#                           Bare hosts (no scheme) default to HTTPS/443, and an explicit
#                           port defaults to HTTP except on 443/8443 (TLS convention ports);
#                           prefix http:// or https:// to force a scheme.
#                           If provided, skips auto-extraction from YAML template.
#                           Required when the template URLs use variables instead of literal domains.
#
# All YAML configs use a unified credential key: "accessToken" in server.config.
# The script substitutes accessToken: "" with the real credential value.
#
# Examples:
#   bash setup-mcp-server.sh github --credential-file /run/secrets/github
#   bash setup-mcp-server.sh weather --credential-file /run/secrets/weather --yaml-file /tmp/mcp-weather.yaml
#
# Prerequisites:
#   - Higress admin credentials, or an existing HIGRESS_COOKIE_FILE session
#   - AGENTTEAMS_AI_GATEWAY_DOMAIN env var
#   - HIGRESS_CONSOLE_URL (defaults to http://127.0.0.1:8001)

set +x
set -euo pipefail
source /opt/agentteams/scripts/lib/agentteams-env.sh
source /opt/agentteams/scripts/lib/gateway-api.sh

# ============================================================
# Parse arguments
# ============================================================
SERVER_NAME=""
CREDENTIAL_FILE=""
EXPLICIT_API_DOMAIN=""
EXPLICIT_YAML_FILE=""

# Parse positional args and options
POSITIONAL=()
while [ $# -gt 0 ]; do
    case "$1" in
        --credential-file)
            CREDENTIAL_FILE="${2:-}"
            shift 2
            ;;
        --api-domain)
            EXPLICIT_API_DOMAIN="${2:-}"
            shift 2
            ;;
        --yaml-file)
            EXPLICIT_YAML_FILE="${2:-}"
            shift 2
            ;;
        *)
            POSITIONAL+=("$1")
            shift
            ;;
    esac
done

SERVER_NAME="${POSITIONAL[0]:-}"
if [ "${#POSITIONAL[@]}" -ne 1 ] || [ -z "${SERVER_NAME}" ] || [ -z "${CREDENTIAL_FILE}" ]; then
    echo "Usage: $0 <server-name> --credential-file <path|-> [--yaml-file <path>] [--api-domain <domain>]" >&2
    exit 1
fi

if [ "${CREDENTIAL_FILE}" = "-" ]; then
    CREDENTIAL_VALUE=$(cat)
elif [ -f "${CREDENTIAL_FILE}" ] && [ -r "${CREDENTIAL_FILE}" ]; then
    CREDENTIAL_VALUE=$(<"${CREDENTIAL_FILE}")
else
    echo "ERROR: You must provide a readable credential file." >&2
    exit 1
fi
if [[ -z "${CREDENTIAL_VALUE}" || "${CREDENTIAL_VALUE}" == *$'\n'* ]]; then
    echo "ERROR: Your credential must be a single non-empty line." >&2
    exit 1
fi

MCP_SERVER_NAME="mcp-${SERVER_NAME}"
REFERENCES_DIR="/opt/agentteams/agent/skills/mcp-server-management/references"
BUILTIN_YAML="${REFERENCES_DIR}/mcp-${SERVER_NAME}.yaml"

# Cloud mode: MCP Server management via script is not yet supported
if [ "${AGENTTEAMS_RUNTIME:-}" = "aliyun" ]; then
    log "ERROR: MCP Server management via this script is not yet supported in cloud mode (AGENTTEAMS_RUNTIME=aliyun)."
    log "Please manage MCP Servers through the Alibaba Cloud AI Gateway console instead."
    log "Cloud MCP Server support will be added in a future release."
    exit 1
fi

gateway_ensure_mcp_session

# Resolve YAML file: --yaml-file > built-in template
MCP_YAML_FILE=""
if [ -n "${EXPLICIT_YAML_FILE}" ]; then
    if [ ! -f "${EXPLICIT_YAML_FILE}" ]; then
        log "ERROR: Specified YAML file not found: ${EXPLICIT_YAML_FILE}"
        exit 1
    fi
    MCP_YAML_FILE="${EXPLICIT_YAML_FILE}"
    log "Using user-provided YAML: ${MCP_YAML_FILE}"
elif [ -f "${BUILTIN_YAML}" ]; then
    MCP_YAML_FILE="${BUILTIN_YAML}"
    log "Using built-in template: ${MCP_YAML_FILE}"
else
    log "ERROR: No built-in template found for '${SERVER_NAME}' (looked for ${BUILTIN_YAML})"
    log "For custom MCP services, provide the YAML config via --yaml-file:"
    log ""
    log "  bash $0 ${SERVER_NAME} --credential-file <path> --yaml-file <path> [--api-domain <domain>]"
    log ""
    log "Available built-in templates:"
    ls "${REFERENCES_DIR}"/mcp-*.yaml 2>/dev/null | sed 's|.*/mcp-||;s|\.yaml||;s|^|  |' || echo "  (none)"
    exit 1
fi

AI_GATEWAY_DOMAIN="${AGENTTEAMS_AI_GATEWAY_DOMAIN:-aigw-local.agentteams.io}"
CONSOLE_URL="${_HIGRESS_CONSOLE_URL}"

# ============================================================
# Helper functions (same as setup-higress.sh)
# ============================================================
higress_api() {
    local method="$1"
    local path="$2"
    local desc="$3"
    shift 3
    local body="$*"

    local tmpfile
    tmpfile=$(mktemp)
    local http_code
    http_code=$(gateway_mcp_request "${path}" -s -o "${tmpfile}" -w '%{http_code}' -X "${method}" \
        -H 'Content-Type: application/json' \
        --data-binary @- <<<"${body}" 2>/dev/null) || true
    local response
    response=$(cat "${tmpfile}" 2>/dev/null)
    rm -f "${tmpfile}"

    if echo "${response}" | grep -q '<!DOCTYPE html>' 2>/dev/null; then
        log "ERROR: ${desc} ... got HTML page (session expired?). Re-login needed."
        return 1
    fi
    if [ "${http_code}" = "401" ] || [ "${http_code}" = "403" ]; then
        log "ERROR: ${desc} ... HTTP ${http_code} auth failed"
        return 1
    fi
    if echo "${response}" | grep -q '"success":true' 2>/dev/null; then
        log "${desc} ... OK"
    elif [ "${http_code}" = "409" ]; then
        log "${desc} ... already exists, skipping"
    elif echo "${response}" | grep -q '"success":false' 2>/dev/null; then
        log "WARNING: ${desc} ... FAILED (HTTP ${http_code})"
    elif [ "${http_code}" = "200" ] || [ "${http_code}" = "201" ] || [ "${http_code}" = "204" ]; then
        log "${desc} ... OK (HTTP ${http_code})"
    else
        log "WARNING: ${desc} ... unexpected (HTTP ${http_code})"
    fi
}

higress_get() {
    local path="$1"
    local tmpfile
    tmpfile=$(mktemp)
    local http_code
    http_code=$(gateway_mcp_request "${path}" -s -o "${tmpfile}" -w '%{http_code}' -X GET 2>/dev/null) || true
    local body
    body=$(cat "${tmpfile}" 2>/dev/null)
    rm -f "${tmpfile}"
    if [ "${http_code}" = "200" ]; then
        echo "${body}"
    fi
}

# ============================================================
# Step 1: Service source registration
# Priority: --api-domain flag > auto-extract from YAML template URL.
# If neither yields a domain, exit with error.
# ============================================================
log "Step 1: Registering service source for ${MCP_SERVER_NAME}..."

API_DOMAIN=""
URL_PROTO="https"
URL_PORT=443

if [ -n "${EXPLICIT_API_DOMAIN}" ]; then
    API_DOMAIN="${EXPLICIT_API_DOMAIN}"
    EXPLICIT_SCHEME=""
    case "${API_DOMAIN}" in
        http://*)
            EXPLICIT_SCHEME="http"
            URL_PROTO="http"
            URL_PORT=80
            API_DOMAIN="${API_DOMAIN#http://}"
            ;;
        https://*)
            EXPLICIT_SCHEME="https"
            API_DOMAIN="${API_DOMAIN#https://}"
            ;;
    esac
    # Accept only a DNS host and optional numeric port, not a URL path or credentials.
    if [[ ! "${API_DOMAIN}" =~ ^[a-zA-Z0-9.-]+(:[0-9]{1,5})?$ ]]; then
        log "ERROR: --api-domain must be [http://|https://]host[:port], without a path, query, or credentials."
        exit 1
    fi
    if [[ "${API_DOMAIN}" == *:* ]]; then
        URL_PORT="${API_DOMAIN##*:}"
        URL_PORT=$((10#${URL_PORT}))
        API_DOMAIN="${API_DOMAIN%:*}"
    fi
    if [ "${URL_PORT}" -lt 1 ] || [ "${URL_PORT}" -gt 65535 ]; then
        log "ERROR: --api-domain port must be between 1 and 65535."
        exit 1
    fi
    # A scheme-less host:port registers as https (issue #1284: a plain-HTTP
    # internal gateway then fails with 503s far from the root cause). Surface
    # the assumption so the http:// prefix is not a hidden requirement.
    case "${EXPLICIT_API_DOMAIN}" in
        http://*|https://*) ;;
        *)
            if [[ "${EXPLICIT_API_DOMAIN}" == *:* ]]; then
                log "  NOTE: no scheme given — registering as ${URL_PROTO}. Add http:// for a plain-HTTP service."
            fi
            ;;
    esac
    if [[ "${API_DOMAIN}" != *.* ]]; then
        log "ERROR: --api-domain needs a dotted hostname (got '${EXPLICIT_API_DOMAIN}'), e.g. security-tool.example.local."
        log "Higress rejects single-label names as a DNS service source. Attach your tool"
        log "container to agentteams-net with a dotted network alias and pass that alias."
        exit 1
    fi
    # No scheme given: only the TLS convention ports keep the HTTPS default. Any
    # other explicit port is plain HTTP — Docker-internal tool services listen on
    # plain HTTP, and defaulting to https there registered a dead *.dns:<port>
    # service reference that made every tool call fail with 503 (issue #1284).
    if [ -z "${EXPLICIT_SCHEME}" ]; then
        case "${URL_PORT}" in
            443|8443) ;;
            *)
                URL_PROTO="http"
                log "  --api-domain gave no scheme for port ${URL_PORT}; using http:// (prefix https:// for TLS)."
                ;;
        esac
    fi
    # An explicit scheme is honored as given, but flag the combinations that are
    # almost always a mistake: they produce a service source the tool service
    # cannot answer on, and the failure only shows up as 503 on tool calls.
    if [ "${URL_PROTO}" = "https" ]; then
        case "${URL_PORT}" in
            80|8000|8080)
                log "  WARNING: https:// on port ${URL_PORT} is unusual. If your tool service listens on"
                log "           plain HTTP, re-run with --api-domain http://${API_DOMAIN}:${URL_PORT}."
                ;;
        esac
    elif [ "${URL_PORT}" = "443" ] || [ "${URL_PORT}" = "8443" ]; then
        log "  WARNING: http:// on TLS port ${URL_PORT} is unusual. If your tool service expects TLS,"
        log "           re-run with --api-domain https://${API_DOMAIN}:${URL_PORT}."
    fi
    log "  Using explicit API address: ${URL_PROTO}://${API_DOMAIN}:${URL_PORT}"
else
    # Auto-extract from the first requestTemplate URL in the YAML
    # e.g., "https://api.github.com/repos/..." → domain=api.github.com
    FIRST_URL=$(grep -m1 'url:' "${MCP_YAML_FILE}" | sed 's/.*url: *"//;s/".*//' | head -1)
    if [ -n "${FIRST_URL}" ]; then
        URL_STRIPPED="${FIRST_URL#https://}"
        if echo "${FIRST_URL}" | grep -q '^http://'; then
            URL_PROTO="http"
            URL_PORT=80
            URL_STRIPPED="${FIRST_URL#http://}"
        fi
        # Extract domain (strip path and template expressions)
        CANDIDATE="${URL_STRIPPED%%/*}"
        CANDIDATE="${CANDIDATE%%\{*}"
        # Validate: must look like a real domain (contains a dot, no template syntax)
        if echo "${CANDIDATE}" | grep -q '\.' && ! echo "${CANDIDATE}" | grep -q '{{'; then
            API_DOMAIN="${CANDIDATE}"
            # Handle explicit port
            if echo "${API_DOMAIN}" | grep -q ':'; then
                URL_PORT="${API_DOMAIN##*:}"
                API_DOMAIN="${API_DOMAIN%:*}"
            fi
            log "  Auto-extracted API domain: ${API_DOMAIN}:${URL_PORT}"
        fi
    fi
fi

if [ -z "${API_DOMAIN}" ]; then
    log "ERROR: Could not determine API domain for ${MCP_SERVER_NAME}."
    log "The YAML template URLs may use variables instead of literal domains."
    log "Please re-run with --api-domain to specify the domain explicitly:"
    log ""
    log "  bash $0 ${SERVER_NAME} --credential-file <path> --api-domain <domain>"
    log ""
    log "  Example: bash $0 ${SERVER_NAME} --credential-file /run/secrets/api --api-domain \"api.example.com\""
    exit 1
fi

SVC_SOURCE_NAME="${SERVER_NAME}-api"
higress_api POST /v1/service-sources "Registering ${SVC_SOURCE_NAME} DNS service source (${URL_PROTO}://${API_DOMAIN}:${URL_PORT})" \
    '{"type":"dns","name":"'"${SVC_SOURCE_NAME}"'","domain":"'"${API_DOMAIN}"'","port":'"${URL_PORT}"',"protocol":"'"${URL_PROTO}"'"}'
SERVICE_REF='[{"name":"'"${SVC_SOURCE_NAME}"'.dns","port":'"${URL_PORT}"',"weight":100}]'

# ============================================================
# Step 2: Read template, substitute credential, create/update MCP Server
# ============================================================
log "Step 2: Configuring ${MCP_SERVER_NAME}..."
# Pass the token through stdin and quote it as a YAML-compatible JSON string.
MCP_BODY=$(printf '%s' "${CREDENTIAL_VALUE}" | jq -Rs \
    --rawfile template "${MCP_YAML_FILE}" \
    --arg name "${MCP_SERVER_NAME}" \
    --arg desc "${MCP_SERVER_NAME} MCP Server" \
    --arg domain "${AI_GATEWAY_DOMAIN}" \
    --argjson services "${SERVICE_REF}" \
    '. as $token | {
        name: $name,
        description: $desc,
        type: "OPEN_API",
        rawConfigurations: ($template | sub("accessToken: \"\""; "accessToken: " + ($token | tojson))),
        mcpServerName: $name,
        domains: [$domain],
        services: $services,
        consumerAuthInfo: {type: "key-auth", enable: true, allowedConsumers: ["manager"]}
    }')

higress_api PUT /v1/mcpServer "Configuring ${MCP_SERVER_NAME}" "${MCP_BODY}"

# ============================================================
# Step 3: Authorize Manager consumer
# ============================================================
log "Step 3: Authorizing Manager for ${MCP_SERVER_NAME}..."
consumer_check=$(higress_get "/v1/mcpServer/consumers?mcpServerName=${MCP_SERVER_NAME}&consumerName=manager")
consumer_count=$(echo "${consumer_check}" | jq '.total // 0' 2>/dev/null)
if [ "${consumer_count}" = "0" ] || [ -z "${consumer_count}" ]; then
    higress_api PUT /v1/mcpServer/consumers "Authorizing Manager for ${MCP_SERVER_NAME}" \
        '{"mcpServerName":"'"${MCP_SERVER_NAME}"'","consumers":["manager"]}'
else
    log "  Manager already authorized, skipping"
fi

# ============================================================
# Step 4: Update Manager's own mcporter config
# Config at ./config/mcporter.json (mcporter default path, no --config needed)
# Symlink at ~/mcporter-servers.json for backward compatibility
# ============================================================
log "Step 4: Updating Manager mcporter config..."
MANAGER_KEY="${AGENTTEAMS_MANAGER_GATEWAY_KEY:-}"
MANAGER_MCPORTER_DIR="${HOME}/config"
MANAGER_MCPORTER="${MANAGER_MCPORTER_DIR}/mcporter.json"
MANAGER_MCPORTER_COMPAT="${HOME}/mcporter-servers.json"
if [ -n "${MANAGER_KEY}" ]; then
    mkdir -p "${MANAGER_MCPORTER_DIR}"
    if [ -f "${MANAGER_MCPORTER}" ]; then
        UPDATED=$(jq --arg name "${MCP_SERVER_NAME}" --arg domain "${AI_GATEWAY_DOMAIN}" --arg key "${MANAGER_KEY}" \
            '.mcpServers[$name] = {
                url: ("http://" + $domain + ":8080/mcp-servers/" + $name + "/mcp"),
                transport: "http",
                headers: {Authorization: ("Bearer " + $key)}
            }' "${MANAGER_MCPORTER}" 2>/dev/null)
        echo "${UPDATED}" | jq . > "${MANAGER_MCPORTER}"
    else
        jq -n --arg name "${MCP_SERVER_NAME}" --arg domain "${AI_GATEWAY_DOMAIN}" --arg key "${MANAGER_KEY}" \
            '{mcpServers: {($name): {
                url: ("http://" + $domain + ":8080/mcp-servers/" + $name + "/mcp"),
                transport: "http",
                headers: {Authorization: ("Bearer " + $key)}
            }}}' > "${MANAGER_MCPORTER}"
    fi
    # Backward-compatible symlink
    ln -sfn "${MANAGER_MCPORTER}" "${MANAGER_MCPORTER_COMPAT}"
    log "  Manager config/mcporter.json updated"
else
    log "  WARNING: AGENTTEAMS_MANAGER_GATEWAY_KEY not set, skipping Manager mcporter update"
fi

# ============================================================
# Step 5: Authorize existing Workers and update their configs
# ============================================================
log "Step 5: Authorizing existing Workers for ${MCP_SERVER_NAME}..."
CONSUMER_LIST='["manager"'
WORKER_NAMES=$(agt get workers -o json 2>/dev/null | jq -r '.workers[].name' || true)
    for wname in ${WORKER_NAMES}; do
        CONSUMER_LIST="${CONSUMER_LIST},\"worker-${wname}\""
    done
    CONSUMER_LIST="${CONSUMER_LIST}]"

    higress_api PUT /v1/mcpServer/consumers "Authorizing all consumers for ${MCP_SERVER_NAME}" \
        '{"mcpServerName":"'"${MCP_SERVER_NAME}"'","consumers":'"${CONSUMER_LIST}"'}'

    for wname in ${WORKER_NAMES}; do
        WORKER_AGENT_DIR="/root/agentteams-fs/agents/${wname}"
        MCPORTER_DIR="${WORKER_AGENT_DIR}/config"
        MCPORTER_FILE="${MCPORTER_DIR}/mcporter.json"
        MCPORTER_COMPAT="${WORKER_AGENT_DIR}/mcporter-servers.json"
        # Read worker gateway key from persisted credentials
        WORKER_CREDS="/data/worker-creds/${wname}.env"
        WORKER_KEY=""
        if [ -f "${WORKER_CREDS}" ]; then
            WORKER_KEY=$(grep '^WORKER_GATEWAY_KEY=' "${WORKER_CREDS}" | sed 's/^WORKER_GATEWAY_KEY="//;s/"$//')
        fi
        if [ -z "${WORKER_KEY}" ]; then
            log "  Applying MCP assignment through your Controller for ${wname}"
            gateway_configure_worker_mcp "${wname}" "${MCP_SERVER_NAME}" \
                "${AGENTTEAMS_AI_GATEWAY_URL%/}/mcp-servers/${MCP_SERVER_NAME}/mcp"
            continue
        fi
        mkdir -p "${MCPORTER_DIR}"
        if [ -f "${MCPORTER_FILE}" ]; then
            # Update existing config/mcporter.json
            UPDATED=$(jq --arg name "${MCP_SERVER_NAME}" --arg domain "${AI_GATEWAY_DOMAIN}" --arg key "${WORKER_KEY}" \
                '.mcpServers[$name] = {
                    url: ("http://" + $domain + ":8080/mcp-servers/" + $name + "/mcp"),
                    transport: "http",
                    headers: {Authorization: ("Bearer " + $key)}
                }' "${MCPORTER_FILE}" 2>/dev/null)
            if [ -n "${UPDATED}" ] && [ "${UPDATED}" != "null" ]; then
                echo "${UPDATED}" | jq . > "${MCPORTER_FILE}"
                log "  Updated config/mcporter.json for ${wname}"
            else
                log "  WARNING: Failed to update config/mcporter.json for ${wname}"
                continue
            fi
        else
            # Create new config/mcporter.json for worker
            jq -n --arg name "${MCP_SERVER_NAME}" --arg domain "${AI_GATEWAY_DOMAIN}" --arg key "${WORKER_KEY}" \
                '{mcpServers: {($name): {
                    url: ("http://" + $domain + ":8080/mcp-servers/" + $name + "/mcp"),
                    transport: "http",
                    headers: {Authorization: ("Bearer " + $key)}
                }}}' > "${MCPORTER_FILE}"
            log "  Created config/mcporter.json for ${wname}"
        fi
        # Backward-compatible symlink
        ln -sfn "${MCPORTER_FILE}" "${MCPORTER_COMPAT}"
        # Push to MinIO immediately (don't rely on mc mirror --watch)
        ensure_mc_credentials 2>/dev/null || true
        mc cp "${MCPORTER_FILE}" "${AGENTTEAMS_STORAGE_PREFIX}/agents/${wname}/config/mcporter.json" 2>/dev/null \
            && log "  Pushed config/mcporter.json to MinIO for ${wname}" \
            || log "  WARNING: Failed to push config/mcporter.json to MinIO for ${wname}"
    done

log "${MCP_SERVER_NAME} setup complete"
log "NOTE: The auth plugin needs ~10s to activate."
