"""Deliver Project completion receipts."""
from __future__ import annotations

import json

import os

import time

from typing import Any

import urllib.error

import urllib.parse

import urllib.request

# Cross-group imports are top-level absolutes (see lifecycle/transitions.py
# note): mcp/ on sys.path keeps one module identity in both load modes.
from mcp.common import refs
from mcp.common.identity import _canonical_room_id
from mcp.common.io import _read_json, _utc_timestamp
from mcp.common.paths import _task_state_path, _project_dir
from mcp.transport.coordination import deliver_event
from .matrix import _matrix_room_member_user_ids, _team_human_matrix_ids, _team_leader_matrix_id
from .mention import MATRIX_ROOM_RE, _matrix_content

# Frozen notification-gap vocabulary. The Matrix core side hosts the
# same frozen table (core/outcomes.py DROP_REASONS); the shared codes
# must stay word-for-word identical on both sides and the tests pin
# the exact strings.
NOTIFICATION_GAP_REASONS = (
    "leader_not_in_room",  # the team leader's mxid is not in the task room
    "human_not_in_room",  # a human team member is not in the task room
    "no_room_id",  # the task has no room_id, nothing to notify
    "no_leader_mxid",  # no leader Matrix ID in the runtime config
    "matrix_env_missing",  # AGENTTEAMS_MATRIX_URL / token missing
    "room_send_failed",  # homeserver rejected the send or network failed
)

def _send_requester_completion(arguments: dict[str, Any], project: dict[str, Any], project_id: str) -> dict[str, Any]:
    route = project.get("reply_route") or {}
    if route.get("channel") != "matrix" or not route.get("target_session"):
        return {"sent": False, "skipped": True}
    if project.get("requesterCompletionEventId"):
        return {"sent": True, "reused": True, "eventId": project["requesterCompletionEventId"]}
    main_id = project_id if project.get("task_kind") == "main" else ""
    report = (_task_state_path(arguments, main_id).parent if main_id else _project_dir(arguments, project_id)) / "result.md"
    text = report.read_text(encoding="utf-8") if report.is_file() else "All project tasks have been accepted; no project summary file was provided."
    api_delivery = deliver_event("main_task_completed" if main_id else "project_completed",
        main_task_id=main_id, project_id=project.get("project_id", "") if main_id else project_id, recipient=route.get("target_user"),
        room_id=project.get("room_id") or project.get("source_room_id"), text=text)
    if api_delivery is not None and not api_delivery.get("external"):
        if api_delivery.get("sent"):
            project["requesterCompletionEventId"] = api_delivery.get("eventId")
            project["requester_report"] = {"pending": False, "reason": "project_completed", "sent_at": _utc_timestamp(), "delivery_id": api_delivery.get("deliveryId")}
        return api_delivery
    message = refs.resolve("_message")({
        **arguments, "action": "send", "channel": "matrix",
        "target": "room:" + route["target_session"],
        "message": f"{route.get('target_user', '')} {'MAIN_TASK_COMPLETED' if main_id else 'PROJECT_COMPLETED'}: {project_id}\n{text}",
        "workflowEvent": ({"type": "MAIN_TASK_COMPLETED", "task_id": main_id} if main_id else {"type": "PROJECT_COMPLETED", "project_id": project_id}),
        "transactionId": ("task-final-" if main_id else "project-final-") + project_id,
        "requesterReplyRoute": project.get("requester_reply_route") or {},
    })
    if not message.get("ok"):
        return {"sent": False, "error": message.get("error", "completion delivery failed")}
    project["requesterCompletionEventId"] = message.get("messageId")
    project["requester_report"] = {
        "pending": False, "reason": "main_task_completed" if main_id else "project_completed", "sent_at": _utc_timestamp(),
        "report_path": (f"shared/tasks/{main_id}/result.md" if main_id else f"shared/projects/{project_id}/result.md"),
    }
    return {"sent": True, "eventId": message.get("messageId")}


def _validate_assignee_membership(room_id: str, assignee: str) -> dict[str, Any]:
    """Validate that the assignee is a joined member of the target Matrix room.

    Strict when the Matrix environment is configured and the assignee is a
    Matrix mxid (``@user:server``): allow an existing invitation a bounded
    readiness wait, but never mark a task assigned when the Worker cannot
    receive the automatic notification. Skipped when the Matrix environment is
    unavailable (the notification would be skipped anyway) or the assignee is a
    display name (there is no mxid to verify).
    """
    homeserver = os.getenv("AGENTTEAMS_MATRIX_URL", "").strip()
    token = os.getenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "").strip()
    if not homeserver or not token:
        return {"ok": True, "skipped": "matrix env unavailable"}
    matrix_room_id = _canonical_room_id(room_id)
    if not matrix_room_id.startswith("!"):
        return {"ok": True, "skipped": f"non-Matrix room target: {room_id}"}
    assignee_mxid = str(assignee or "").strip()
    if not assignee_mxid.startswith("@"):
        return {"ok": True, "skipped": f"assignee is a display name, not an mxid: {assignee}"}
    try:
        members = _matrix_room_member_user_ids(matrix_room_id, {"join"})
        if assignee_mxid not in members and assignee_mxid in _matrix_room_member_user_ids(matrix_room_id, {"join", "invite"}):
            # New rooms can return before an invited Agent's sync accepts.
            # This is protocol readiness, not a reason to regenerate a plan.
            deadline = time.monotonic() + 5
            while assignee_mxid not in members:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    break
                time.sleep(min(0.2, remaining))
                members = _matrix_room_member_user_ids(matrix_room_id, {"join"})
    except (ValueError, urllib.error.HTTPError, urllib.error.URLError, TimeoutError, OSError, json.JSONDecodeError) as exc:
        return {"ok": False, "error": f"cannot verify room membership: {exc}"}
    if assignee_mxid in members:
        return {"ok": True, "member": True}
    return {
        "ok": False,
        "error": f"assignee {assignee_mxid} is not a joined member of room {matrix_room_id}",
    }


# Monkeypatch-sensitive (15-name set): register the real object, then rebind
# the module-level name to a proxy for the Project notification path.
refs.define("_validate_assignee_membership", _validate_assignee_membership)
_validate_assignee_membership = refs.proxy("_validate_assignee_membership")


def _send_project_completion_notification(
    arguments: dict[str, Any],
    project: dict[str, Any],
    project_id: str,
) -> dict[str, Any]:
    """Send the automatic PROJECT_COMPLETED event for complete_project.

    The caller (complete_project) invokes this only after the terminal
    state has been persisted locally and synced to shared storage — a
    failed sync withholds the event at the caller and returns a
    retryable failure instead, so this function never sends an event
    for state that shared storage does not have. Notification-level
    failures (no room, no leader, missing Matrix env, membership check,
    HTTP error) return a ``skipped`` result and never block the
    terminal project write, which is already persisted and synced. The
    event mentions the team leader and the human members in the task
    room so the requester sees project completion with the same
    salience as a task completion. On a successful send the
    projectCompletionEventId is recorded on the project object; the
    caller persists it, and a retried complete_project reuses the
    recorded event instead of pinging the room again.
    """
    if os.getenv("TEAMHARNESS_COORDINATION_URL", "").strip():
        return {"sent": False, "skipped": True, "reason": "API coordination projects completion progress"}
    leader = _team_leader_matrix_id()
    if not leader:
        return {
            "sent": False,
            "skipped": True,
            "error": "team leader Matrix ID not found in runtime config",
        }
    if project.get("projectCompletionEventId"):
        return {
            "sent": True,
            "eventId": str(project["projectCompletionEventId"]),
            "leader": leader,
            "reused": True,
        }
    room_id = ""
    tasks = project.get("tasks")
    if isinstance(tasks, list):
        for task in tasks:
            if not isinstance(task, dict):
                continue
            room_id = str(task.get("room_id") or "").strip()
            if not room_id:
                task_id = str(task.get("task_id") or task.get("taskId") or "").strip()
                if task_id:
                    task_state = _read_json(_task_state_path(arguments, task_id), {})
                    room_id = str(task_state.get("room_id") or "").strip()
            if room_id:
                break
    if not room_id:
        source_room_id = str(project.get("source_room_id") or "").strip()
        if MATRIX_ROOM_RE.fullmatch(_canonical_room_id(source_room_id)):
            room_id = source_room_id
    if not room_id:
        return {"sent": False, "skipped": True, "error": "project has no room_id"}
    membership = _validate_assignee_membership(room_id, leader)
    if not membership.get("ok"):
        return {
            "sent": False,
            "skipped": True,
            "error": str(membership.get("error") or "room membership check failed"),
        }
    notification = _send_project_event(
        room_id, project_id, str(project.get("title") or project_id)[:200], leader,
        _team_human_matrix_ids(),
    )
    if notification.get("sent"):
        # Recorded only after a successful send (the P0 ordering in
        # complete_project guarantees the state is durable first); the
        # caller persists it on the project state.
        project["projectCompletionEventId"] = notification.get("eventId")
    return notification


def _send_project_event(
    room_id: str, project_id: str, title: str, leader: str, humans: list[str],
) -> dict[str, Any]:
    homeserver = os.getenv("AGENTTEAMS_MATRIX_URL", "").rstrip("/")
    token = os.getenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "")
    if not homeserver or not token:
        return {
            "sent": False,
            "error": "AGENTTEAMS_MATRIX_URL and AGENTTEAMS_WORKER_MATRIX_TOKEN are required",
        }

    matrix_room_id = str(room_id or "").strip()
    if matrix_room_id.startswith("room:"):
        matrix_room_id = matrix_room_id[len("room:") :].strip()
    if not matrix_room_id.startswith("!"):
        return {"sent": False, "error": f"invalid Matrix room target: {room_id}"}

    notification_text = f"{leader} PROJECT_COMPLETED: {project_id} - Project completed: {title}".rstrip()
    mentions = [leader]
    for human in humans or []:
        if human and human != leader and human not in mentions:
            mentions.append(human)
    content = _matrix_content(notification_text, mentions)

    room_enc = urllib.parse.quote(matrix_room_id, safe="")
    txn = urllib.parse.quote(f"project-{project_id}-success", safe="")
    url = f"{homeserver}/_matrix/client/v3/rooms/{room_enc}/send/m.room.message/{txn}"
    request = urllib.request.Request(
        url,
        data=json.dumps(content).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="PUT",
    )
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = json.loads(response.read().decode("utf-8") or "{}")
        event_id = str(data.get("event_id") or "").strip()
        if not event_id:
            return {"sent": False, "error": "Matrix send returned no event_id"}
        return {
            "sent": True,
            "eventId": event_id,
            "roomId": matrix_room_id,
            "leader": leader,
            "humans": mentions[1:],
        }
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", errors="replace")[:200]
        return {
            "sent": False,
            "error": f"Matrix API error: HTTP {exc.code}: {body}",
        }
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"sent": False, "error": f"Matrix API error: {exc}"}


