#!/usr/bin/env python3
"""TeamHarness MCP stdio server entry point."""

from __future__ import annotations

import json
from contextlib import nullcontext
import os
import subprocess  # noqa: F401 — kept as an attribute: tests patch server.subprocess.run
import sys
from pathlib import Path
from typing import Any

# -a3 (issue #1451 P6): the fragment groups are imported as the `mcp.*`
# package below, so the package root (the directory containing mcp/) must be
# on sys.path. plugin.yaml starts this file as a script (`python mcp/server.py`,
# whose sys.path[0] is mcp/ itself, not its parent) and the test harnesses
# exec it via spec_from_file_location — neither puts the package root on the
# path, so bootstrap it here, before any mcp.* import.
_PKG_ROOT = Path(__file__).resolve().parents[1]  # the directory containing mcp/
if str(_PKG_ROOT) not in sys.path:
    sys.path.insert(0, str(_PKG_ROOT))

# -a2 (issue #1451 P6): every tool-implementation group is now a real
# module; this file is assembly only. The real modules are registered with
# the refs layer so call-time lookups (and the PEP 562 __getattr__ below)
# can fall back to the historical flat namespace, and refs.bind keeps this
# module's globals as the primary resolution target so test monkeypatches
# of server-module attributes stay visible at every proxy call site.
from mcp.artifact import filesync, publish, sync

from mcp.common import config, constants, errors, identity, io, payload, paths, refs, tool_schemas

from mcp.lifecycle import review, review_context, signal_events, taskflow, transitions

from mcp.project import flow, state

from mcp.room import matrix, mention, notify, rooms

from mcp.transport import message, route

from mcp import message_tool

from mcp import roomflow_tool

refs.register_modules((
    constants, tool_schemas, paths, config, io, payload, errors, identity,
    transitions, signal_events, review, review_context, taskflow, state, flow,
    filesync, publish, sync, mention, matrix, rooms, notify, route,
    message, message_tool, roomflow_tool,
))

# Every test loads its own server instance (function-scoped) and the bind
# runs at that instance's import time, so during each test the resolution
# target is the instance under test; monkeypatches installed on that
# instance stay visible at every proxy call site.
refs.bind(globals())

from mcp.common.config import _load_runtime_config, _protocol_enforce_enabled, _section
from mcp.common.constants import MESSAGE_TOOL_BLOCKED_ROLES, TOOL_NAMES
from mcp.common.tool_schemas import TOOL_SCHEMAS
from mcp.common.task_context import model_get
from mcp.common.task_cli import run as _task, schema as _task_schema
from mcp.lifecycle.transitions import _append_transition_history, _assert_transition, _transition_actor
from mcp.artifact.publish import _artifact
from mcp.lifecycle.review_context import build_review_context
from mcp.lifecycle.taskflow import _taskflow
from mcp.project.flow import _projectflow
from mcp.room.rooms import _roomflow
from mcp.transport.message import _message

# Monkeypatch-sensitive (15-name set): resolved at call time via refs so a
# test patch of this module's attribute stays visible at the call site.
_filesync = refs.proxy("_filesync")
_write_task = refs.proxy("_write_task")
from mcp.message_tool import _message_type


# Pinned in server.py: test_transition_validation.py statically audits this
# file's source (together with project/flow.py) and requires the single task
# status-write entry point (_transition_task) to be physically present here,
# with every status write inside the whitelisted functions.
def _transition_task(
    arguments: dict[str, Any],
    task: dict[str, Any],
    task_id: str,
    new_status: str,
    action: str,
    note: str = "",
    from_status: str | None = None,
    **extra: Any,
) -> str:
    """Single entry point for task status changes: table validation ->
    history append -> status + extra fields merged -> ``_write_task``.

    Project-node mirroring and shared-storage sync stay at the call site
    (each site has a different sync shape: exclude / result_paths).
    Returns the previous task-meta status.
    """
    old_status = from_status if from_status is not None else str(task.get("status") or "")
    _assert_transition(old_status, new_status, action, arguments=arguments, task_id=task_id)
    if extra:
        task.update(extra)
    _append_transition_history(task, old_status, new_status, action, _transition_actor(arguments), note)
    task["status"] = new_status
    _write_task(arguments, task)
    return old_status


refs.define("_transition_task", _transition_task)


def _tool_schema(name: str) -> dict[str, Any]:
    if name == "message" and _runtime_role() == "manager":
        return {
            "name": name,
            "description": "Send a non-Task message once to a registered standalone Worker or Team Leader. For Team task requests use task create; task system handles its handoff and completion automatically. This compatibility message entry resolves user:<registered-name> and supports legacy handoffs. For the current room, reply directly.",
            "inputSchema": {
                "type": "object",
                "properties": {
                    "action": {"type": "string", "enum": ["send"]},
                    "channel": {"type": "string", "enum": ["matrix"]},
                    "replyToEventId": {"type": "string", "description": "When delegating an unmentioned request, use the original accepted event ID in the current room."},
                    "target": {"type": "string", "description": "Registered standalone Worker or Leader: user:<registered-name> or user:@agent:domain. Explicit room: room:!roomId:domain. Address a Team's work to its Leader."},
                    "message": {"type": "string", "description": "Text with the recipient's full Matrix mention, goal, and acceptance criteria."},
                    "originEventId": {"type": "string", "description": "Source event supplied by the runtime; do not invent it."},
                    "requesterReplyRoute": TOOL_SCHEMAS["message"]["inputSchema"]["properties"]["requesterReplyRoute"],
                    "coordinatorReplyRoute": {"type": "object", "additionalProperties": True,
                                              "description": "Coordinator route supplied by the runtime; preserve it."},
                    "tasks": {"type": "array", "minItems": 1, "maxItems": 50,
                              "description": "For task handoffs, register each independent original request as a pending main Task assigned to this Leader. Do not decompose execution work.",
                              "items": {"type": "object", "properties": {"taskId": {"type": "string"}, "title": {"type": "string"}, "spec": {"type": "string"}},
                                        "required": ["taskId", "title", "spec"], "additionalProperties": False}},
                },
                "required": ["target", "message"],
                "additionalProperties": False,
            },
        }
    schema = _task_schema(_runtime_role()) if name == "task" else TOOL_SCHEMAS[name]
    return {
        "name": name,
        "description": schema["description"],
        "inputSchema": schema["inputSchema"],
    }

def list_tools() -> list[dict[str, Any]]:
    return [_tool_schema(name) for name in _visible_tool_names()]

def call_tool(name: str, arguments: dict[str, Any] | None = None, *,
              room_reply: tuple[str, str] | None = None, outbox: Path | None = None) -> dict[str, Any]:
    args = arguments or {}
    if name not in TOOL_NAMES:
        payload = {"ok": False, "error": "unknown_tool", "tool": name}
    elif _runtime_role() == "manager" and name not in _visible_tool_names():
        payload = {
            "ok": False, "error": "forbidden_tool", "tool": name,
            "message": "team workflow tools are not available to the Manager role",
        }
    elif name == "message" and _runtime_role() == "manager" and _message_type(args) == "PROJECT_REQUESTED":
        payload = {
            "ok": False, "error": "forbidden_action", "tool": name,
            "message": "Manager handoffs must be ordinary cross-agent messages. Omit type, sender, and agentId; mention the Leader's full Matrix ID in message.",
        }
    elif name == "message" and _message_tool_blocked_for_runtime_role():
        payload = {
            "ok": False,
            "error": "forbidden_tool",
            "tool": name,
            "message": "message tool is not available to worker roles",
        }
    elif name == "health":
        payload = {"ok": True, "tool": name, "status": "ok"}
    elif name == "message":
        payload = _message(args, room_reply=room_reply) if room_reply else _message(args)
    elif name == "roomflow":
        payload = _roomflow(args)
    elif name == "filesync":
        payload = _filesync(args)
    elif name == "artifact":
        if outbox and not args.get("workspaceDir"):
            args = {**args, "workspaceDir": str(outbox.parent)}
        payload = _artifact(args, room_reply=room_reply, outbox=outbox)
    elif name == "projectflow":
        payload = _projectflow(args)
    elif name == "taskflow":
        payload = _taskflow(args)
    elif name == "task":
        source = _native_source_from_environment()
        if source and not any(key in args for key in ("_nativeSource", "_nativeRunId")):
            args = dict(args, _nativeSource=source)
        payload = model_get(args, _task) if args.get("action") == "get" else _task(args)
    elif name == "build_review_context":
        payload = build_review_context(args)
    else:
        payload = {
            "ok": True,
            "tool": name,
            "implemented": False,
            "reason": "tool behavior is defined by later TeamHarness behavior slices",
            "arguments": args,
        }
    result = {
        "content": [
            {
                "type": "text",
                "text": json.dumps(payload, ensure_ascii=False),
            }
        ]
    }
    if name == "task" and payload.get("ok") is False:
        result["isError"] = True
    return result


def _native_source_from_environment():
    """Bind a managed runtime turn to its authenticated Matrix input.

    Harness adapters that cannot inject the native source into model arguments
    publish the trusted event identity through the environment instead. A
    partial binding is ignored so the canonical receipt still fails closed.
    """
    event = os.getenv("TEAMHARNESS_MATRIX_EVENT_ID", "").strip()
    room = os.getenv("TEAMHARNESS_MATRIX_ROOM_ID", "").strip()
    user = os.getenv("TEAMHARNESS_MATRIX_SENDER", "").strip()
    if not event.startswith("$") or not room.startswith("!") or not user.startswith("@"):
        return None
    return {"eventId": event, "roomId": room, "userId": user}
def _normalize_role(role: str) -> str:
    value = (role or "").strip().replace("_", "-").lower()
    return {
        "team-leader": "leader",
        "teamleader": "leader",
        "team-leader-agent": "leader",
        "remote": "remote-member",
        "remote-member-agent": "remote-member",
    }.get(value, value)

def _runtime_role() -> str:
    role = str(_section(_load_runtime_config(), "member").get("role") or "").strip()
    if not role:
        role = os.getenv("AGENTTEAMS_AGENT_ROLE", "").strip() or os.getenv("AGENTTEAMS_WORKER_ROLE", "").strip()
    return _normalize_role(role)

def _runtime_identity() -> str:
    """The trusted runtime member identity (the account part of the
    transition actor). Read from operator-set runtime data only, never
    from a tool payload field (#1467 round 6: the identity used for an
    authorization decision comes from the runtime, and two different
    members must never collapse into one identity).

    Resolution order (first non-empty wins): the AGENTTEAMS_WORKER_NAME
    env var (the name env the message/trace layers already use), then
    the runtime config member block: member.name, member.runtimeName,
    then the matrixUserId localpart ('@user:server' -> 'user').
    Normalized (strip, lowercase); '' when unknown — only then may the
    payload's account_id carry the account (provenance for local /
    test runs), and it can never override a trusted identity."""
    identity = os.getenv("AGENTTEAMS_WORKER_NAME", "").strip()
    if not identity:
        member = _section(_load_runtime_config(), "member")
        identity = (
            str(member.get("name") or "").strip()
            or str(member.get("runtimeName") or member.get("runtime_name") or "").strip()
        )
        if not identity:
            user_id = str(
                member.get("matrixUserId") or member.get("matrix_user_id") or ""
            ).strip()
            if user_id:
                identity = user_id.lstrip("@").split(":", 1)[0].strip()
    return identity.lower()

def _visible_tool_names() -> list[str]:
    if _runtime_role() == "manager":
        return [name for name in TOOL_NAMES if name in {"health", "message", "filesync", "artifact", "task"}]
    if _message_tool_blocked_for_runtime_role():
        return [name for name in TOOL_NAMES if name != "message"]
    return list(TOOL_NAMES)

def _plugin_version() -> str:
    """Version advertised in MCP initialize, read from the installed manifest.

    The bundle root carries plugin.yaml; the QwenPaw adapter zip root carries
    plugin.json. Keep this in sync with the bump checklist instead of
    hard-coding the version in the server entry point.
    """
    root = Path(__file__).resolve().parents[1]
    plugin_json = root / "plugin.json"
    try:
        data = json.loads(plugin_json.read_text(encoding="utf-8"))
        version = str(data.get("version") or "").strip()
        if version:
            return version
    except (OSError, ValueError, TypeError):
        pass
    plugin_yaml = root / "plugin.yaml"
    try:
        for line in plugin_yaml.read_text(encoding="utf-8").splitlines():
            stripped = line.strip()
            if stripped.startswith("version:"):
                version = stripped.split(":", 1)[1].strip()
                if version:
                    return version
    except OSError:
        pass
    return "0.1.0"


def _message_tool_blocked_for_runtime_role() -> bool:
    return _runtime_role() in MESSAGE_TOOL_BLOCKED_ROLES

def _role(arguments: dict[str, Any]) -> str:
    runtime_role = _runtime_role()
    if runtime_role:
        return runtime_role
    return _normalize_role(str(arguments.get("role") or "").strip())

refs.define("_role", _role)

def handle_request(request: dict[str, Any], *, room_reply: tuple[str, str] | None = None,
                   outbox: Path | None = None) -> dict[str, Any] | None:
    method = request.get("method")
    request_id = request.get("id")
    if request_id is None and isinstance(method, str) and method.startswith("notifications/"):
        return None
    if method == "initialize":
        result = {
            "protocolVersion": "2024-11-05",
            "serverInfo": {"name": "teamharness", "version": _plugin_version()},
            "capabilities": {"tools": {}},
        }
    elif method == "tools/list":
        result = {"tools": list_tools()}
    elif method == "tools/call":
        params = request.get("params", {}) or {}
        scope = nullcontext()
        if os.getenv("AGENTTEAMS_OTEL_ENABLED", "").lower() in ("true", "1"):
            try:
                from at_trace_transport import mcp_request
            except ImportError:
                pass
            else:
                scope = mcp_request(params.get("_meta", {}), str(params.get("name", "")))
        with scope as span:
            options = {"room_reply": room_reply} if room_reply else {}
            if outbox:
                options["outbox"] = outbox
            result = call_tool(str(params.get("name", "")), params.get("arguments", {}) or {}, **options)
            if span is not None:
                from at_telemetry import set_io, outcome
                set_io(span, input=params.get("arguments", {}), output=result)
                outcome(span, json.loads(result["content"][0]["text"]))
    else:
        result = {
            "content": [
                {
                    "type": "text",
                    "text": json.dumps({"ok": False, "error": "unknown_method", "method": method}, ensure_ascii=False),
                }
            ]
        }
    return {"jsonrpc": "2.0", "id": request_id, "result": result}

def main() -> int:
    try:
        source = json.loads(os.environ.get("TEAMHARNESS_LEADER_REPLY", "null"))
    except ValueError:
        source = None
    try:
        artifact = json.loads(os.environ.get("TEAMHARNESS_ARTIFACT_CONTEXT", "null"))
    except ValueError:
        artifact = None
    room_reply = tuple(source) if (isinstance(source, list) and len(source) == 2
        and all(isinstance(part, str) for part in source) and source[0].startswith("!")
        and source[1].startswith("$")) else None
    artifact_context = (isinstance(artifact, list) and len(artifact) == 3
                        and all(isinstance(part, str) for part in artifact)
                        and artifact[0].startswith("!") and artifact[1].startswith("$")
                        and Path(artifact[2]).is_absolute())
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            request = json.loads(line)
        except json.JSONDecodeError:
            response = {
                "jsonrpc": "2.0",
                "id": None,
                "error": {"code": -32700, "message": "Parse error"},
            }
            print(json.dumps(response, ensure_ascii=False), flush=True)
            continue
        if artifact_context and request.get("params", {}).get("name") == "artifact":
            response = handle_request(request, room_reply=(artifact[0], artifact[1]), outbox=Path(artifact[2]))
        else:
            response = handle_request(request, room_reply=room_reply)
        if response is not None:
            print(json.dumps(response, ensure_ascii=False), flush=True)
    return 0


def __getattr__(name: str) -> Any:
    """PEP 562: historical flat-namespace names (pre-W1-a2 re-exports)
    resolve through the refs layer instead of physical attributes."""
    return refs.resolve(name)


if __name__ == "__main__":
    raise SystemExit(main())
