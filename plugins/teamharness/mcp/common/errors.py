# failure-response constructors shared by project/task flows (W1-a2: real module)
from __future__ import annotations

from typing import Any

def _sync_failure_result(result: dict[str, Any], operation: str) -> dict[str, Any]:
    result["ok"] = False
    result["synced"] = False
    result["retryable"] = True
    result["statePersisted"] = True
    result["error"] = f"{operation} state persisted locally but shared-storage sync failed; retry to complete"
    result.pop("notificationNeeded", None)
    return result


def _persisted_state_failure_result(
    *,
    tool: str,
    action: str,
    error: Exception,
    task: dict[str, Any] | None = None,
    project: dict[str, Any] | None = None,
) -> dict[str, Any]:
    result: dict[str, Any] = {
        "ok": False,
        "tool": tool,
        "action": action,
        "retryable": True,
        "statePersisted": True,
        "synced": False,
        "error": f"{action} state persisted locally but follow-up state update failed: {error}; retry to complete",
    }
    if task is not None:
        result["task"] = task
    if project is not None:
        result["project"] = project
    return result


def _uncommitted_state_failure_result(*, tool: str, action: str, error: Exception) -> dict[str, Any]:
    return {
        "ok": False,
        "tool": tool,
        "action": action,
        "retryable": True,
        "statePersisted": False,
        "synced": False,
        "error": f"{action} could not persist local state: {error}; retry to complete",
    }


def _pull_failed_response(tool: str, action: str) -> dict[str, Any]:
    return {
        "ok": False,
        "tool": tool,
        "action": action,
        "error": "cannot pull authoritative project state from shared storage; retry",
        "retryable": True,
    }


def _project_state_missing_response(
    tool: str, action: str, project_id: str, *,
    detail: str = "",
) -> dict[str, Any]:
    """The project has no shared project state (not a file-backed project).

    Retrying cannot help: shared storage holds no ``shared/projects/{id}/
    meta.json`` object, so the authoritative pull gate can never succeed.
    This is distinct from ``_pull_failed_response`` (a storage error, which
    is retryable). Callers should verify the project id or use a main-task
    plan (``mainTaskId``) instead of retrying the file-backed pull.
    """
    message = (
        f"project {project_id} has no shared project state "
        f"(shared/projects/{project_id}/meta.json is absent; not a file-backed project); "
        "verify projectId or use a main-task plan (mainTaskId); not retryable"
    )
    if detail:
        message += f" ({detail})"
    return {
        "ok": False,
        "tool": tool,
        "action": action,
        "error": message,
        "errorCode": "project_state_missing",
        "retryable": False,
    }


