"""Run one Project operation in a fresh process against the shared store."""
from __future__ import annotations

import argparse
import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402  (bootstraps the mcp.* package root)
import mcp.artifact.sync as _sync_mod  # noqa: E402


def _install_pause_injection(loop_name: str) -> dict[str, Any]:
    """Wrap ``sync._commit_project_meta`` with a one-shot REAL loop pause.

    Before the first conditional project meta commit of the run the wrapper
    fires ``POST {AGENTTEAMS_CONTROLLER_URL}/api/v1/loops/{loop}/pause``
    with ``{"source": "user"}`` — the same endpoint the e2e test drives —
    and only then performs the commit. The pause therefore lands between
    the commit's ETag read and its PUT (a strictly later boundary than any
    pull-window race), the commit must hit a real 409, and the retry's
    re-snapshot + re-merge must preserve the durable pause. Every commit
    response is recorded so the test can assert the real 409 -> 200 chain.
    Returns the info dict: {loop, fired, status, commits}.
    """
    info: dict[str, Any] = {
        "loop": loop_name,
        "fired": False,
        "status": None,
        "commits": [],
    }
    real_commit = _sync_mod._commit_project_meta

    def _fire_pause() -> None:
        base = os.environ.get("AGENTTEAMS_CONTROLLER_URL", "").strip().rstrip("/")
        if not base:
            raise AssertionError(
                "pause-before-commit injection needs AGENTTEAMS_CONTROLLER_URL "
                "(the driver maps E2E_CONTROLLER_URL onto it by default)"
            )
        token = os.environ.get("AGENTTEAMS_AUTH_TOKEN", "").strip()
        request = urllib.request.Request(
            f"{base}/api/v1/loops/{loop_name}/pause",
            data=json.dumps({"source": "user"}).encode("utf-8"),
            method="POST",
        )
        request.add_header("Content-Type", "application/json")
        if token:
            request.add_header("Authorization", f"Bearer {token}")
        try:
            with urllib.request.urlopen(request, timeout=15) as response:
                info["status"] = response.status
        except urllib.error.HTTPError as exc:
            info["status"] = exc.code
            raise AssertionError(
                f"pause-before-commit injection failed: loop pause -> HTTP {exc.code}: "
                f"{exc.read().decode('utf-8', errors='replace')[:500]}"
            ) from exc
        except Exception as exc:  # unreachable controller / timeout
            raise AssertionError(
                f"pause-before-commit injection failed: loop pause unreachable: {exc}"
            ) from exc

    def _commit_with_injection(
        project_id: str, meta: dict[str, Any], etag: str
    ) -> dict[str, Any]:
        if not info["fired"]:
            _fire_pause()
            info["fired"] = True
        result = real_commit(project_id, meta, etag)
        info["commits"].append(dict(result))
        return result

    _sync_mod._commit_project_meta = _commit_with_injection
    return info


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--action", required=True, choices=("plan_loop", "ready_loop_nodes", "record_loop_iteration"))
    parser.add_argument("--payload", required=True)
    parser.add_argument("--pause-loop-before-commit")
    args = parser.parse_args()
    os.environ.setdefault("AGENTTEAMS_CONTROLLER_URL", os.environ["E2E_CONTROLLER_URL"])
    os.environ.setdefault("AGENTTEAMS_AUTH_TOKEN", os.environ.get("E2E_CONTROLLER_TOKEN", ""))
    workspace = Path(os.environ["E2E_WORKSPACE"])
    (workspace / "shared").mkdir(parents=True, exist_ok=True)
    injection = _install_pause_injection(args.pause_loop_before_commit) if args.pause_loop_before_commit else None
    response = server.call_tool("projectflow", {
        "role": "leader", "action": args.action,
        "workspaceDir": str(workspace), "payload": json.loads(args.payload),
    })
    result = json.loads(response["content"][0]["text"])
    if injection:
        result["pause_injection"] = injection
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
