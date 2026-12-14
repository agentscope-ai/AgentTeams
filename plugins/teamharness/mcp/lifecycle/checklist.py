"""checklist tool (P2 checklist A+): the task service-policy gate.

The checklist lives in the kernel task service (POST/GET
/api/v1/tasks/<id>/checklist); there is no file-backed local state, so
with the kernel adapter off the tool fails with a typed
``kernel_adapter_disabled`` error instead of silently writing local meta.
``write`` replaces the whole entry list (CAS via ``baseVersion`` ->
If-Match); ``get`` reads the entries with the done/total counters and the
current task version. A non-empty checklist blocks ``task.accept`` until
done == total.
"""
from __future__ import annotations

from typing import Any

from mcp.lifecycle import kernel_adapter

TOOL = "checklist"
ACTIONS = ("write", "get")


def checklist(arguments: dict[str, Any]) -> dict[str, Any]:
    """Dispatch checklist.write / checklist.get through the kernel adapter."""
    args = arguments or {}
    action = str(args.get("action") or "").strip()
    if action not in ACTIONS:
        return {
            "ok": False, "tool": TOOL, "action": action,
            "error": "action must be write|get", "code": "invalid_request",
        }
    out = kernel_adapter.checklist(args)
    if out is None:
        return kernel_adapter._error(
            TOOL, action,
            "checklist requires the kernel TaskForge adapter "
            "(AGENTTEAMS_KERNEL_TASKFORGE)",
            code="kernel_adapter_disabled", status=503,
        )
    return out
