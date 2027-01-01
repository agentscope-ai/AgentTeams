"""Exercise the Controller's split runtime and subscription inside the built image."""
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory

os.environ.update(
    AGENTTEAMS_CODEX_SUBSCRIPTION="1",
    AGENTTEAMS_CONTROLLER_URL="http://controller.invalid",
    AGENTTEAMS_PROCESS_ID="smoke",
    AGENTTEAMS_AGENT_ROLE="worker",
    AGENTTEAMS_WORKER_NAME="smoke",
    AGENTTEAMS_WORKER_MATRIX_TOKEN="test-only",
)

from agentteams_codex import bridge
from agentteams_codex.config import read_runtime

with TemporaryDirectory() as directory:
    path = Path(directory) / "runtime.yaml"
    path.write_text(json.dumps({
        "apiVersion": "agentteams.io/v1beta1",
        "kind": "MemberRuntimeConfig",
        "member": {"role": "worker", "runtime": "codex", "subscription": "chatgpt",
                   "runtimeName": "smoke", "matrixUserId": "@smoke:example.invalid"},
        "matrix": {"transport": {"homeserver": "https://matrix.invalid"}},
        "storage": {"memberPrefix": "agents/smoke"},
    }))
    config = read_runtime(path)
    if bridge.member_runtime() != "codex" or config["matrix"]["accessToken"] != "test-only":
        raise RuntimeError("Codex subscription Worker projection failed")
