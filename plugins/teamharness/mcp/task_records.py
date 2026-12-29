"""Read and persist existing task metadata."""
from __future__ import annotations

from typing import Any

from mcp.common import refs
from mcp.common.io import _read_json, _utc_timestamp
from mcp.common.paths import _task_state_path
from mcp.common.payload import _first_text

_write_json = refs.proxy("_write_json")


def _load_task(arguments: dict[str, Any], task_id: str) -> dict[str, Any]:
    task = _read_json(_task_state_path(arguments, task_id))
    if not task:
        raise ValueError("task not found")
    if not task.get("task_id") and task.get("taskId"):
        task["task_id"] = str(task["taskId"])
    return task


def _preserve_task_meta_fields(arguments: dict[str, Any], task: dict[str, Any]) -> None:
    """Keep correlation fields when writing after a remote pull.

    filesync pull can replace local ``meta.json`` with a remote
    copy that omits ``room_id`` / ``assigned_to``.  Preserve non-empty local
    values.
    """
    task_id = _first_text(task.get("task_id"), task.get("taskId"))
    if not task_id:
        return
    existing = _read_json(_task_state_path(arguments, task_id))
    for snake, camel in (
        ("room_id", "roomId"),
        ("assigned_to", "assignedTo"),
    ):
        if _first_text(task.get(snake), task.get(camel)):
            continue
        preserved = _first_text(
            existing.get(snake),
            existing.get(camel),
        )
        if preserved:
            task[snake] = preserved


def _ensure_console_task_meta(arguments: dict[str, Any], task: dict[str, Any]) -> None:
    _preserve_task_meta_fields(arguments, task)
    task["task_id"] = _first_text(task.get("task_id"), task.get("taskId"))
    task["room_id"] = _first_text(task.get("room_id"), task.get("roomId"))
    task["spec_path"] = _first_text(task.get("spec_path"), task.get("specPath"))
    source_room_id = _first_text(task.get("source_room_id"), task.get("sourceRoomId"))
    if source_room_id:
        task["source_room_id"] = source_room_id
    task["task_title"] = _first_text(
        task.get("task_title"),
        task.get("taskTitle"),
        task.get("title"),
        task["task_id"],
    )
    task["assigned_to"] = _first_text(
        task.get("assigned_to"),
        task.get("assignedTo"),
    )
    task["assigned_at"] = _first_text(
        task.get("assigned_at"),
        task.get("assignedAt"),
        task.get("created_at"),
        task.get("createdAt"),
    ) or _utc_timestamp()
    for snake_key, camel_key in (
        ("acknowledged_by_role", "acknowledgedByRole"),
        ("result_status", "resultStatus"),
        ("result_digest", "resultDigest"),
        ("result_path", "resultPath"),
        ("submitted_by_role", "submittedByRole"),
        ("submission_id", "submissionId"),
        ("submitted_at", "submittedAt"),
    ):
        value = _first_text(task.get(snake_key), task.get(camel_key))
        if value:
            task[snake_key] = value
    for key in (
        "taskId",
        "projectId",
        "roomId",
        "specPath",
        "sourceRoomId",
        "taskTitle",
        "assignedTo",
        "assignedAt",
        "createdAt",
        "acknowledgedByRole",
        "resultStatus",
        "resultDigest",
        "resultPath",
        "submittedByRole",
        "submissionId",
        "submittedAt",
    ):
        task.pop(key, None)


def _write_task(arguments: dict[str, Any], task: dict[str, Any]) -> None:
    questions = [item for item in (task.get("attention") or []) if isinstance(item, dict) and item.get("confirmation_id")]
    if questions:
        if task.get("status") in {"completed", "cancelled", "blocked", "revision"}:
            task["session_state"] = "done" if task["status"] == "completed" else "idle"
        else:
            task["session_state"] = "waiting_user" if any(not item.get("resolved") and not item.get("answer") for item in questions) else "running"
    _ensure_console_task_meta(arguments, task)
    _write_json(_task_state_path(arguments, task["task_id"]), task)
