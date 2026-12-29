"""Offline account CLI for the lifecycle test. Never contacts a provider."""
import json
import os
from pathlib import Path
import sys

root = Path("/var/lib/codex-chatgpt")
assert root.is_mount() and os.environ["AGENTTEAMS_CODEX_SUBSCRIPTION"] == "1"
state = root / "fixture"
action = sys.argv[1]
if action == "start":
    state.write_text("fixture")
    print(json.dumps({"url": "https://auth.openai.com/codex/device", "deviceCode": "TEST-CODE"}))
elif action == "task":
    if not state.exists():
        sys.exit(1)
    print(sum(map(int, sys.argv[2:])))
elif action in ("status", "logout"):
    if action == "logout":
        state.unlink()
    print(json.dumps({"authenticated": state.exists()}))
else:
    sys.exit(2)
