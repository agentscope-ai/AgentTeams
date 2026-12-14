"""Finite collaboration plans belong to main Tasks; Project is optional membership."""

from __future__ import annotations

import os
from typing import Any

from mcp.common import refs
from mcp.common.config import _runtime_team_name
from mcp.common.io import _atomic_write_text, _read_json, _utc_timestamp
from mcp.common.paths import _task_dir, _task_state_path, _project_state_path
from mcp.common.payload import _safe_id
from mcp.project.state import _normalize_tasks, _validate_task_graph, _ready_nodes


def _load_main_plan(arguments: dict[str, Any], main_id: str) -> dict[str, Any]:
    main_id = _safe_id(main_id, "mainTaskId")
    from mcp.artifact.sync import _load_authoritative_task

    main = _load_authoritative_task(arguments, main_id)
    if main.get("task_kind") != "main" or main.get("task_id") != main_id:
        raise ValueError("mainTaskId must identify an existing coordinating main task")
    return main


def _sync_main_plan(
    arguments: dict[str, Any], main_id: str, *, task_update=None, completion: dict[str, Any] | None = None
) -> bool:
    """Merge only this node's change, using the existing conditional Task commit.

    Execution Workers never write the parent plan. Concurrent Leader acceptance
    sessions cannot overwrite each other's node decisions or reopen cancellation.
    """
    from mcp.artifact.sync import (
        _task_meta_versioned_read,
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
    # F4 (2026-11-26 d41 chain failure): the versioned read is
    # service-domain-first — on a task-write-cutover stack the service
    # row is the write authority and the S3 meta.json object is the
    # controller's plan-less registration snapshot (agent credentials
    # are storage-policy-denied from writing it), so a plain S3 bracket
    # read would merge node updates into a document that no longer
    # carries the task_plan — and its S3-domain ETag can never
    # satisfy the service putTaskMeta's view-CAS (a permanent 409
    # loop). Any legacy-shape answer or read failure falls back to the
    # S3 bracket read, byte-identical pre-cutover behaviour.
    team = str(_runtime_team_name() or "").strip()
    for _ in range(3):
        remote, etag, error, _service_domain = _task_meta_versioned_read(
            arguments, main_id, team, key
        )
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


def _start_task(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    main_id = _safe_id(payload.get("taskId"), "taskId")
    project_id = str(payload.get("projectId") or "")
    if project_id:
        project_id = _safe_id(project_id, "projectId")
        if not refs.resolve("_pull_project")(arguments, project_id):
            raise ValueError("cannot read optional project membership (retry)")
        project = _read_json(_project_state_path(arguments, project_id))
        if not project or project.get("status") not in {"active", "running"}:
            raise ValueError(
                "projectId must identify an existing active Project; start_task never creates Projects"
            )
    spec = payload.get("spec")
    if not isinstance(spec, str) or not spec.strip():
        raise ValueError("start_task requires the original request in spec")
    raw = payload.get("tasks")
    if (
        not isinstance(raw, list)
        or not raw
        or any(not isinstance(n, dict) for n in raw)
    ):
        raise ValueError("start_task requires execution subtasks in tasks")
    if any(n.get("task_kind", n.get("taskKind", "execution")) != "execution" for n in raw):
        raise ValueError("a coordinating main task cannot be an execution subtask")
    nodes = _normalize_tasks(raw, {})
    # The first version supports one coordinating main with execution leaves.
    # Parentage and dependency are separate, not inferred from the DAG edges.
    for node in nodes:
        if node["task_id"] == main_id or node.get("parent_task_id", main_id) != main_id:
            raise ValueError("every execution task must belong to this main task")
        if (
            not node.get("assigned_to")
            or not node.get("spec")
            or node["status"] != "planned"
        ):
            raise ValueError(
                "every execution task requires spec, assignedTo and initial planned status"
            )
        node.pop("parent_task_id", None)
    _validate_task_graph(nodes)
    for node in nodes:
        node["parent_task_id"] = main_id
        node["task_kind"] = "execution"
        # Idempotent banner transform: an LLM retry may echo the already
        # bannered spec back; re-prefixing would double-stack the original
        # request and fail the preserve gate on every subsequent retry.
        if not str(node.get("spec") or "").startswith("# Original request"):
            node["spec"] = (
                "# Original request\n"
                + spec.strip()
                + "\n\n# Your assignment\n"
                + node["spec"]
            )
    if os.getenv("TEAMHARNESS_COORDINATION_URL"):
        from mcp.transport.coordination import native_team_members

        members = native_team_members(
            str(payload.get("teamId") or _runtime_team_name())
        )
        eligible = {
            v
            for m in members
            if m.get("nativeCoordinationSupported") is True
            for v in (m.get("name"), m.get("matrixUserID"))
            if v
        }
        if any(n["assigned_to"] not in eligible for n in nodes):
            raise ValueError(
                "native coordination is unavailable for one or more assignees"
            )
    from mcp.artifact.sync import _load_authoritative_task_optional

    existing = _load_authoritative_task_optional(arguments, main_id)
    pending = bool(existing and existing.get("status") == "planned" and not existing.get("tasks"))
    if pending and existing.get("spec") != spec:
        raise ValueError("planning must preserve the original assigned request")
    if existing and not pending:

        def shape(items):
            return [
                {
                    k: n.get(k)
                    for k in (
                        "task_id",
                        "title",
                        "assigned_to",
                        "depends_on",
                        "parent_task_id",
                        "spec",
                    )
                }
                for n in items
            ]

        drifted: list[str] = []
        if existing.get("task_kind") != "main":
            drifted.append("task_kind")
        original_shape = shape(existing.get("tasks", []))
        retry_shape = shape(nodes)
        if original_shape != retry_shape:
            if len(original_shape) != len(retry_shape):
                detail = f"task count differs ({len(original_shape)} vs {len(retry_shape)})"
            else:
                detail = ""
                for i, (original, retry) in enumerate(zip(original_shape, retry_shape)):
                    for key in ("task_id", "title", "assigned_to", "depends_on", "parent_task_id", "spec"):
                        if original.get(key) != retry.get(key):
                            detail = f"tasks[{i}].{key} differs from the original plan"
                            break
                    if detail:
                        break
            drifted.append(f"tasks: {detail}" if detail else "tasks")
        if existing.get("project_id", "") != project_id:
            drifted.append("project_id")
        if existing.get("requester", "") != payload.get("requester", ""):
            drifted.append("requester")
        if existing.get("source_room_id", "") != payload.get("sourceRoomId", ""):
            drifted.append("source_room_id")
        if existing.get("reply_route", {}) != payload.get("replyRoute", {}):
            drifted.append("reply_route")
        if drifted:
            raise ValueError(
                "start_task retry must preserve the original plan, membership and requester; "
                f"drifted field(s): {', '.join(drifted)}"
            )
        main = existing
        if main.get("status") == "planned":
            # A legacy main document recorded before start_task activated
            # the plan at commit time may still sit in planned when the
            # delegate write-back chain dropped its advance. Re-submitting
            # the unchanged plan is the protocol's self-healing step:
            # activate the main document so worker acknowledgements can
            # proceed instead of deadlocking on the ack precondition.
            from .transitions import _append_transition_history, _transition_actor

            _append_transition_history(
                main,
                "planned",
                "assigned",
                "start_task",
                _transition_actor(arguments),
                note="start_task retry activates a stuck planned main task",
            )
            main["status"] = "assigned"
            refs.resolve("_write_task")(arguments, main)
            if not refs.resolve("_sync_task")(arguments, main_id):
                return {
                    "ok": False,
                    "retryable": True,
                    "error": "main task could not be activated; no assignments sent",
                }
    else:
        for node in nodes:
            if (
                _load_authoritative_task_optional(arguments, node["task_id"])
                is not None
            ):
                raise ValueError("subtask ID already exists: " + node["task_id"])
        from mcp.room.matrix import _assignee_matrix_id

        invite = list(
            dict.fromkeys(_assignee_matrix_id(n["assigned_to"]) for n in nodes)
        )
        if "" in invite:
            raise ValueError("assignedTo must resolve to a full Matrix identity")
        # Room identity is the main Task, even when an optional Project exists.
        room = refs.resolve("_roomflow")(
            {
                **arguments,
                "action": "create_task_room",
                "payload": {
                    **payload,
                    "projectId": "",
                    "taskId": main_id,
                    "invite": invite,
                },
            }
        )
        if not room.get("ok"):
            return room
        main = {
            **(existing or {}),
            "task_id": main_id,
            "task_kind": "main",
            "title": (existing or {}).get("title") or payload.get("title") or main_id,
            "team_id": payload.get("teamId") or _runtime_team_name(),
            # Assigned at plan commit: the leader (assigned_to below)
            # coordinates the dispatch, so the plan is active from the
            # moment it is committed. A planned document here would have to
            # wait on the delegate write-back chain to activate it, leaving
            # worker acknowledgements rejected in the meantime.
            "status": "assigned",
            "assigned_to": (existing or {}).get("assigned_to") or refs.resolve("_runtime_identity")(),
            "project_id": project_id,
            "plan_type": "dag",
            "dispatch_mode": "automatic",
            "room_id": room["roomId"],
            "source_room_id": (existing or {}).get("source_room_id") or payload.get("sourceRoomId", ""),
            "requester": (existing or {}).get("requester") or payload.get("requester", ""),
            "reply_route": (existing or {}).get("reply_route") or payload.get("replyRoute", {}),
            "requester_reply_route": (existing or {}).get("requester_reply_route") or payload.get("requesterReplyRoute", {}),
            "created_at": (existing or {}).get("created_at") or _utc_timestamp(),
            "tasks": nodes,
            "spec_path": f"shared/tasks/{main_id}/spec.md",
        }
        directory = _task_dir(arguments, main_id)
        directory.mkdir(parents=True, exist_ok=True)
        (directory / "spec.md").write_text(spec.strip() + "\n", encoding="utf-8")
        refs.resolve("_write_task")(arguments, main)
        if not refs.resolve("_sync_task")(arguments, main_id):
            return {
                "ok": False,
                "retryable": True,
                "error": "main task could not be synchronized; no assignments sent",
            }
    if project_id:
        # Only the main task belongs in the optional Project's aggregation.
        if not refs.resolve("_pull_project")(arguments, project_id):
            raise ValueError("cannot refresh optional project membership (retry)")
        project = _read_json(_project_state_path(arguments, project_id))
        if not any(n.get("task_id") == main_id for n in project.get("tasks", [])):
            project.setdefault("tasks", []).append(
                {
                    "task_id": main_id,
                    "title": main["title"],
                    "status": main["status"],
                    "depends_on": [],
                }
            )
            refs.resolve("_write_json")(
                _project_state_path(arguments, project_id), project
            )
            if not refs.resolve("_sync_project")(arguments, project_id):
                raise ValueError("optional project membership sync failed (retry)")
    dispatch = _advance_main_task(arguments, main)
    saved = _read_json(_task_state_path(arguments, main_id))
    receipt = {
        **saved,
        "tasks": [{k: v for k, v in n.items() if k != "spec"} for n in saved["tasks"]],
    }
    return {
        "ok": dispatch["ok"],
        "tool": "taskflow",
        "action": "start_task",
        "task": receipt,
        "roomId": main["room_id"],
        "reused": bool(existing),
        "dispatch": dispatch,
    }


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
        if not child.get("main_task_id"):
            # The same unbound-child gap as acceptance: a Controller-created
            # DAG child has no plan membership, and the Controller permits the
            # first binding only from the coordinating main task's owner (this
            # leader). Bind it before the gate below; the sync commits the
            # binding to shared storage. A mismatched binding still fails the
            # gate.
            child["main_task_id"] = main_id
            refs.resolve("_write_task")(arguments, child)
            if not refs.resolve("_sync_task")(arguments, node["task_id"]):
                return {
                    "ok": False,
                    "retryable": True,
                    "error": "subtask plan-membership binding was not committed",
                }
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
    if action == "start_task":
        return _start_task(arguments, payload)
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
