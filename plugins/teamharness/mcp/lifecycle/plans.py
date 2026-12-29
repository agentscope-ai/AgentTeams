"""Drain already persisted legacy plans. New plans use the Task API."""

from __future__ import annotations

import os
from typing import Any

from mcp.common import refs
from mcp.common.config import _runtime_team_name
from mcp.common.io import _atomic_write_text, _read_json, _utc_timestamp
from mcp.common.paths import _task_dir, _task_state_path, _project_state_path
from mcp.common.payload import _safe_id
from mcp.project.state import _ready_nodes


def _load_main_plan(arguments: dict[str, Any], main_id: str) -> dict[str, Any]:
    main_id = _safe_id(main_id, "mainTaskId")
    from mcp.artifact.sync import _load_authoritative_task

    main = _load_authoritative_task(arguments, main_id)
    if main.get("task_kind") != "main" or main.get("task_id") != main_id:
        raise ValueError("mainTaskId must identify an existing coordinating main task")
    if "task_plan" in main or main.get("task_plan_id"):
        raise ValueError("Controller-managed plan: use the Task tool")
    return main


def _sync_main_plan(
    arguments: dict[str, Any], main_id: str, *, task_update=None, completion: dict[str, Any] | None = None
) -> bool:
    """Merge only this node's change, using the existing conditional Task commit.

    Execution Workers never write the parent plan. Concurrent Leader acceptance
    sessions cannot overwrite each other's node decisions or reopen cancellation.
    """
    from mcp.artifact.sync import (
        _remote_meta_consistent_read,
        _commit_task_meta,
        _push_task_files,
    )

    local = completion if completion is not None else _read_json(_task_state_path(arguments, main_id))

    def write_report():
        _atomic_write_text(_task_dir(arguments, main_id) / "result.md", local["summary"] + "\n")

    def advance_phase(main):
        states = {n.get("status") for n in main.get("tasks", [])}
        current = main.get("status")
        phase = "in_progress" if states & {"in_progress", "submitted", "completed"} else "assigned" if "assigned" in states else "planned"
        if (current == "planned" and phase in {"assigned", "in_progress"}) or (current == "assigned" and phase == "in_progress"):
            from .transitions import _append_transition_history, _transition_actor
            main["status"] = phase
            _append_transition_history(main, current, phase, "delegate_task", _transition_actor(arguments))

    if not os.getenv("AGENTTEAMS_CONTROLLER_URL"):
        if task_update:
            advance_phase(local)
            refs.resolve("_write_task")(arguments, local)
        return refs.resolve("_sync_task")(arguments, main_id)
    key = f"shared/tasks/{main_id}/meta.json"
    for _ in range(3):
        remote, etag, error = _remote_meta_consistent_read(arguments, key)
        if error or not remote or etag is None:
            return False
        if remote.get("task_kind") != "main" or remote.get("status") in {
            "paused",
            "cancelled",
            "blocked",
        }:
            return False
        _read_status = remote.get("status")
        submitting = False
        if completion is not None:
            if _read_status == "completed":
                if remote.get("summary") != local["summary"]:
                    return False
                local.update(remote)
                write_report()
                return True
            if _read_status not in {"in_progress", "submitted"} or not remote.get("tasks") or any(
                n.get("status") != "completed" for n in remote["tasks"]
            ):
                return False
            # Reserve the exact report with the existing submitted transition.
            # A writer that loses this CAS must never upload its result.md.
            submitting = _read_status == "in_progress" or not remote.get("summary")
            if submitting:
                remote.update(status="submitted", summary=local["summary"])
            else:
                if remote["summary"] != local["summary"]:
                    return False
                for field in ("status", "result_path", "result_status", "deliverables", "completed_at"):
                    remote[field] = local[field]
                write_report()
        elif task_update:
            task_id, updates = task_update
            node = next(
                (n for n in remote.get("tasks", []) if n.get("task_id") == task_id),
                None,
            )
            if node is None or (
                node.get("status") in {"completed", "cancelled", "blocked", "revision"}
                and node.get("status") != updates.get("status")
            ):
                return False
            node.update(updates)
            advance_phase(remote)
        else:
            # Delivery receipts are advisory; never copy a stale whole plan.
            for field in ("requesterCompletionEventId", "requester_report"):
                if field in local:
                    remote[field] = local[field]
        refs.resolve("_write_task")(arguments, remote)
        # Node updates and receipt writes must not republish cached reports.
        if completion is not None and not submitting and not _push_task_files(
            arguments, main_id, exclude=None, result_paths=[], include_meta=False,
        ):
            return False
        if completion is not None and _read_status != remote["status"]:
            from .transitions import _append_transition_history, _transition_actor

            _append_transition_history(
                remote,
                _read_status,
                remote["status"],
                "complete_task",
                _transition_actor(arguments),
            )
        commit = _commit_task_meta(main_id, remote, etag, _runtime_team_name())
        if commit.get("ok"):
            if submitting:
                continue
            if completion is not None:
                completion.update(remote)
            return True
        if not commit.get("conflict"):
            return False
    return False


def _advance_main_task(
    arguments: dict[str, Any], main: dict[str, Any]
) -> dict[str, Any]:
    if main.get("status") not in {"planned", "assigned", "in_progress"}:
        raise ValueError("dispatch requires an active main task")
    assignments = []
    for node in _ready_nodes(main):
        if node.get("status") != "planned":
            continue
        if node.get("task_kind") not in {None, "execution"}:
            raise ValueError(
                "a coordinating main task cannot be dispatched as Worker execution"
            )
        result = refs.resolve("_taskflow")(
            {
                **arguments,
                "action": "delegate_task",
                "payload": {
                    "mainTaskId": main["task_id"],
                    "projectId": main.get("project_id", ""),
                    "taskId": node["task_id"],
                    "assignedTo": node["assigned_to"],
                    "roomId": main["room_id"],
                    "spec": node["spec"],
                    "decisionClass": "r3",
                },
            }
        )
        assignments.append(result)
        if not result.get("ok"):
            return {
                "ok": False,
                "assignments": assignments,
                "retryable": True,
                "error": result.get("error"),
            }
    return {"ok": True, "assignments": assignments}


def _complete_task(
    arguments: dict[str, Any], payload: dict[str, Any]
) -> dict[str, Any]:
    main_id = _safe_id(payload.get("taskId") or payload.get("mainTaskId"), "taskId")
    main = _load_main_plan(arguments, main_id)
    report = payload.get("report")
    if not isinstance(report, str) or not report.strip():
        raise ValueError("complete_task requires the verified final report")
    if main["status"] not in {"in_progress", "submitted", "completed"}:
        raise ValueError("main task must be active and unpaused before completion")
    from mcp.artifact.sync import _load_authoritative_task
    from mcp.project.flow import _completion_artifact_registered

    if not main.get("tasks") or any(
        n.get("status") != "completed" for n in main["tasks"]
    ):
        raise ValueError(
            "complete_task requires every execution subtask to be accepted"
        )
    for node in main["tasks"]:
        child = _load_authoritative_task(arguments, node["task_id"])
        if (
            child.get("main_task_id") != main_id
            or child.get("status") != "completed"
            or not _completion_artifact_registered(arguments, node["task_id"], accepted_child=child)
        ):
            raise ValueError(
                "complete_task requires accepted, artifact-registered subtasks of this main task"
            )
    if main["status"] == "completed" and main.get("summary") != report.strip():
        raise ValueError("completed task report is immutable")
    if main["status"] == "completed" and main.get("project_id") and main.get("requesterCompletionEventId"):
        # The authoritative task already records delivery. Repair only its
        # project entry, without rewriting the report or the task receipt.
        notice = {"sent": True, "reused": True, "eventId": main["requesterCompletionEventId"]}
        return _completion_result(arguments, main, notice, synced=True)
    report_path = _task_dir(arguments, main_id) / "result.md"
    if main["status"] == "submitted" and main.get("summary") and main["summary"] != report.strip():
        raise ValueError("retry complete_task with the submitted report")
    main.update(
        status="completed",
        summary=report.strip(),
        result_status="SUCCESS",
        result_path=f"shared/tasks/{main_id}/result.md",
        deliverables=[f"shared/tasks/{main_id}/result.md"],
        completed_at=main.get("completed_at") or _utc_timestamp(),
    )
    if not os.getenv("AGENTTEAMS_CONTROLLER_URL"):
        _atomic_write_text(report_path, main["summary"] + "\n")
        refs.resolve("_write_task")(arguments, main)
    if not _sync_main_plan(arguments, main_id, completion=main):
        return {
            "ok": False,
            "retryable": True,
            "error": "main task completion was not committed; notification withheld",
        }
    from mcp.room.notify import _send_requester_completion

    notice = _send_requester_completion(arguments, main, main_id)
    refs.resolve("_write_task")(arguments, main)
    synced = _sync_main_plan(arguments, main_id)
    return _completion_result(arguments, main, notice, synced)


def _completion_result(
    arguments: dict[str, Any], main: dict[str, Any], notice: dict[str, Any], synced: bool
) -> dict[str, Any]:
    result = {
        "ok": bool(synced and (notice.get("sent") or notice.get("skipped"))),
        "tool": "taskflow",
        "action": "complete_task",
        "task": main,
        "requesterNotification": notice,
        "synced": synced,
    }
    project_id = main.get("project_id")
    if not project_id:
        return result

    detail = ""
    try:
        # A retry can run in a fresh workspace with only the task cached.
        available = _project_state_path(arguments, project_id).is_file()
        if not available:
            available = refs.resolve("_pull_project")(arguments, project_id)
        result["projectSynced"] = available and refs.resolve("_update_project_task")(
            arguments, project_id, main["task_id"], status="completed"
        )
    except OSError as exc:
        result["projectSynced"] = False
        detail = f" ({exc})"
    if not result["projectSynced"]:
        result.update(
            ok=False, synced=False, retryable=True, statePersisted=True,
            error="Main task completed but project status sync failed. "
                  "Retry complete_task with the same report." + detail,
        )
    return result


def _main_task_action(
    arguments: dict[str, Any], payload: dict[str, Any]
) -> dict[str, Any]:
    if refs.resolve("_role")(arguments) != "leader":
        raise ValueError("main task orchestration requires leader role")
    action = arguments["action"]
    if action == "complete_task":
        return _complete_task(arguments, payload)
    main_id = _safe_id(payload.get("mainTaskId"), "mainTaskId")
    main = _load_main_plan(arguments, main_id)
    if action == "advance_task":
        return _advance_main_task(arguments, main)
    from mcp.project.flow import _accept_task_result

    result = _accept_task_result(arguments, payload, main_task_id=main_id)
    if "project" in result:
        result["mainTask"] = result.pop("project")
    result["tool"] = "taskflow"
    if result.get("ok") and result.get("accepted"):
        main = _load_main_plan(arguments, main_id)
        result["mainTaskReady"] = bool(main.get("tasks")) and all(
            n.get("status") == "completed" for n in main["tasks"]
        )
        if result["mainTaskReady"] and not os.getenv("TEAMHARNESS_COORDINATION_URL"):
            result["nextAction"] = {
                "tool": "taskflow",
                "action": "complete_task",
                "taskId": main_id,
                "requires": "verified final report",
            }
        if main.get("status") == "in_progress":
            result["dispatch"] = _advance_main_task(arguments, main)
            if not result["dispatch"].get("ok"):
                result.update(
                    ok=False,
                    retryable=True,
                    error="result accepted; downstream dispatch needs retry",
                )
    return result
