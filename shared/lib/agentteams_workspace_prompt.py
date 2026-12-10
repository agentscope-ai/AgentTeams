"""Read the Controller-owned workspace prompt at a native turn boundary."""

import json
import os
import argparse
import sys
from pathlib import Path
import urllib.parse
import urllib.request


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def workspace_prompt_record(path: str | Path | None = None) -> dict:
    import yaml

    path = path or os.environ.get("TEAMHARNESS_RUNTIME_CONFIG")
    if not path:
        return {}
    try:
        config = yaml.safe_load(Path(path).read_text(encoding="utf-8"))
    except FileNotFoundError:
        return {}
    if not isinstance(config, dict):
        raise ValueError("Workspace prompt runtime record must be an object")
    return config


def workspace_prompt_enabled(config: dict) -> bool:
    return (config.get("desired") or {}).get("promptSource") == "workspace-v1"


def workspace_prompt_for_turn(config: dict, role: str | None = None) -> str | None:
    """Fetch a committed revision; a local Agent edit is not authority.

    Missing or unreadable authoritative data fails the opted-in turn.
    """
    if not workspace_prompt_enabled(config):
        return None
    if role is None:
        role = (config.get("member") or {}).get("role")
    controller = os.environ.get("AGENTTEAMS_CONTROLLER_URL", "").rstrip("/")
    if role == "manager":
        kind = "managers"
        name = os.environ.get("AGENTTEAMS_MANAGER_NAME") or config["member"].get("name")
    else:
        kind = "workers"
        name = os.environ.get("AGENTTEAMS_WORKER_CR_NAME") or config["member"].get("name")
    if not controller or not name:
        raise ValueError("Workspace prompt requires Controller URL and resource identity")
    token = os.environ.get("AGENTTEAMS_AUTH_TOKEN", "")
    if not token:
        token_file = Path(os.environ.get("AGENTTEAMS_AUTH_TOKEN_FILE", "/var/run/secrets/agentteams/token"))
        token = token_file.read_text().strip()
    if not token:
        raise ValueError("Workspace prompt requires Controller authentication")
    request = urllib.request.Request(
        f"{controller}/api/v1/{kind}/{urllib.parse.quote(name, safe='')}/prompt",
        headers={"Authorization": "Bearer " + token, "Accept": "application/json"},
    )
    # Never forward the Agent's Controller credential to a redirect target.
    max_body = 6 * 1024 * 1024 + 4096
    with urllib.request.build_opener(_NoRedirect).open(request, timeout=10) as response:
        raw = response.read(max_body + 1)
    if len(raw) > max_body:
        raise ValueError("Controller returned an oversized workspace prompt snapshot")
    body = json.loads(raw)
    if (not isinstance(body, dict) or not isinstance(body.get("content"), str)
            or not isinstance(body.get("etag"), str) or not body["etag"]):
        raise ValueError("Controller returned an invalid workspace prompt snapshot")
    if len(body["content"].encode("utf-8")) > 1024 * 1024 or "\x00" in body["content"]:
        raise ValueError("Controller returned an invalid workspace prompt size or content")
    return "# Agent workspace AGENTS.md\n\n" + body["content"] if body["content"] else ""

if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("runtime")
    parser.add_argument("--enabled", action="store_true")
    args = parser.parse_args()
    if args.enabled:
        sys.stdout.write("true" if workspace_prompt_enabled(workspace_prompt_record(args.runtime)) else "false")
    else:
        from yaml import safe_load

        sys.stdout.write(workspace_prompt_for_turn(safe_load(Path(args.runtime).read_text(encoding="utf-8"))) or "")
