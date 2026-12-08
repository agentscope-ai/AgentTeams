#!/usr/bin/env bash
# Minimal OpenAI-compatible chat smoke for a disposable AgentTeams stack.
# Required: AGENTTEAMS_LLM_BASE_URL, AGENTTEAMS_LLM_API_KEY, AGENTTEAMS_LLM_MODEL.
set -euo pipefail

BASE_URL="${AGENTTEAMS_LLM_BASE_URL:?set AGENTTEAMS_LLM_BASE_URL}"
API_KEY="${AGENTTEAMS_LLM_API_KEY:?set AGENTTEAMS_LLM_API_KEY}"
MODEL="${AGENTTEAMS_LLM_MODEL:?set AGENTTEAMS_LLM_MODEL}"
BASE_URL="${BASE_URL%/}"

response="$(curl -sS -m 60 -w '\n%{http_code}' "$BASE_URL/v1/chat/completions" \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d "$(MODEL="$MODEL" python3 -c 'import json,os; print(json.dumps({"model":os.environ["MODEL"],"messages":[{"role":"user","content":"Reply with exactly OK"}],"max_tokens":512,"temperature":0}))')")"

status="${response##*$'\n'}"
body="${response%$'\n'*}"
if [[ "$status" != "200" ]]; then
  echo "LLM smoke failed: HTTP $status" >&2
  echo "$body" | head -c 800 >&2
  exit 1
fi
BODY="$body" python3 - <<'PY'
import json, os, sys
payload = json.loads(os.environ["BODY"])
choices = payload.get("choices") or []
if not choices or "message" not in choices[0]:
    print("LLM smoke failed: no choices/message", file=sys.stderr)
    sys.exit(1)
print("LLM smoke ok:", choices[0]["message"].get("content", "")[:80])
PY
