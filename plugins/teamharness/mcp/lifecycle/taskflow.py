# task meta/console helpers and the taskflow tool implementation (-a2: real module)
from __future__ import annotations

import datetime

import json

import os

import uuid

from typing import Any

# Cross-group imports are top-level absolutes (`common.*`) — see the note in
# transitions.py: mcp/ on sys.path makes the identity identical in both
# `import server` and `import mcp.server` modes.
from mcp.common import refs
from mcp.common.config import _protocol_enforce_enabled
from mcp.common.constants import ALLOWED_TASK_RESULT_STATUSES, LOOP_STATUSES_BLOCKING_DISPATCH
from mcp.common.errors import (
    _persisted_state_failure_result,
    _pull_failed_response,
    _sync_failure_result,
    _uncommitted_state_failure_result,
    _workspace_sync_refusal_result,
)
from mcp.common.identity import _canonical_account, _canonical_assignee
from mcp.common.io import _atomic_write_text, _read_json, _safe_read_bytes, _utc_timestamp
from mcp.common.payload import _first_text, _payload, _safe_id
from mcp.common.paths import _governance_root, _project_state_path, _task_dir, _task_state_path, _task_result_path
from mcp.artifact import sync as artifact_sync
from mcp.artifact.publish import (
    _attachment_parent_event_id,
    _normalize_workspace_artifact_path,
    _path_is_under,
)
from mcp.artifact.sync import (
    _commit_task_guarded,
    _load_authoritative_task,
    _load_authoritative_task_optional,
    _task_workspace_plan,
)
from mcp.project.state import _loop_pause_state
from mcp.room.matrix import _assignee_matrix_id, _matrix_user_id, _team_human_matrix_ids, _team_leader_matrix_id
from mcp.room.notify import _send_attention_notification, _task_completion_notification
from .policy_effects import policy_fingerprint, policy_warning_marker
from .review import (
    ProtocolGuardError,
    _account_of,
    _approval_authorized,
    _guard_delegate_decision_class,
    _review_task_action,
)
from .signal_events import _emit_signal_event
from .transitions import (
    IllegalTransitionError,
    _append_transition_history,
    _attention_resolved_status,
    _attention_stall_escalate,
    _decision_status_of,
    _reject_task_transition,
    _require_task_mutable,
    _terminal_task_status,
    _transition_actor,
    _transition_actor_source,
    _transition_guidance,
)

# Cross-group call-time lookups (common.refs): these names are still exec'd
# fragments or server-level definitions in the -a2 intermediate state; they
# resolve against the bound mcp/server.py namespace at call time, so test
# monkeypatches of server attributes stay visible.
_continuation_delivery_id = refs.proxy("_continuation_delivery_id")
_resolve_task_continuation = refs.proxy("_resolve_task_continuation")
_validate_assignment_room = refs.proxy("_validate_assignment_room")
_source_room_id_from_payload = refs.proxy("_source_room_id_from_payload")
_submission_result = refs.proxy("_submission_result")
_notification_needed = refs.proxy("_notification_needed")
_project_id_for_pull = refs.proxy("_project_id_for_pull")
_task_result_digest = refs.proxy("_task_result_digest")
_validate_task_redelegation = refs.proxy("_validate_task_redelegation")
_publish_task_artifacts = refs.proxy("_publish_task_artifacts")
_pull_project = refs.proxy("_pull_project")
_pull_task = refs.proxy("_pull_task")
_send_delegate_notification = refs.proxy("_send_delegate_notification")
_sync_task = refs.proxy("_sync_task")
_update_project_task = refs.proxy("_update_project_task")
_validate_assignee_membership = refs.proxy("_validate_assignee_membership")
_write_json = refs.proxy("_write_json")
_role = refs.proxy("_role")
_transition_task = refs.proxy("_transition_task")
# The trusted runtime role (server.py): operator-set env / runtime config,
# never the tool payload — the only authority an approval close may rely
# on (#1467 round 4).
_runtime_role = refs.proxy("_runtime_role")
_runtime_identity = refs.proxy("_runtime_identity")


def _require_dispatch_allowed(project: dict[str, Any]) -> None:
    paused, sources = _loop_pause_state(project)
    if paused:
        raise ValueError(f"project is paused (sources: {', '.join(sources)})")
    # A loop decision can stop dispatch independently of a Controller pause.
    loop = project.get("loop")
    if project.get("plan_type") == "loop" and isinstance(loop, dict):
        status = str(loop.get("status") or "running")
        if status in LOOP_STATUSES_BLOCKING_DISPATCH:
            raise ValueError(f"cannot delegate while loop is {status}")


def _require_task_assignee(task: dict[str, Any]) -> None:
    assigned = str(task.get("assigned_to") or task.get("assignedTo") or "").strip()
    actor = _runtime_identity()
    if not assigned or not actor:
        return  # Legacy/offline tasks may have no trusted assignment identity.
    owner_mxid = _assignee_matrix_id(assigned)
    actor_mxid = _matrix_user_id()
    matches = (
        _canonical_assignee(owner_mxid) == _canonical_assignee(actor_mxid)
        if owner_mxid and actor_mxid
        else _canonical_account(assigned) == _canonical_account(actor)
    )
    if not matches:
        raise ValueError(f"task is assigned to {assigned}, not runtime member {actor}")


def _progress_assignment(task: dict[str, Any]) -> tuple[str, ...]:
    # An ACK may advance status, but the report still belongs to the
    # same task and assignment, including for legacy callers without a runtime ID.
    return (
        _first_text(task.get("task_id"), task.get("taskId")),
        _first_text(task.get("project_id"), task.get("projectId")),
        _first_text(task.get("assigned_to"), task.get("assignedTo")),
        _first_text(task.get("team_id"), task.get("teamId")),
        _first_text(task.get("main_task_id"), task.get("mainTaskId")),
        _first_text(task.get("task_plan_id"), task.get("taskPlanId")),
        _first_text(task.get("notifyTxn")),
    )


def _require_progress_target(arguments: dict[str, Any], task_id: str, task: dict[str, Any]) -> str:
    _require_task_assignee(task)
    _require_task_mutable(arguments, task, task_id, "report_progress")
    # Progress notes only exist while the task is actually in flight.
    status = str(task.get("status") or "")
    if status not in ("assigned", "in_progress"):
        _reject_task_transition(
            status,
            status,
            "report_progress",
            (
                f"illegal_transition: report_progress: task is '{status}'; "
                "ack_task it first"
            ),
            arguments=arguments,
            task_id=task_id,
        )
    return status


_TASKFLOW_MUTATING_ACTIONS = frozenset({
    "delegate_task",
    "ack_task",
    "submit_task",
    "cancel_task",
    "report_progress",
    "request_attention",
    "review_task",
})

# Completion-report conclusions (TH-9): submit_task carries a 3-5 item
# conclusions array. Fewer than 3 is a warning by default and a rejection
# when AGENTTEAMS_TASK_CONCLUSIONS_STRICT is on; more than 5 are all
# persisted, but the completion notification caps at 5 and points to the
# task meta for the rest. Conclusions are deliberately EXCLUDED from the
# result digest: reworded conclusions do not change the submission
# identity, so an exact retry of the digest inputs may still carry a
# repaired list.
_MIN_CONCLUSIONS = 3
_MAX_CONCLUSIONS = 5


def _conclusions_strict_mode() -> bool:
    return os.getenv("AGENTTEAMS_TASK_CONCLUSIONS_STRICT", "").strip().lower() in {
        "1",
        "true",
        "yes",
        "on",
    }


def _normalize_conclusions(value: Any) -> list[str]:
    if not isinstance(value, list):
        raise ValueError("conclusions must be a list of strings")
    normalized: list[str] = []
    for item in value:
        text = str(item or "").strip()
        if not text:
            continue
        if len(text) > 500:
            text = text[:500] + "..."
        normalized.append(text)
    return normalized


def _load_task(arguments: dict[str, Any], task_id: str) -> dict[str, Any]:
    task = _read_json(_task_state_path(arguments, task_id))
    if not task:
        raise ValueError("task not found")
    if not task.get("task_id") and task.get("taskId"):
        task["task_id"] = str(task["taskId"])
    return task


def _revalidate_dispatch_mandate(
    arguments: dict[str, Any], task: dict[str, Any], task_id: str
) -> None:
    """TH-21: revalidate the recorded dispatch mandate before a resume.

    Raises ``policy_changed`` when the workspace governance state moved
    after dispatch (recorded ``dispatch.policy_version`` != current
    fingerprint) — the recorded mandate no longer covers this run and the
    task must be re-dispatched under the current policy. Records without a
    dispatch mandate, or with the version-0 pre-fence baseline, keep the
    legacy behavior and are never rejected.
    """
    dispatch = task.get("dispatch")
    if not isinstance(dispatch, dict):
        return
    try:
        recorded = int(dispatch.get("policy_version") or 0)
    except (TypeError, ValueError):
        recorded = 0
    if recorded <= 0:
        return
    current = policy_fingerprint(_governance_root(arguments))
    if current != recorded:
        raise ValueError(
            f"policy_changed: the governance policy moved since dispatch "
            f"(recorded policy_version {recorded}, current {current}); "
            f"re-delegate {task_id} (delegate_task) to the same assignee to "
            f"re-anchor under the current policy, or reassign to a new "
            f"assignee, or cancel+redelegate"
        )


def _current_policy_version(arguments: dict[str, Any]) -> int | None:
    """Workspace governance fingerprint, or None when no workspace resolves."""
    try:
        return policy_fingerprint(_governance_root(arguments))
    except (OSError, ValueError):
        return None


def _build_dispatch_mandate(
    arguments: dict[str, Any], *, task_id: str, project_id: str, assigned_to: str
) -> dict[str, Any]:
    """TH-21 mandate quadruple anchored to the current workspace policy.

    No resolvable workspace keeps the established version-0 baseline; a
    pinned harness workspace with no governance files at its governance root
    also records a ``policy_warning`` audit marker (fail-open kept).
    """
    try:
        policy_root = _governance_root(arguments)
    except (OSError, ValueError):
        policy_root = None
    version = policy_fingerprint(policy_root) if policy_root is not None else 0
    mandate = {
        "policy_version": version,
        "basis": "taskflow.delegate_task",
        "actor": _transition_actor(arguments),
        "scope": {
            "task_id": task_id,
            "project_id": project_id,
            "assigned_to": assigned_to or "",
        },
    }
    warning = policy_warning_marker(policy_root, version)
    if warning:
        mandate["policy_warning"] = warning
    return mandate


def _dispatch_reanchor_needed(arguments: dict[str, Any], task: dict[str, Any]) -> bool:
    """TH-21 follow-up: True when the recorded mandate is absent or stale.

    A missing mandate is always re-anchored (a failed residual write or a
    pre-fence record must not be stranded). With a mandate present but no
    resolvable workspace, keep the recorded version and its enforcement
    instead of downgrading it to the version-0 baseline.
    """
    dispatch = task.get("dispatch")
    if not isinstance(dispatch, dict):
        return True
    current = _current_policy_version(arguments)
    if current is None:
        return False
    try:
        recorded = int(dispatch.get("policy_version") or 0)
    except (TypeError, ValueError):
        recorded = 0
    return recorded != current


def _project_task_for_meta(arguments: dict[str, Any], task: dict[str, Any]) -> dict[str, Any]:
    project_id = _first_text(task.get("project_id"), task.get("projectId"))
    task_id = _first_text(task.get("task_id"), task.get("taskId"))
    if not project_id or not task_id:
        return {}
    project = _read_json(_project_state_path(arguments, project_id))
    tasks = list(project.get("tasks", []) if isinstance(project.get("tasks"), list) else [])
    loop = project.get("loop") if isinstance(project.get("loop"), dict) else {}
    if isinstance(loop.get("tasks"), list):
        tasks.extend(loop["tasks"])
    for item in tasks:
        if isinstance(item, dict) and _first_text(item.get("task_id"), item.get("taskId")) == task_id:
            return item
    return {}


def _preserve_task_meta_fields(arguments: dict[str, Any], task: dict[str, Any]) -> None:
    """Keep correlation fields when taskflow writes after a remote pull.

    filesync pull and ack_task can replace local ``meta.json`` with a remote
    copy that omits ``room_id`` / ``assigned_to``.  Preserve non-empty local
    values and fall back to the project plan node when still missing.
    """
    task_id = _first_text(task.get("task_id"), task.get("taskId"))
    if not task_id:
        return
    existing = _read_json(_task_state_path(arguments, task_id))
    project_task = _project_task_for_meta(arguments, task)
    for snake, camel in (
        ("room_id", "roomId"),
        ("assigned_to", "assignedTo"),
        ("project_id", "projectId"),
    ):
        if _first_text(task.get(snake), task.get(camel)):
            continue
        preserved = _first_text(
            existing.get(snake),
            existing.get(camel),
            project_task.get(snake),
            project_task.get(camel),
        )
        if preserved:
            task[snake] = preserved


def _ensure_console_task_meta(arguments: dict[str, Any], task: dict[str, Any]) -> None:
    _preserve_task_meta_fields(arguments, task)
    project_task = _project_task_for_meta(arguments, task)
    task["task_id"] = _first_text(task.get("task_id"), task.get("taskId"))
    task["project_id"] = _first_text(task.get("project_id"), task.get("projectId"))
    task["room_id"] = _first_text(task.get("room_id"), task.get("roomId"))
    task["spec_path"] = _first_text(task.get("spec_path"), task.get("specPath"))
    source_room_id = _first_text(task.get("source_room_id"), task.get("sourceRoomId"), project_task.get("source_room_id"))
    if source_room_id:
        task["source_room_id"] = source_room_id
    task["task_title"] = _first_text(
        task.get("task_title"),
        task.get("taskTitle"),
        project_task.get("title"),
        task.get("title"),
        task["task_id"],
    )
    task["assigned_to"] = _first_text(
        task.get("assigned_to"),
        task.get("assignedTo"),
        project_task.get("assigned_to"),
        project_task.get("assignedTo"),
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


refs.define("_write_task", _write_task)
# Self-calls go through the proxy so a test monkeypatch of server._write_task
# is visible from inside this module.
_write_task = refs.proxy("_write_task")


def _validate_task_result_status(value: Any) -> str:
    status = str(value or "SUCCESS").strip()
    if status not in ALLOWED_TASK_RESULT_STATUSES:
        raise ValueError(f"unsupported result status: {status}")
    return status


def _validate_iso8601(value: str, field: str) -> None:
    """Reject a deadline that is not an ISO-8601 timestamp (Z tolerated)."""
    try:
        datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as exc:
        raise ValueError(f"{field} must be an ISO-8601 timestamp") from exc


# ---------------------------------------------------------------------------
# NMH structured envelope (2026-11-18): the machine-readable Q/A envelope
# carried alongside request_attention. NMH stays a prompt protocol; this is
# only its transport, so every field is optional and a legacy record (no nmh
# key) keeps its exact shape.
# ---------------------------------------------------------------------------

NMH_QUESTION_KIND = "nmh_question"
_NMH_PHASES = {"explore", "lock"}
_NMH_NODE_MAX_LEN = 64


def _validate_attention_options(raw_options: Any) -> list[dict[str, Any]]:
    """Validate the S0 options[] contract (#1449 strictness): a list of
    {id, label} objects (at most 10), unique non-empty string ids, optional
    description capped at 300 chars. Shared by the top-level payload and the
    NMH envelope's nested echo so both reject identically."""
    if not isinstance(raw_options, list) or len(raw_options) > 10:
        raise ValueError(
            "options must be a list of {id, label} objects with at most 10 entries"
        )
    options: list[dict[str, Any]] = []
    seen: set[str] = set()
    for entry in raw_options:
        if not isinstance(entry, dict):
            raise ValueError("options entries must be {id, label} objects")
        raw_id = entry.get("id")
        raw_label = entry.get("label")
        if not isinstance(raw_id, str) or not isinstance(raw_label, str):
            raise ValueError("options entries require string id and label")
        option_id = raw_id.strip()
        option_label = raw_label.strip()
        if not option_id or not option_label:
            raise ValueError("options entries require non-empty string id and label")
        if option_id in seen:
            raise ValueError("options ids must be unique")
        seen.add(option_id)
        option: dict[str, Any] = {"id": option_id, "label": option_label}
        raw_description = entry.get("description")
        if raw_description is not None and not isinstance(raw_description, str):
            raise ValueError("options entries require a string description")
        description = (raw_description or "").strip()
        if description:
            option["description"] = description[:300]
        options.append(option)
    return options


def _validate_nmh_envelope(
    raw_nmh: Any,
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Validate one payload.nmh envelope.

    Returns (envelope, nested): the envelope is what lands on
    attention[i].nmh (kind/node/index/total/phase/options_echo; only the
    keys the caller provided, plus the canonical kind). The nested dict
    carries the self-contained aliases a pure-NMH caller may put inside the
    envelope (options / suggested / expires_at) so the caller can merge them
    with the top-level fields before writing the record.

    Unknown keys are tolerated (forward compatible); malformed known keys
    fail closed before any write.
    """
    if not isinstance(raw_nmh, dict):
        raise ValueError("nmh must be an object")
    envelope: dict[str, Any] = {"kind": NMH_QUESTION_KIND}
    raw_kind = raw_nmh.get("kind")
    if raw_kind is not None and (
        not isinstance(raw_kind, str) or raw_kind.strip() != NMH_QUESTION_KIND
    ):
        raise ValueError(f"nmh.kind must be '{NMH_QUESTION_KIND}'")
    raw_node = raw_nmh.get("node")
    if raw_node is not None:
        if not isinstance(raw_node, str):
            raise ValueError("nmh.node must be a string")
        node = raw_node.strip()
        if not node:
            raise ValueError("nmh.node must be non-empty")
        if len(node) > _NMH_NODE_MAX_LEN or any(
            ch.isspace() or ch in "[]/\\" for ch in node
        ):
            raise ValueError(
                "nmh.node must be at most 64 chars without whitespace, brackets or slashes"
            )
        envelope["node"] = node
    index = raw_nmh.get("index")
    if index is not None:
        if isinstance(index, bool) or not isinstance(index, int) or index < 1:
            raise ValueError("nmh.index must be a positive integer")
        envelope["index"] = index
    total = raw_nmh.get("total")
    if total is not None:
        if isinstance(total, bool) or not isinstance(total, int) or total < 1:
            raise ValueError("nmh.total must be a positive integer")
        envelope["total"] = total
    if "index" in envelope and "total" in envelope and envelope["index"] > envelope["total"]:
        raise ValueError("nmh.index must be less than or equal to nmh.total")
    raw_phase = raw_nmh.get("phase")
    if raw_phase is not None:
        if not isinstance(raw_phase, str) or raw_phase.strip().lower() not in _NMH_PHASES:
            raise ValueError("nmh.phase must be one of explore, lock")
        envelope["phase"] = raw_phase.strip().lower()
    raw_echo = raw_nmh.get("options_echo")
    if raw_echo is not None:
        if isinstance(raw_echo, bool):
            envelope["options_echo"] = raw_echo
        elif isinstance(raw_echo, list):
            echoed: list[str] = []
            for item in raw_echo:
                if not isinstance(item, str) or not item.strip():
                    raise ValueError("nmh.options_echo entries must be non-empty strings")
                if item.strip() in echoed:
                    raise ValueError("nmh.options_echo ids must be unique")
                echoed.append(item.strip())
            envelope["options_echo"] = echoed
        else:
            raise ValueError("nmh.options_echo must be a boolean or a list of option ids")
    nested: dict[str, Any] = {}
    raw_options = raw_nmh.get("options")
    if raw_options is not None:
        nested["options"] = _validate_attention_options(raw_options)
    raw_suggested = raw_nmh.get("suggested")
    if raw_suggested is not None:
        if not isinstance(raw_suggested, str):
            raise ValueError("nmh.suggested must be a string")
        if raw_suggested.strip():
            nested["suggested"] = raw_suggested.strip()
    raw_expires = raw_nmh.get("expires_at", raw_nmh.get("expiresAt"))
    if raw_expires is not None:
        if not isinstance(raw_expires, str):
            raise ValueError("nmh.expires_at must be a string")
        if raw_expires.strip():
            _validate_iso8601(raw_expires.strip(), "nmh.expires_at")
            nested["expires_at"] = raw_expires.strip()
    return envelope, nested


def _nmh_terminal(nmh: Any) -> bool:
    """Terminal NMH question: the lock phase, or the last of a declared
    sequence. A record without a valid nmh envelope is never terminal (the
    legacy close paths keep their exact behaviour)."""
    if not isinstance(nmh, dict):
        return False
    if str(nmh.get("phase") or "") == "lock":
        return True
    index = nmh.get("index")
    total = nmh.get("total")
    return (
        isinstance(index, int)
        and not isinstance(index, bool)
        and isinstance(total, int)
        and not isinstance(total, bool)
        and index >= total
        and total >= 1
    )


def _nmh_lock_nodes(attention: list[Any], resolution: str) -> list[dict[str, Any]]:
    """Derive nmhLock.nodes from the persisted NMH attention records: one
    entry per decision-tree node, the latest question of a node winning.
    status is 'answered' once the record is resolved, 'pending' otherwise;
    the answer is the recorded resolution text (empty when the legacy close
    path recorded none)."""
    nodes: dict[str, dict[str, Any]] = {}
    for item in attention:
        if not isinstance(item, dict):
            continue
        nmh = item.get("nmh")
        if not isinstance(nmh, dict):
            continue
        node_id = str(nmh.get("node") or "").strip()
        if not node_id:
            continue
        resolved = bool(item.get("resolved"))
        answer = str(item.get("resolution") or "") if resolved else ""
        nodes[node_id] = {
            "id": node_id,
            "status": "answered" if resolved else "pending",
            "answer": answer,
        }
    return list(nodes.values())


def _validate_nmh_lock_payload(raw_lock: Any) -> dict[str, Any]:
    """Validate an explicit payload.nmhLock override (all fields optional).

    The server owns the locked_at timestamp; the caller may override the
    derived nodes and attach the decomposition's spec reference.
    """
    if raw_lock is None:
        return {}
    if not isinstance(raw_lock, dict):
        raise ValueError("nmhLock must be an object")
    out: dict[str, Any] = {}
    raw_nodes = raw_lock.get("nodes")
    if raw_nodes is not None:
        if not isinstance(raw_nodes, list) or not raw_nodes:
            raise ValueError("nmhLock.nodes must be a non-empty list")
        cleaned: list[dict[str, Any]] = []
        seen: set[str] = set()
        for entry in raw_nodes:
            if not isinstance(entry, dict):
                raise ValueError("nmhLock.nodes entries must be objects")
            raw_id = entry.get("id")
            if not isinstance(raw_id, str) or not raw_id.strip():
                raise ValueError("nmhLock nodes require a non-empty string id")
            node_id = raw_id.strip()
            if node_id in seen:
                raise ValueError("nmhLock node ids must be unique")
            seen.add(node_id)
            raw_status = entry.get("status", "")
            if not isinstance(raw_status, str) or not raw_status.strip():
                raise ValueError("nmhLock nodes require a non-empty string status")
            raw_answer = entry.get("answer", "")
            if raw_answer is not None and not isinstance(raw_answer, str):
                raise ValueError("nmhLock node answer must be a string")
            cleaned_entry: dict[str, Any] = {
                "id": node_id,
                "status": raw_status.strip(),
            }
            answer = (raw_answer or "").strip()
            if answer:
                cleaned_entry["answer"] = answer[:500]
            cleaned.append(cleaned_entry)
        out["nodes"] = cleaned
    for key in ("spec_ref", "specRef"):
        raw_spec = raw_lock.get(key)
        if raw_spec is None:
            continue
        if not isinstance(raw_spec, str):
            raise ValueError("nmhLock.spec_ref must be a string")
        if raw_spec.strip():
            out["spec_ref"] = raw_spec.strip()
            break
    return out


def _build_nmh_lock(
    attention: list[Any],
    resolution: str,
    override: dict[str, Any],
    locked_at: str,
) -> dict[str, Any]:
    """The terminal lock marker written to task.nmhLock: server clock, one
    node entry per NMH decision node, and the optional spec reference the
    decomposition (plan_dag) will consume."""
    lock: dict[str, Any] = {
        "locked_at": locked_at,
        "nodes": override.get("nodes") or _nmh_lock_nodes(attention, resolution),
    }
    if override.get("spec_ref"):
        lock["spec_ref"] = override["spec_ref"]
    return lock


def _validate_artifact_contract(arguments: dict[str, Any], task_id: str) -> None:
    """Binding-level gate: enforce an operator-provided artifact contract."""
    contract_path = _task_dir(arguments, task_id) / _TASK_WORKSPACE_DIR / ".artifact-contract.json"
    if not contract_path.is_file():
        return
    try:
        contract = json.loads(contract_path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise ValueError("artifact contract is unreadable: %s" % exc) from exc
    expected = [str(item) for item in (contract.get("expected_artifacts") or [])]
    allowed = set(str(item) for item in (contract.get("allowed_changed_paths") or []))
    inputs = set(str(item) for item in (contract.get("inputs") or []))
    expected_set = set(expected)
    root = _task_dir(arguments, task_id) / _TASK_WORKSPACE_DIR
    present = set()
    for current, dirnames, filenames in os.walk(root, followlinks=False):
        current_path = Path(current)
        if current_path == root:
            dirnames[:] = [name for name in dirnames if name != _TASK_WORKSPACE_SCRATCH_DIR]
        for name in filenames:
            relative = (current_path / name).relative_to(root).as_posix()
            if relative == ".artifact-contract.json" or relative.startswith("protocol/"):
                continue
            present.add(relative)
    missing = sorted(expected_set - present)
    extra = sorted(present - expected_set - allowed - inputs)
    if missing or extra:
        raise ValueError(
            "artifact contract violation: missing %s; unexpected %s. "
            "Write every expected deliverable at the exact path, remove scratch/renamed/extra files, "
            "and retry submit_task." % (missing, extra)
        )


def _validate_task_deliverables(task_id: str, deliverables: list[Any]) -> list[str]:
    expected_prefix = f"shared/tasks/{task_id}"
    normalized_deliverables: list[str] = []
    for item in deliverables:
        source = str(item or "").strip()
        if not source:
            continue
        try:
            normalized, _is_directory = _normalize_workspace_artifact_path(source)
        except ValueError as exc:
            raise ValueError(f"deliverables must be workspace-relative paths under {expected_prefix}/") from exc
        if not _path_is_under(normalized.rstrip("/"), expected_prefix):
            raise ValueError(f"deliverables must stay under {expected_prefix}/")
        normalized_deliverables.append(normalized)
    return normalized_deliverables


def _task_result_from_meta(task: dict[str, Any]) -> tuple[dict[str, Any], list[str]]:
    deliverables = task.get("deliverables")
    if not isinstance(deliverables, list):
        deliverables = []
    result = {
        "status": str(task.get("result_status") or "").strip(),
        "summary": str(task.get("summary") or "").strip(),
        "deliverables": [str(item) for item in deliverables],
    }
    errors: list[str] = []
    status = result["status"]
    if not status:
        errors.append("missing result status")
    elif status not in ALLOWED_TASK_RESULT_STATUSES:
        errors.append(f"invalid result status: {status}")
    if not result["summary"]:
        errors.append("missing result summary")
    try:
        _validate_task_deliverables(str(task.get("task_id") or ""), result["deliverables"])
    except ValueError as exc:
        errors.append(str(exc))
    return result, errors


def _assignment_updates(task: dict[str, Any]) -> dict[str, Any]:
    updates = {"status": "assigned"}
    for key in ("assigned_to", "source_room_id"):
        if task.get(key):
            updates[key] = task[key]
    return updates


def _assignment_plan_failure(task: dict[str, Any], notification: dict[str, Any]) -> dict[str, Any]:
    return _sync_failure_result({
        "tool": "taskflow", "action": "delegate_task", "task": task,
        "notification": notification,
    }, "delegate_task project")


def _taskflow(arguments: dict[str, Any]) -> dict[str, Any]:
    action = str(arguments.get("action") or "").strip()
    payload = _payload(arguments)
    role = _role(arguments)
    # 1.2.8 kernel mode: taskflow calls the controller gateway instead of
    # writing shared/*/meta.json. Disabled unless explicitly configured, so
    # the file-backed path is byte-for-byte unchanged by default.
    if str(os.getenv("AGENTTEAMS_KERNEL_TASKFORGE", "")).strip().lower() in {"1", "true", "yes", "on"}:
        from mcp.lifecycle import kernel_adapter

        remote = kernel_adapter.taskflow(arguments, action, payload, role)
        if remote is not None:
            return remote
    try:
        if action == "checkpoint_task":
            from task_recovery import Recovery
            checkpoint = payload.get("checkpoint")
            if not isinstance(checkpoint, dict):
                raise ValueError("checkpoint_task requires payload.checkpoint")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            from mcp.common.config import _runtime_team_name
            result = Recovery().checkpoint(task_id, _runtime_team_name(), checkpoint)
            return {"ok": True, "tool": "taskflow", "action": action, "synced": True, **result}
        if action in {"start_task", "advance_task", "complete_task", "accept_task_result"}:
            from .plans import _main_task_action
            return _main_task_action(arguments, payload)
        # the lifecycle write API read-before-read: taskflow has no create action; every
        # action (delegate/ack/submit/cancel/check) belongs to a project.
        # Pull the authoritative meta.json first so a Controller pause /
        # resume / replan is visible before ack/submit/cancel write the
        # project node status back (otherwise the write-back would clobber
        # the Controller's paused status with a stale active).
        pid = _project_id_for_pull(arguments, payload)
        if (
            not pid
            and os.getenv("AGENTTEAMS_CONTROLLER_URL", "").strip()
            and _runtime_role() in {"worker", "remote-member"}
            and _runtime_identity()
            and action in _TASKFLOW_MUTATING_ACTIONS
            and action != "delegate_task"
        ):
            task_id = _first_text(payload.get("taskId"), payload.get("task_id"))
            if task_id:
                # A Worker's first action has no cached task from which to
                # resolve its project. Pull the task before the project so
                # ACK/progress writes do not silently skip the project node.
                task = _load_authoritative_task(arguments, _safe_id(task_id, "taskId"))
                pid = _first_text(task.get("project_id"), task.get("projectId"))
        if pid and not _pull_project(arguments, pid):
            # Same rationale as _projectflow: ack/submit/cancel write the
            # project node status back — proceeding on stale local state
            # could clobber a Controller intervention.
            if action in _TASKFLOW_MUTATING_ACTIONS:
                return _pull_failed_response("taskflow", action)
        if action == "delegate_task":
            if role != "leader":
                raise ValueError("delegate_task requires leader role")
            # protocol guard: with the protocol switch on the decision
            # class is required and must be a known r1..r6 class; the
            # result is persisted on the task meta below. With the switch
            # off the field is ignored (pre- behaviour, byte-for-byte).
            decision_class = _guard_delegate_decision_class(payload)
            main_task_id = str(payload.get("mainTaskId") or payload.get("main_task_id") or "")
            project_id = str(payload.get("projectId") or payload.get("project_id") or "")
            if not main_task_id:
                project_id = _safe_id(project_id, "projectId")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            assigned_to = str(payload.get("assignedTo") or payload.get("assigned_to") or "").strip()
            room_id = str(payload.get("roomId") or payload.get("room_id") or "")
            if not room_id:
                raise ValueError("roomId is required")
            if main_task_id:
                from .plans import _load_main_plan
                project = _load_main_plan(arguments, main_task_id)
                project_id = str(project.get("project_id") or "")
                # The main task is active from plan commit (start_task
                # records assigned at commit time); planned documents are
                # stuck legacy state that start_task retry heals, so the
                # gate mirrors the ack_task precondition exactly.
                if project.get("status") not in {"assigned", "in_progress"}:
                    raise ValueError(
                        "main task is not active (current main status: "
                        + str(project.get("status"))
                        + ")"
                    )
                if not any(n.get("task_id") == task_id for n in project.get("tasks", [])):
                    raise ValueError("task not found in main task plan")
            else:
                project = _read_json(_project_state_path(arguments, project_id))
            if any(node.get("parent_task_id") == task_id for node in project.get("tasks", [])):
                raise ValueError("delegate subtasks instead of their coordinating parent task")
            nodes = project.get("tasks", []) + (project.get("loop", {}).get("tasks", []) if isinstance(project.get("loop"), dict) else [])
            by_id = {node.get("task_id"): node for node in nodes}
            blocked_by = [dep for dep in by_id.get(task_id, {}).get("depends_on", []) if by_id.get(dep, {}).get("status") != "completed"]
            # Loop readiness is iteration-aware; retain its existing dispatch
            # protocol rather than applying the finite-DAG status shortcut.
            if blocked_by and project.get("plan_type") != "loop":
                return {
                    "ok": False, "tool": "taskflow", "action": action,
                    "retryable": False, "blockedBy": blocked_by,
                    "error": "dependencies are not accepted; wait for their completion event before delegating, do not poll",
                }
            _require_dispatch_allowed(project)
            if not assigned_to:
                for item in project.get("tasks", []):
                    if isinstance(item, dict) and item.get("task_id") == task_id:
                        assigned_to = str(item.get("assigned_to") or item.get("assignedTo") or "").strip()
                        break
            _validate_assignment_room(project, room_id)
            # round 11 (#1467): a re-delegation rewrites the whole task
            # record, so the existing copy must come from shared storage, not
            # from the leader's cache (a stale cache would erase a peer's
            # freeze / approval record). A genuinely absent task keeps the
            # creation path; a FAILED pull fails closed.
            existing_task = _load_authoritative_task_optional(arguments, task_id)
            pulled_assignment = existing_task is not None
            if existing_task is None:
                existing_task = _read_json(
                    _task_state_path(arguments, task_id), {"project_id": project_id}
                )
            if existing_task.get("task_id") and existing_task.get("main_task_id", "") != main_task_id:
                raise ValueError("task ID belongs to a different main task")
            existing_project = _first_text(existing_task.get("project_id"), existing_task.get("projectId"))
            if not main_task_id and existing_project and existing_project != project_id:
                raise ValueError("task ID belongs to a different project")
            _validate_task_redelegation(arguments, project, task_id, room_id)
            _require_task_mutable(arguments, existing_task, task_id, action, to_status="assigned")
            assigned_to = str(payload.get("assignedTo") or payload.get("assigned_to") or "").strip()
            if not assigned_to:
                tasks = project.get("tasks", []) if isinstance(project.get("tasks"), list) else []
                loop = project.get("loop") if isinstance(project.get("loop"), dict) else {}
                if isinstance(loop.get("tasks"), list):
                    tasks = tasks + loop["tasks"]
                for item in tasks:
                    if isinstance(item, dict) and item.get("task_id") == task_id:
                        assigned_to = str(item.get("assigned_to") or "").strip()
                        break
            assignment_mxid = _assignee_matrix_id(assigned_to)
            if assigned_to and not assignment_mxid and os.getenv("AGENTTEAMS_MATRIX_URL", "").strip() and os.getenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "").strip():
                raise ValueError(
                    f"cannot resolve assignee {assigned_to!r} to one Matrix identity; "
                    "use a full Matrix user ID or an unambiguous team roster name"
                )

            # Idempotent retry of a fully assigned task: the automatic
            # notification was already delivered (event_id recorded) - return
            # the existing assignment instead of sending a duplicate. The
            # assigned state must still reach shared storage: if the sync
            # fails, return a retryable failure so a later retry finishes it.
            #
            # A re-delegation to a *different* assignee is not a retry:
            # falling through re-prepares the task and sends a fresh
            # notification (with a fresh transaction id) so the new worker
            # actually receives the assignment instead of it being silently
            # deduplicated by the homeserver.
            existing_assignee = str(existing_task.get("assigned_to") or "").strip()
            redelegate = bool(
                assignment_mxid
                and _canonical_assignee(assignment_mxid) != _canonical_assignee(
                    _assignee_matrix_id(existing_assignee) or existing_assignee
                )
            )
            if (
                str(existing_task.get("status") or "") == "assigned"
                and existing_task.get("eventId")
                and not redelegate
            ):
                notification_reused = {
                    "sent": True,
                    "eventId": existing_task["eventId"],
                    "roomId": room_id,
                    "assignee": assignment_mxid,
                    "reused": True,
                }
                # TH-21 follow-up: a same-assignee retry also repairs a
                # missing or stale dispatch mandate (a failed residual write
                # leaves the task assigned without it; a policy move makes
                # it stale). Re-anchor under the current policy without
                # re-notifying or rotating the notifyTxn. An unchanged
                # mandate stays a pure no-op: no task write, no sync.
                mandate_reanchored = _dispatch_reanchor_needed(arguments, existing_task)
                if mandate_reanchored:
                    existing_task["dispatch"] = _build_dispatch_mandate(
                        arguments,
                        task_id=task_id,
                        project_id=project_id,
                        assigned_to=assigned_to or existing_assignee,
                    )
                    if not str(existing_task.get("notifyTxn") or "").strip():
                        # Only a record that never persisted a txn gets one;
                        # an existing txn is never bumped by a repair.
                        existing_task["notifyTxn"] = f"delegate-{task_id}-{uuid.uuid4().hex[:12]}"
                    _write_task(arguments, existing_task)
                existing_task["notification"] = notification_reused
                # A durable receipt already proves delivery. Replaying it must
                # not overwrite an ACK or a cancellation that raced the pull.
                repairing = not main_task_id and "project_assignment_base" in existing_task
                if repairing and not pulled_assignment:
                    raise ValueError("cannot repair a project from a local assignment receipt")
                # A re-anchored mandate is a local write that must reach
                # shared storage even when the assignment itself was already
                # pulled (the repaired residual cannot rely on the old copy).
                synced = (
                    pulled_assignment and not main_task_id and not mandate_reanchored
                ) or _sync_task(arguments, task_id)
                if not synced:
                    return {
                        "ok": False,
                        "tool": "taskflow",
                        "action": action,
                        "task": existing_task,
                        "synced": False,
                        "error": "task is assigned but shared-storage sync failed",
                        "retryable": True,
                        "notification": notification_reused,
                        "notificationNeeded": _notification_needed(
                            "delegate_task",
                            project or {"project_id": project_id},
                            existing_task,
                            summary=f"delegate_task: {task_id} assigned to {assigned_to}",
                        ),
                    }
                if main_task_id:
                    node = next(n for n in project["tasks"] if n["task_id"] == task_id)
                    if node.get("status") == "planned" and not _update_project_task(arguments, project_id, task_id, status="assigned"):
                        return {"ok": False, "retryable": True, "error": "assignment committed; main task plan update needs retry"}
                elif repairing:
                    updates = _assignment_updates(existing_task)
                    base = existing_task["project_assignment_base"]
                    if (
                        not isinstance(base, dict) or base.keys() != updates.keys()
                        or existing_task.get("task_id") != task_id or existing_project != project_id
                        or not existing_task.get("notifyTxn")
                    ):
                        raise ValueError("invalid assignment receipt for project repair")
                    node = by_id.get(task_id, {})
                    if any(node.get(k) != v for k, v in updates.items()):
                        if not _update_project_task(
                            arguments, project_id, task_id,
                            assignment_base=base, assignment_receipt=existing_task, **updates,
                        ):
                            return _assignment_plan_failure(existing_task, notification_reused)
                return {
                    "ok": True,
                    "tool": "taskflow",
                    "action": action,
                    "task": existing_task,
                    "synced": True,
                    "notification": notification_reused,
                    "notificationNeeded": _notification_needed(
                        "delegate_task",
                        project or {"project_id": project_id},
                        existing_task,
                        summary=f"delegate_task: {task_id} assigned to {assigned_to}",
                    ),
                }

            # Transition discipline: an in-flight (in_progress) or submitted
            # task must not be silently reset to prepared — rebuilding the
            # meta here would destroy the recorded progress/submission.
            # (The assigned+eventId retry above already returned; an assigned
            # task without eventId is a broken state and gets re-prepared.)
            _delegate_from = str(existing_task.get("status") or "")
            if _delegate_from in ("in_progress", "submitted"):
                raise ValueError(
                    f"delegate_task: task is '{_delegate_from}'; "
                    f"{_transition_guidance('delegate_task', _delegate_from)}"
                )

            # Atomicity contract: never mark a task assigned until the Worker
            # can actually receive it. Validate room membership first; then
            # prepare (status="prepared", files published); then send the
            # notification with a stable txn id; only commit
            # status="assigned" + eventId after the send succeeded. A send
            # failure returns a retryable error and leaves the task prepared.
            membership = _validate_assignee_membership(room_id, assignment_mxid)
            if not membership.get("ok"):
                return {
                    "ok": False,
                    "tool": "taskflow",
                    "action": action,
                    "task": existing_task,
                    "error": membership.get("error", "room membership validation failed"),
                    "retryable": True,
                    "notificationNeeded": _notification_needed(
                        "delegate_task",
                        project or {"project_id": project_id},
                        existing_task,
                        summary=f"delegate_task: {task_id} blocked before assignment",
                    ),
                }

            task_dir = _task_dir(arguments, task_id)
            task_dir.mkdir(parents=True, exist_ok=True)
            spec = str(payload.get("spec") or "")
            (task_dir / "spec.md").write_text(spec + ("\n" if spec else ""), encoding="utf-8")
            source_room_id = _source_room_id_from_payload(payload) or str(project.get("source_room_id") or "").strip()
            # Transaction id for this logical delegation attempt:
            # a re-delegation (different assignee) is a NEW attempt and
            # rotates the nonce; a retry of the SAME attempt (previous send
            # failed, or succeeded server-side but the client lost the
            # response) REUSES the persisted nonce so the homeserver
            # deduplicates the retry instead of emitting a second
            # assignment event.
            existing_notify_txn = str(existing_task.get("notifyTxn") or "").strip()
            if redelegate or not existing_notify_txn:
                notify_txn = f"delegate-{task_id}-{uuid.uuid4().hex[:12]}"
            else:
                notify_txn = existing_notify_txn
            task = {
                "task_id": task_id,
                "project_id": project_id,
                "room_id": room_id,
                "status": "prepared",
                "spec_path": f"shared/tasks/{task_id}/spec.md",
                "notifyTxn": notify_txn,
            }
            if main_task_id:
                task["main_task_id"] = main_task_id
                if not existing_task.get("task_id") or existing_task.get("task_kind"):
                    task["task_kind"] = "execution"
                task["team_id"] = project["team_id"]
                task["title"] = next(n["title"] for n in project["tasks"] if n["task_id"] == task_id)
            for node in project.get("tasks", []):
                if node.get("task_id") == task_id and node.get("parent_task_id"):
                    task["parent_task_id"] = node["parent_task_id"]
                    break
            if decision_class:
                task["decision_class"] = decision_class
            if assigned_to:
                task["assigned_to"] = assigned_to
            if source_room_id:
                task["source_room_id"] = source_room_id
            # TH-21 mandate quadruple: anchor this dispatch decision to the
            # governance state in effect right now (policy_version), with
            # the basis (which flow made the call), the actor, and the
            # scope. ack_task revalidates the version on the
            # assigned -> in_progress resume, so a governance change after
            # dispatch forces a re-dispatch instead of a silent resume.
            # A re-delegate re-anchors the mandate under the policy that
            # is in effect when the re-dispatch happens.
            task["dispatch"] = _build_dispatch_mandate(
                arguments,
                task_id=task_id,
                project_id=project_id,
                assigned_to=assigned_to,
            )
            if not _delegate_from:
                # Creation is recorded with from="planned" (the project-node
                # view at this moment); prepared -> prepared retries are
                # no-op re-entries and stay out of the history.
                _append_transition_history(
                    task,
                    "planned",
                    "prepared",
                    "delegate_task",
                    _transition_actor(arguments),
                )
            else:
                # Re-delegate (a retry after a send/sync failure, or a repair
                # /re-dispatch of a broken or revision state) must not erase
                # the audit trail already recorded on this task: the fresh
                # meta dict below replaces meta.json, so carry the existing
                # entries over before the write.
                prior_history = existing_task.get("history")
                if isinstance(prior_history, list) and prior_history:
                    task["history"] = list(prior_history)
                if _delegate_from != "prepared":
                    # Only prepared -> prepared retries are silent no-op
                    # re-entries. Any other reachable re-entry changes the
                    # state and is recorded so the trail stays complete: a
                    # re-delegation to a new assignee, or an assigned task
                    # without eventId (the broken-state repair path;
                    # revision and the other terminal states are frozen
                    # upstream by the mutability guard).
                    _append_transition_history(
                        task,
                        _delegate_from,
                        "prepared",
                        "delegate_task",
                        _transition_actor(arguments),
                        note=(
                            "re-delegate: new assignee"
                            if redelegate
                            else "repair: assigned without eventId"
                        ),
                    )
            _write_task(arguments, task)
            # Publish task files to shared storage FIRST so a Worker that
            # receives the notification can read spec.md/meta.json. If the
            # publish fails, keep the task prepared and do NOT send the Matrix
            # notification - a Worker must never receive a reference to files
            # that were not published. A retry re-publishes (idempotent) and
            # only then proceeds to notify.
            synced = _sync_task(arguments, task_id)
            if not synced:
                return {
                    "ok": False,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "synced": False,
                    "error": "failed to publish task files to shared storage",
                    "retryable": True,
                    "notificationNeeded": _notification_needed(
                        "delegate_task",
                        project or {"project_id": project_id},
                        task,
                        summary=f"delegate_task: {task_id} files pending publish",
                    ),
                }

            task_title = str(payload.get("title") or "").strip()
            if not task_title:
                for item in project.get("tasks", []):
                    if isinstance(item, dict) and item.get("task_id") == task_id:
                        task_title = str(item.get("title") or "").strip()
                        break
            has_matrix_env = bool(
                (os.getenv("AGENTTEAMS_MATRIX_URL", "").strip())
                and (os.getenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "").strip())
            )
            notification: dict[str, Any] = {
                "sent": False,
                "error": "notification skipped",
            }
            if assignment_mxid and _role(arguments) == "leader" and has_matrix_env:
                # Ordering contract (#1402/#1431): the dispatch decision
                # refreshes the AUTHORITATIVE pause state one last time
                # immediately before the send. The read at the top of
                # delegate_task predates membership validation, which can
                # span a Controller pause write; re-reading the local file
                # here would only replay the last pull (the maintainer's
                # round-16 repro: the pause was durable in shared storage
                # while the local copy still said active, and the
                # assignment went out anyway). A failed refresh is a
                # suppression too — never send on a state we cannot read.
                # A pause landing concurrently with the send itself does
                # not recall the in-flight Matrix event (already
                # dispatched work may finish under the agreed contract).
                if main_task_id:
                    project = _load_main_plan(arguments, main_task_id)
                    if project.get("status") not in {"assigned", "in_progress"}:
                        raise ValueError(
                            "main task is not active before assignment (current main status: "
                            + str(project.get("status"))
                            + ")"
                        )
                elif not _pull_project(arguments, project_id):
                    raise ValueError(
                        "cannot refresh the authoritative project state before "
                        "dispatch; refusing to send on a stale local copy (retry)"
                    )
                if not main_task_id:
                    project = _read_json(_project_state_path(arguments, project_id))
                _require_dispatch_allowed(project)
                try:
                    notification = _send_delegate_notification(
                        arguments,
                        room_id=room_id,
                        task_id=task_id,
                        title=task_title or task_id,
                        assignee=assignment_mxid,
                        spec=spec,
                        txn=notify_txn,
                    )
                except Exception as exc:
                    notification = {
                        "sent": False,
                        "error": f"automatic notification failed: {exc}",
                    }
            task["notification"] = notification
            if not notification.get("sent"):
                # Retryable failure: the task stays prepared (not assigned),
                # so a retry cannot produce a duplicate assignment.
                return {
                    "ok": False,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "synced": synced,
                    "notification": notification,
                    "retryable": True,
                    "notificationNeeded": _notification_needed(
                        "delegate_task",
                        project or {"project_id": project_id},
                        task,
                        summary=f"delegate_task: {task_id} notification pending",
                    ),
                }

            # Send succeeded - commit the assignment atomically with the
            # recorded event_id, then re-push the assigned state.
            # (prepared -> assigned goes through the transition table.)
            _transition_task(
                arguments,
                task,
                task_id,
                "assigned",
                "delegate_task",
                eventId=notification["eventId"],
            )
            updates = _assignment_updates(task)
            # Remember which fields this assignment can replace. A retry
            # after a failed project write can run in a fresh workspace.
            node = by_id.get(task_id, {})
            # Ad hoc delegations without a plan node have no projection to repair.
            base = {key: node.get(key) for key in updates} if node and not main_task_id else None
            # Automatic dispatch skips assigned nodes. Commit the child first
            # so a failed write leaves a planned node and a reusable notifyTxn.
            # A change of assignee still needs the new plan identity first.
            child_first = bool(
                main_task_id and node.get("status") == "planned"
                and node.get("assigned_to") == task.get("assigned_to")
            )
            synced = not child_first or _sync_task(arguments, task_id)
            plan_synced = synced and _update_project_task(
                arguments, project_id, task_id, assignment_base=base, **updates,
            )
            if not plan_synced and base is not None:
                task["project_assignment_base"] = base
                _write_task(arguments, task)
            if not child_first:
                synced = _sync_task(arguments, task_id)
            if not plan_synced and synced and (main_task_id or base is not None):
                if main_task_id:
                    return {"ok": False, "retryable": True, "error": "assignment committed; main task plan update needs retry", "task": task}
                return _assignment_plan_failure(task, notification)
            if not synced:
                # The assignment was committed locally and the notification
                # was sent, but the assigned state did not reach shared
                # storage. Return a retryable failure instead of reporting
                # success. A retry reuses the receipt or the prepared
                # transaction ID if only the preparation was persisted.
                return {
                    "ok": False,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "synced": False,
                    "error": "task assigned but shared-storage sync failed; retry to complete",
                    "retryable": True,
                    "notification": notification,
                    "notificationNeeded": _notification_needed(
                        "delegate_task",
                        project or {"project_id": project_id},
                        task,
                        summary=f"delegate_task: {task_id} assigned to {assigned_to}",
                    ),
                }
            return {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "synced": True,
                "notification": notification,
                "notificationNeeded": _notification_needed(
                    "delegate_task",
                    project or {"project_id": project_id},
                    task,
                    summary=f"delegate_task: {task_id} assigned to {assigned_to}",
                ),
            }
        if action == "ack_task":
            if role not in {"worker", "remote-member", "leader"}:
                raise ValueError("ack_task requires an execution role")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            local_task = _read_json(_task_state_path(arguments, task_id))
            if local_task:
                _require_task_mutable(arguments, local_task, task_id, action, to_status="in_progress")
            # round 11 (#1467): the authoritative task first — a worker
            # write-back mirrors the WHOLE local directory, so the stale
            # cached copy must never be the write base (fail closed on a
            # failed pull).
            task = _load_authoritative_task(arguments, task_id)
            _require_task_assignee(task)
            pulled = True
            _require_task_mutable(arguments, task, task_id, action, to_status="in_progress")
            inputs = []
            preview_budget = 16384
            project_id = str(task.get("project_id") or "")
            if project_id and project_id != pid and not _pull_project(arguments, project_id):
                return _pull_failed_response("taskflow", action)
            if task.get("main_task_id"):
                from .plans import _load_main_plan
                project = _load_main_plan(arguments, task["main_task_id"])
                if project.get("status") not in {"assigned", "in_progress"}:
                    raise ValueError(
                        "main task is not active (current main status: "
                        + str(project.get("status"))
                        + ")"
                    )
            else:
                project = _read_json(_project_state_path(arguments, project_id)) if project_id else {}
            if project.get("dispatch_mode") == "automatic" and project.get("plan_type") != "loop":
                node = next((n for n in project.get("tasks", []) if n.get("task_id") == task_id), None)
                if node is None:
                    raise ValueError("assigned task is missing from the authoritative plan")
                for dependency in node.get("depends_on", []):
                    dependency = _safe_id(dependency, "dependency")
                    upstream = _load_authoritative_task(arguments, dependency)
                    if (upstream.get("project_id", "") != project_id or upstream.get("main_task_id", "") != task.get("main_task_id", "") or upstream.get("status") != "completed"):
                        raise ValueError(f"prerequisite {dependency} is not an accepted result in this project")
                    directory = _task_dir(arguments, dependency).resolve()
                    previews = []
                    prefix = f"shared/tasks/{dependency}/"
                    for source in dict.fromkeys([upstream.get("result_path") or prefix + "result.md", *upstream.get("deliverables", [])]):
                        if not preview_budget:
                            break
                        if not isinstance(source, str) or not source.startswith(prefix):
                            continue
                        file = (directory / source[len(prefix):]).resolve()
                        if not file.is_relative_to(directory) or not file.is_file():
                            continue
                        limit = min(8192, preview_budget)
                        try:
                            with file.open("rb") as handle:
                                data = handle.read(limit + 1)
                            preview_budget -= min(len(data), limit)
                            if b"\x00" in data:
                                continue
                            text = data[:limit].decode("utf-8", errors="ignore" if len(data) > limit else "strict")
                        except (OSError, UnicodeDecodeError):
                            continue
                        previews.append({"path": source, "text": text, "truncated": len(data) > limit})
                    inputs.append({"taskId": dependency, "directory": str(directory),
                        "readOnly": True, "summary": str(upstream.get("summary") or "")[:1024],
                        "deliverables": upstream.get("deliverables", []), "previews": previews})
            workspace = _task_dir(arguments, task_id) / "workspace"
            if not workspace.resolve().is_relative_to(_task_dir(arguments, task_id).resolve()):
                raise ValueError("task workspace escapes its task directory")
            workspace.mkdir(exist_ok=True)
            scratch = workspace / ".scratch"
            if not scratch.resolve().is_relative_to(workspace.resolve()):
                raise ValueError("task scratch directory escapes its task workspace")
            scratch.mkdir(exist_ok=True)
            if task.get("status") != "submitted":
                # Tightening: ack only makes sense after the assignment
                # (planned/prepared/missing -> structured error, not a
                # silent state jump).
                _ack_from = str(task.get("status") or "")
                if _ack_from not in ("assigned", "in_progress"):
                    _reject_task_transition(
                        _ack_from,
                        "in_progress",
                        "ack_task",
                        (
                            f"illegal_transition: ack_task: task is '{_ack_from}'; "
                            "delegate_task it first"
                        ),
                        arguments=arguments,
                        task_id=task_id,
                    )
                if _ack_from == "assigned":
                    # TH-21: assigned -> in_progress is the resume point;
                    # a re-ack of an already in_progress task stays an
                    # idempotent no-op and skips the revalidation.
                    _revalidate_dispatch_mandate(arguments, task, task_id)
                _transition_task(
                    arguments,
                    task,
                    task_id,
                    "in_progress",
                    "ack_task",
                    acknowledged_by_role=role,
                )
                _update_project_task(arguments, task.get("project_id", ""), task_id, status="in_progress")
            spec_path = _task_dir(arguments, task_id) / "spec.md"
            spec = spec_path.read_text(encoding="utf-8") if spec_path.exists() else ""
            return {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "spec": spec,
                "taskDirectory": str(_task_dir(arguments, task_id).resolve()),
                "outputDirectory": str(workspace.resolve()),
                "scratchDirectory": str(scratch.resolve()),
                "inputs": inputs,
                "executionGuidance": "This ACK pulled your task and accepted prerequisite directories. Complete text previews are supplied below; do not reread those unchanged files. Read local files when a preview is missing or truncated. Keep final outputs under outputDirectory: submit_task synchronizes the whole output directory automatically, and declared deliverables outside it are synchronized as well. Do not repeat those filesync pulls or pushes. Create tests and temporary directories under scratchDirectory; do not invent a global /tmp path. Keep upstream inputs read-only.",
                "pulled": pulled,
                "synced": _sync_task(arguments, task_id, exclude=["spec.md", "base/"]),
            }

        if action == "submit_task":
            if role not in {"worker", "remote-member", "leader"}:
                raise ValueError("submit_task requires an execution role")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            # round 11 (#1467): same invariant as ack/report/review — the
            # whole task directory is mirrored back, so the write must start
            # from the authoritative copy (a stale cache would drop a peer's
            # freeze or approval record). Fail closed on a failed pull.
            task = _load_authoritative_task(arguments, task_id)
            if task.get("task_kind") == "execution" and task.get("task_plan_id"):
                raise ValueError("Use Task submit or agt task submit for this Controller-planned execution.")
            _require_task_assignee(task)
            _require_task_mutable(arguments, task, task_id, action, to_status="submitted")
            # Controller-backed Workers may submit only after a durable ACK.
            # Reject before local/project writes or artifact publication, rather
            # than turning a missing ACK into an opaque storage-sync failure.
            if (
                os.getenv("AGENTTEAMS_CONTROLLER_URL", "").strip()
                and _runtime_role() in {"worker", "remote-member", "leader"}
                and task.get("status") not in {"in_progress", "submitted"}
            ):
                raise ValueError(
                    "submit_task requires a durable acknowledgment: delegate the task first, "
                    "then call ack_task and confirm synced=true before retrying submit_task"
                )
            summary = payload.get("summary")
            if not isinstance(summary, str) or not summary.strip():
                raise ValueError("submit_task requires a non-blank summary")
            status = _validate_task_result_status(payload.get("status"))
            deliverables = payload.get("deliverables") or []
            if not isinstance(deliverables, list):
                raise ValueError("deliverables must be a list")
            deliverables = _validate_task_deliverables(task_id, deliverables)
            _validate_artifact_contract(arguments, task_id)
            # b2: validate the conventional output directory before any
            # write. A refused tree (symbolic link, redirected directory,
            # non-regular entry, over the automatic-sync bounds) leaves the
            # Task untouched so the Worker can fix the directory and resubmit
            # the same candidate; the automatic mirror then runs as part of
            # _sync_task below, after the explicit result/deliverable pushes.
            workspace_files, workspace_error = _task_workspace_plan(arguments, task_id)
            if workspace_error is not None:
                return _workspace_sync_refusal_result(
                    action=action,
                    task=task,
                    error=workspace_error,
                    state_persisted=task.get("status") == "submitted",
                )
            sync_workspace = workspace_files > 0
            # TH-9: the completion report must carry a 3-5 item conclusions
            # array. Normalize before the strict check so whitespace-only
            # items cannot dodge it; the rejection happens before any write
            # (the resubmit path only writes during its backfill/repair).
            if "conclusions" in payload:
                conclusions = _normalize_conclusions(payload["conclusions"])
            else:
                conclusions = None
            if _conclusions_strict_mode() and (
                conclusions is None or len(conclusions) < _MIN_CONCLUSIONS
            ):
                raise ValueError(
                    "submit_task requires 3-5 completion-report conclusions "
                    f"(got {0 if conclusions is None else len(conclusions)}); "
                    "AGENTTEAMS_TASK_CONCLUSIONS_STRICT is on"
                )
            conclusions_warnings: list[str] = []
            if conclusions is None or len(conclusions) < _MIN_CONCLUSIONS:
                conclusions_warnings.append(
                    "completion report should include 3-5 conclusions; "
                    f"got {0 if conclusions is None else len(conclusions)}"
                )
            if conclusions and len(conclusions) > _MAX_CONCLUSIONS:
                conclusions_warnings.append(
                    f"completion report carries {len(conclusions)} conclusions; "
                    "the notification shows the first 5 and points to "
                    f"shared/tasks/{task_id}/meta.json for the rest"
                )
            result_markdown = payload.get("resultMarkdown")
            if "resultMarkdown" in payload and (
                not isinstance(result_markdown, str) or not result_markdown.strip()
            ):
                raise ValueError("resultMarkdown must be a non-empty string")
            report_source, report_file = _task_result_path(arguments, task_id,
                payload["resultPath"] if "resultPath" in payload else task.get("result_path") or None)
            if "resultPath" in payload and result_markdown is None and not report_file.is_file():
                raise ValueError("resultPath report does not exist; write it or supply resultMarkdown")
            submitted_result = {
                "status": status,
                "summary": summary,
                "deliverables": deliverables,
            }
            submitted_digest = _task_result_digest(submitted_result)
            if task.get("status") == "submitted":
                if report_source != (task.get("result_path") or f"shared/tasks/{task_id}/result.md"):
                    raise ValueError("resultPath conflicts with existing submitted report")
                persisted_digest = _first_text(
                    task.get("result_digest"),
                    task.get("resultDigest"),
                )
                if not persisted_digest:
                    persisted_digest = _task_result_digest(_submission_result(task))
                if persisted_digest != submitted_digest:
                    raise ValueError("submit_task conflicts with existing submission")
                if result_markdown is not None:
                    if not report_file.is_file() or report_file.read_text(encoding="utf-8") != result_markdown:
                        raise ValueError("resultMarkdown conflicts with existing submitted report")
                submission_id = _first_text(
                    task.get("submission_id"),
                    task.get("submissionId"),
                )
                if not submission_id:
                    raise ValueError("legacy submitted task has no submission identity and cannot be resubmitted")
                if not task.get("result_digest"):
                    task["result_digest"] = persisted_digest
                    try:
                        _write_task(arguments, task)
                    except OSError as exc:
                        return _persisted_state_failure_result(
                            tool="taskflow",
                            action=action,
                            error=exc,
                            task=task,
                        )
                # Conclusions are digest-excluded, so a retry may repair or
                # reword them without conflicting with the fence: persist
                # the latest provided list, no write when unchanged.
                if conclusions is not None and conclusions != (
                    task.get("conclusions") or []
                ):
                    task["conclusions"] = conclusions
                    try:
                        _write_task(arguments, task)
                    except OSError as exc:
                        return _persisted_state_failure_result(
                            tool="taskflow",
                            action=action,
                            error=exc,
                            task=task,
                        )
                try:
                    project_synced = _update_project_task(
                        arguments,
                        task.get("project_id", ""),
                        task_id,
                        status="submitted",
                    )
                except OSError as exc:
                    return _persisted_state_failure_result(
                        tool="taskflow",
                        action=action,
                        error=exc,
                        task=task,
                    )
                if not project_synced:
                    return _sync_failure_result({
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "reused": True,
                        "publishedArtifacts": [],
                    }, "submit_task project")
                # P0 ordering applies to the resubmit path too: sync
                # first, withhold the notification on a failed sync
                # (computed only on the success path), return the
                # retryable sync-failure result.
                synced = _sync_task(
                    arguments,
                    task_id,
                    exclude=["spec.md", "base/"],
                    result_paths=deliverables,
                    sync_workspace=sync_workspace,
                )
                if not synced:
                    return _sync_failure_result({
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "reused": True,
                        "publishedArtifacts": [],
                    }, "submit_task")
                result = {
                    "ok": True,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "reused": True,
                    "publishedArtifacts": [],
                    "synced": True,
                    "notification": _task_completion_notification(
                        arguments,
                        task,
                        task_id,
                        status,
                        summary,
                    ),
                    "notificationNeeded": _notification_needed(
                        "submit_task",
                        {"project_id": task.get("project_id", "")},
                        task,
                        summary=f"submit_task: {task_id} ({status})",
                    ),
                }
                if sync_workspace:
                    result["workspaceSync"] = {"mode": "auto", "files": workspace_files}
                if conclusions_warnings:
                    result["warnings"] = conclusions_warnings
                if not synced:
                    return _sync_failure_result(result, "submit_task")
                result["notification"] = _task_completion_notification(
                    arguments,
                    task,
                    task_id,
                    status,
                    summary,
                )
                # S2 signal emission (INT-3): SIG-COMPLETE (idempotent path —
                # the deterministic event id makes a resubmit a no-op).
                _emit_signal_event(
                    arguments,
                    "submit_task",
                    task_id=task_id,
                    project_id=str(task.get("project_id") or ""),
                    ref=f"shared/tasks/{task_id}/meta.json",
                    ref_bytes=_safe_read_bytes(_task_state_path(arguments, task_id)),
                    payload={
                        "project_id": str(task.get("project_id") or ""),
                        "task_id": task_id,
                        "result_status": status,
                        "reused": True,
                    },
                    # Submission identity is the committed submission itself
                    # (fingerprint over task meta, incl. submission_id), not
                    # the project's latest revision. Reading the project
                    # audit_seq here made a retry unstable if another
                    # intervention advanced it (and differed from the first
                    # emit, which uses the default 0): two SIG-COMPLETE
                    # objects for one submission. Keep 0 on both paths.
                )
                return result
            # Tightening: submission requires an acknowledged assignment.
            _submit_from = str(task.get("status") or "")
            if _submit_from not in ("assigned", "in_progress"):
                _reject_task_transition(
                    _submit_from,
                    "submitted",
                    "submit_task",
                    (
                        f"illegal_transition: submit_task: task is '{_submit_from}'; "
                        "ack_task it first"
                    ),
                    arguments=arguments,
                    task_id=task_id,
                )
            task_dir = _task_dir(arguments, task_id)
            task_dir.mkdir(parents=True, exist_ok=True)
            submission_id = uuid.uuid4().hex
            submitted_at = _utc_timestamp()
            if task.get("execution") and result_markdown is None and not report_file.is_file():
                # Recovery must survive a stop between submission and the
                # native final reply. Summary-only submissions still need a
                # durable report, uploaded by _sync_task before metadata CAS.
                result_markdown = "\n".join([f"# Task {task_id}", "", f"Result: {status}", "", summary, "",
                    *[f"- {item}" for item in (conclusions or [])], "",
                    *[f"- {item}" for item in deliverables], ""])
            if result_markdown is not None or report_file.is_file():
                result_path_extra = {"result_path": report_source}
            else:
                result_path_extra = {}
                task.pop("result_path", None)
            if conclusions is not None:
                result_path_extra["conclusions"] = conclusions
            # record the submitting actor identity (role:account) so
            # review_task can enforce reviewer != submitted_by, plus its
            # provenance (runtime / payload) so a trusted member
            # literally named 'default' is not read as the legacy
            # sentinel (#1467 round 7). Written only while protocol
            # enforce is on: with the switch off the meta shape is
            # byte-for-byte the pre- one.
            submission_extra = {}
            if _protocol_enforce_enabled():
                submission_extra["submitted_by"] = _transition_actor(arguments)
                submission_extra["submitted_by_source"] = _transition_actor_source(arguments)
            cp = (task.get("execution") or {}).get("checkpoint") or {}
            if cp.get("result"):
                if cp.get("delivery") != "delivered":
                    raise ValueError("deliver the pending progress reply before submitting the Task")
                # A delivered progress turn is not the submitted result.
                # Retire it under the execution CAS before changing status;
                # otherwise startup can mistake it for a delivered final reply.
                from task_recovery import Recovery
                from mcp.common.config import _runtime_team_name
                cp = {key: value for key, value in cp.items() if key not in {"result", "delivery", "reply_txn", "reply_event", "reply_attempt"}}
                cp["version"] += 1
                task["execution"] = Recovery().checkpoint(task_id, _runtime_team_name(), cp)["execution"]
            try:
                if result_markdown is not None:
                    _atomic_write_text(report_file, result_markdown)
                _transition_task(
                    arguments,
                    task,
                    task_id,
                    "submitted",
                    "submit_task",
                    result_status=status,
                    summary=summary,
                    deliverables=deliverables,
                    submitted_by_role=role,
                    submission_id=submission_id,
                    submitted_at=submitted_at,
                    result_digest=submitted_digest,
                    continuation={
                        "status": "pending",
                        "delivery_id": _continuation_delivery_id(
                            _first_text(task.get("project_id"), task.get("projectId")),
                            task_id,
                            submission_id,
                        ),
                    },
                    **submission_extra,
                    **result_path_extra,
                )
            except OSError as exc:
                return _uncommitted_state_failure_result(tool="taskflow", action=action, error=exc)
            try:
                project_synced = _update_project_task(
                    arguments,
                    task.get("project_id", ""),
                    task_id,
                    status="submitted",
                )
            except OSError as exc:
                return _persisted_state_failure_result(
                    tool="taskflow",
                    action=action,
                    error=exc,
                    task=task,
                )
            if not project_synced:
                return _sync_failure_result({
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "publishedArtifacts": [],
                }, "submit_task project")
            published_artifacts = _publish_task_artifacts(
                arguments,
                task,
                task_id,
                deliverables,
                _attachment_parent_event_id(payload, arguments),
            )
            # P0 ordering (PR review 2026-09-05): the completion event is
            # an attention signal, not a receipt. Sync shared storage
            # first so the leader can immediately read result.md /
            # deliverables, and only then notify. A failed sync withholds
            # the notification (it is computed only on the success path)
            # and returns the retryable sync-failure result instead of
            # telling the leader "done" while the artifacts are
            # unreachable. The retry is idempotent (event reuse is keyed
            # by task + status).
            synced = _sync_task(
                arguments,
                task_id,
                exclude=["spec.md", "base/"],
                result_paths=deliverables,
                sync_workspace=sync_workspace,
            )
            result = {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "publishedArtifacts": published_artifacts,
                "synced": synced,
                "notificationNeeded": _notification_needed(
                    "submit_task",
                    {"project_id": task.get("project_id", "")},
                    task,
                    summary=f"submit_task: {task_id} ({status})",
                ),
            }
            if sync_workspace:
                result["workspaceSync"] = {"mode": "auto", "files": workspace_files}
            if conclusions_warnings:
                result["warnings"] = conclusions_warnings
            if not synced:
                return _sync_failure_result(result, "submit_task")
            result["notification"] = _task_completion_notification(
                arguments,
                task,
                task_id,
                status,
                summary,
            )
            # S2 signal emission (INT-3): SIG-COMPLETE after the main write
            # and sync succeeded.
            _emit_signal_event(
                arguments,
                "submit_task",
                task_id=task_id,
                project_id=str(task.get("project_id") or ""),
                ref=f"shared/tasks/{task_id}/meta.json",
                ref_bytes=_safe_read_bytes(_task_state_path(arguments, task_id)),
                payload={
                    "project_id": str(task.get("project_id") or ""),
                    "task_id": task_id,
                    "result_status": status,
                },
            )
            return result

        if action == "report_progress":
            if role not in {"worker", "remote-member", "leader"}:
                raise ValueError(
                    "report_progress requires an execution role"
                )
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            # round 11 (#1467): authoritative task, fail closed — the
            # previous pull ignored its own failure and fell back to the
            # stale local copy.
            task = _load_authoritative_task(arguments, task_id)
            _require_progress_target(arguments, task_id, task)
            note = str(payload.get("note") or "").strip()
            if not note:
                raise ValueError("note is required")
            truncated = len(note) > 200
            if truncated:
                note = note[:200] + "…"

            assignment = _progress_assignment(task)

            def append_progress(current: dict[str, Any]) -> dict[str, Any]:
                status = _require_progress_target(arguments, task_id, current)
                if _progress_assignment(current) != assignment:
                    raise ValueError("task assignment changed while reporting progress")
                _append_transition_history(
                    current, status, status, "progress", _transition_actor(arguments),
                    note, record_noop=True,
                )
                return current["history"][-1]

            try:
                _, entry, _ = _commit_task_guarded(
                    arguments, task_id, append_progress, action=action, metadata_only=True,
                )
            except IllegalTransitionError:
                raise
            except ValueError as exc:
                return {
                    "ok": False, "tool": "taskflow", "action": action,
                    "synced": False, "error": str(exc),
                }

            # A later append can advance the ETag before verification. Match
            # the full entry including seq, and never replay a successful PUT.
            verified, _ = artifact_sync._remote_meta_snapshot(
                arguments, f"shared/tasks/{task_id}/meta.json"
            )
            if verified:
                _write_json(_task_state_path(arguments, task_id), verified)
            history = (verified or {}).get("history")
            synced = isinstance(history, list) and entry in history
            result = {
                "ok": synced,
                "tool": "taskflow",
                "action": action,
                "task": verified or task,
                "synced": synced,
                "truncated": truncated,
            }
            if not synced:
                result["error"] = "progress was not confirmed; check task history before retrying"
            return result

        if action == "request_attention":
            # Human decision channel (#1467 round 3): with the protocol
            # switch on a 'human' caller (trusted runtime role or payload
            # role) may also reach request_attention — it is the channel
            # that closes an approval record. With the switch off the
            # gate is the pre- one, byte for byte.
            attention_roles = {"worker", "leader", "remote-member"}
            if _protocol_enforce_enabled():
                attention_roles.add("human")
            if role not in attention_roles:
                raise ValueError(
                    "request_attention requires worker, leader, or remote-member role"
                )
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            # round 11 (#1467): request_attention appends to the task and
            # mirrors the whole directory back, so an ordinary question on a
            # stale cache would erase a peer's persisted freeze, approval
            # record and decision_status_history. Load the authoritative task
            # first and fail closed when it cannot be retrieved.
            task = _load_authoritative_task(arguments, task_id)
            _require_task_mutable(arguments, task, task_id, action)
            kind = str(payload.get("kind") or "other").strip().lower()
            if kind not in {"approval", "decision", "escalation", "other"}:
                raise ValueError("kind must be one of approval, decision, escalation, other")
            question = str(payload.get("question") or payload.get("reason") or "").strip()
            if not question:
                raise ValueError("question is required")
            # NMH structured envelope (2026-11-18): optional machine-readable
            # Q/A metadata (decision-tree node, sequence position, phase). A
            # bad envelope is rejected before any write; the validated
            # envelope lands on the attention record below. A self-contained
            # NMH caller may nest options / suggested / expires_at inside it,
            # which merge with (and must agree with) the top-level fields.
            raw_nmh = payload.get("nmh")
            if raw_nmh is None:
                nmh_envelope: dict[str, Any] = {}
                nmh_nested: dict[str, Any] = {}
            else:
                nmh_envelope, nmh_nested = _validate_nmh_envelope(raw_nmh)
            # Structured answer payload (#1418/#1394): options is the
            # validation set a human answer must echo, suggested is advisory
            # only (never auto-applied), and the deadline is recorded under
            # the canonical timeoutAt (expiresAt stays a compatibility
            # alias for the #1449/#1434 readers). Every field is optional
            # and written to the record only when provided, so records from
            # older workers keep their original shape.
            raw_options = payload.get("options")
            nested_options = nmh_nested.get("options")
            if raw_options is None and nested_options is not None:
                # A self-contained NMH caller may nest the options in the
                # envelope instead of repeating them at the top level.
                attention_options = list(nested_options)
            else:
                attention_options = (
                    _validate_attention_options(raw_options)
                    if raw_options is not None
                    else []
                )
                if nested_options is not None and nested_options != attention_options:
                    raise ValueError(
                        "nmh.options must match the top-level options when both are provided"
                    )
            seen: set[str] = {str(option["id"]) for option in attention_options}
            suggested_raw = payload.get("suggested")
            if suggested_raw is not None and not isinstance(suggested_raw, str):
                raise ValueError("suggested must be a string")
            suggested = (suggested_raw or "").strip()
            nested_suggested = str(nmh_nested.get("suggested") or "").strip()
            if nested_suggested and suggested and nested_suggested != suggested:
                raise ValueError(
                    "nmh.suggested must match the top-level suggested when both are provided"
                )
            if nested_suggested and not suggested:
                suggested = nested_suggested
            if suggested and suggested not in seen:
                raise ValueError("suggested must be the id of one of the provided options")
            timeout_raw = payload.get("timeoutAt", payload.get("timeout_at"))
            if timeout_raw is not None and not isinstance(timeout_raw, str):
                raise ValueError("timeoutAt must be a string")
            timeout_at = (timeout_raw or "").strip()
            if timeout_at:
                _validate_iso8601(timeout_at, "timeoutAt")
            expires_raw = payload.get("expiresAt", payload.get("expires_at"))
            if expires_raw is not None and not isinstance(expires_raw, str):
                raise ValueError("expiresAt must be a string")
            expires_at = (expires_raw or "").strip()
            if expires_at:
                _validate_iso8601(expires_at, "expiresAt")
            nested_expires = str(nmh_nested.get("expires_at") or "").strip()
            if nested_expires:
                if expires_at and nested_expires != expires_at:
                    raise ValueError(
                        "nmh.expires_at must match expiresAt when both are provided"
                    )
                if not expires_at:
                    expires_at = nested_expires
            if timeout_at and expires_at and timeout_at != expires_at:
                raise ValueError(
                    "timeoutAt and expiresAt must be identical when both are provided"
                )
            # Canonical deadline: timeoutAt wins; a caller that used only
            # the expiresAt alias gets both keys written (same value).
            deadline_at = timeout_at or expires_at
            # S0 resolve provenance (#1394): validated up front so a bad
            # payload never reaches the write path; applied only on the
            # resolved=true close below.
            resolve_via_raw = payload.get("resolvedVia", payload.get("resolved_via"))
            if resolve_via_raw is None:
                resolve_via = "tool"
            elif not isinstance(resolve_via_raw, str):
                raise ValueError("resolvedVia must be a string")
            else:
                resolve_via = resolve_via_raw.strip().lower()
            if resolve_via not in {"tool", "dashboard", "im_reply", "im_command", "api"}:
                raise ValueError(
                    "resolvedVia must be one of tool, dashboard, im_reply, im_command, api"
                )
            resolve_by_raw = payload.get("resolvedBy", payload.get("resolved_by"))
            if resolve_by_raw is not None and not isinstance(resolve_by_raw, str):
                raise ValueError("resolvedBy must be a string")
            resolve_by = (resolve_by_raw or "").strip()[:200]
            resolve_evidence = payload.get("resolveEvidence", payload.get("resolve_evidence"))
            if resolve_evidence is not None and not isinstance(resolve_evidence, dict):
                raise ValueError("resolveEvidence must be an object")
            # Structured human answer (#1515/06 contract parity): an optional
            # resolution text recorded on the closed record, plus the optional
            # nmhLock override the terminal NMH answer may carry.
            resolution_raw = payload.get("resolution")
            if resolution_raw is not None and not isinstance(resolution_raw, str):
                raise ValueError("resolution must be a string")
            resolution = (resolution_raw or "").strip()
            if len(resolution) > 500:
                raise ValueError("resolution must be at most 500 characters")
            nmh_lock_payload = _validate_nmh_lock_payload(
                payload.get("nmhLock", payload.get("nmh_lock"))
            )
            attention = task.get("attention")
            if not isinstance(attention, list):
                attention = []
            # Idempotent per kind while unresolved: re-requesting the same
            # kind before it was resolved reuses the recorded event instead
            # of pinging the room again. An explicit resolved=true closes
            # the open loop early (no new ping) and is sync-first like
            # submit_task: the resolved state must land in shared storage
            # before the caller is told the loop is closed.
            explicit_resolve = bool(payload.get("resolved", False))
            if (
                kind == "decision"
                and _protocol_enforce_enabled()
                and not explicit_resolve
                and not attention_options
            ):
                # W2 decision answerability: a decision is answerable only
                # when the record carries the option set a human answer
                # echoes, so it must arrive at raise time — before any
                # write, notification or event.
                #
                # Pinned contract (#1506; contracts/attention.json
                # decision_options; docs/design/teamharness/
                # attention-decision-options-contract.md): the deployment
                # default is OFF (protocol.enforce defaults to false; the
                # TEAMHARNESS_PROTOCOL_ENFORCE env wins when set). With
                # the switch OFF a decision may be raised without options
                # (pre-W2 behaviour, backward compatible) and is answered
                # in free text. With the switch ON every NEW decision
                # raise must carry options[]. The resolved=true close is
                # exempt in BOTH switch states: it answers the record it
                # closes, and its options (when present) already live on
                # that record. Legacy records (unresolved, no options —
                # raised switch-off or before this guard) are answered in
                # place with free text (Matrix im_reply/im_command, or the
                # Dashboard TH-4 resolution), recorded as resolve
                # provenance; they are never migrated, marked or
                # options-backfilled.
                raise ValueError(
                    "request_attention kind=decision requires options[] "
                    "(a decision without options cannot be answered); "
                    "pass at least one {id,label} entry"
                )
            if explicit_resolve:
                # Target the most recent unresolved same-kind record. If
                # every same-kind record is already resolved, re-affirm the
                # latest one: this is the idempotent retry path after a
                # sync failure on a previous close (the local record is
                # already resolved, so the retry must re-sync rather than
                # raise a new record or ping). A call with no same-kind
                # record at all is rejected — there is no open loop to
                # close, and pre-creating a resolved record would still
                # ping the room, contradicting "close without a new ping".
                target = None
                for existing in reversed(attention):
                    if (
                        isinstance(existing, dict)
                        and str(existing.get("kind") or "") == kind
                        and not existing.get("resolved")
                    ):
                        target = existing
                        break
                if target is None:
                    for existing in reversed(attention):
                        if (
                            isinstance(existing, dict)
                            and str(existing.get("kind") or "") == kind
                            and existing.get("eventId")
                        ):
                            target = existing
                            break
                if target is None:
                    raise ValueError(
                        f"no attention record of kind '{kind}' to resolve; "
                        "call request_attention without resolved to raise one"
                    )
                if (
                    _protocol_enforce_enabled()
                    and _decision_status_of(task) == "frozen"
                    and kind != "approval"
                ):
                    # stall chain: a frozen task is released only
                    # through the approval channel (the resolved
                    # kind=approval record), never by any other answer —
                    # and that close itself needs the trusted human role.
                    raise ProtocolGuardError(
                        "frozen_unfreeze_requires_approval",
                        "task is frozen; only a resolved approval record "
                        "(kind=approval) can unfreeze it, and that close "
                        "requires a trusted human runtime role: enable a "
                        "human integration with AGENTTEAMS_AGENT_ROLE=human "
                        "(or member.role=human in the runtime config); a "
                        "tool caller without a trusted role cannot approve "
                        "or unfreeze",
                    )
                if (
                    _protocol_enforce_enabled()
                    and kind == "approval"
                    and not _approval_authorized(
                        _transition_actor(arguments),
                        resolve_via,
                        resolved_by=resolve_by,
                        resolve_evidence=resolve_evidence,
                    )
                ):
                    # trusted authority (#1467 round 4): closing an
                    # approval record is an authorized human decision,
                    # and the only authority is the trusted runtime role
                    # (operator-set env / runtime config). Every payload
                    # field — role, channel, decider, evidence — is
                    # provenance, never authorization: with no trusted
                    # 'human' role the close is refused, and the task
                    # keeps its current decision_status (a frozen task
                    # stays frozen).
                    raise ProtocolGuardError(
                        "approval_requires_human",
                        "closing an approval record (and unfreezing a "
                        "frozen task) requires a trusted human runtime "
                        "role: enable a human integration with "
                        "AGENTTEAMS_AGENT_ROLE=human (or member.role=human "
                        "in the runtime config); a tool caller without a "
                        "trusted role cannot approve or unfreeze",
                    )
                was_resolved = bool(target.get("resolved"))
                terminal = _nmh_terminal(target.get("nmh"))
                if nmh_lock_payload and not terminal:
                    raise ValueError(
                        "nmhLock is written only by the terminal NMH answer "
                        "(nmh.phase 'lock' or nmh.index equal to nmh.total)"
                    )
                if resolution:
                    raw_target_options = target.get("options")
                    freeform = bool(
                        resolve_evidence
                        and resolve_evidence.get("freeform") is True
                    )
                    if (
                        kind == "decision"
                        and isinstance(raw_target_options, list)
                        and not freeform
                        and resolution
                        not in {
                            str(option.get("id"))
                            for option in raw_target_options
                            if isinstance(option, dict)
                        }
                    ):
                        raise ValueError(
                            "resolution must be the id of one of the record's "
                            "options (or declare resolveEvidence.freeform=true)"
                        )
                target["resolved"] = True
                # S0 resolve provenance (#1394): who closed the loop and
                # how. A human reply in a room is recorded as im_reply with
                # the evidence cited, never conflated with a tool flip.
                # resolvedVia / resolvedBy / resolveEvidence are display
                # provenance only — authority is the server-written marker
                # below (#1467 round 4).
                target["resolvedVia"] = resolve_via
                if resolve_by:
                    target["resolvedBy"] = resolve_by
                if resolve_evidence:
                    target["resolveEvidence"] = resolve_evidence
                target["resolvedAt"] = datetime.datetime.now(datetime.timezone.utc).isoformat()
                if resolution:
                    target["resolution"] = resolution
                if not was_resolved and terminal:
                    # Terminal NMH answer: persist the lock marker on the
                    # task meta (the decomposition reads it; a retry of this
                    # same close never rewrites locked_at).
                    task["nmhLock"] = _build_nmh_lock(
                        attention, resolution, nmh_lock_payload, target["resolvedAt"]
                    )
                if _protocol_enforce_enabled():
                    # The answer arrived: zero the stall counter and
                    # return a stall-driven blocked/frozen sub-state to
                    # open (audited in decision_status_history).
                    resolver = _transition_actor(arguments)
                    if kind == "approval":
                        # trusted authority (#1467 round 4): the
                        # server writes the authority marker itself — the
                        # trusted runtime role (the authorization above
                        # guarantees "human" when reached) plus the
                        # account behind the transition actor. A
                        # payload-supplied resolvedRole / resolvedActor
                        # is never copied: the r1 gate reads this marker,
                        # not the caller's strings. The account is
                        # canonicalized (#1467 round 8): the shared
                        # _canonical_account is the one identity form
                        # used here AND by the r1 self-approval
                        # comparison, so the MXID localpart and the
                        # runtimeName of the same member are the same
                        # identity.
                        trusted_role = _runtime_role()
                        target["resolvedRole"] = trusted_role
                        target["resolvedActor"] = (
                            f"{trusted_role}:{_canonical_account(_account_of(resolver))}"
                        )
                    else:
                        # Non-approval close provenance: the record
                        # carries the closing actor so the loop close is
                        # auditable on the record itself.
                        target["resolvedActor"] = resolver
                    _attention_resolved_status(
                        task,
                        target,
                        actor=resolver,
                        # Frozen is absorbing (#1467 round 5): only the
                        # authorized kind=approval close — the branch
                        # that passed the approval-authority check
                        # above — may leave a frozen task; every other
                        # resolve kind is refused and audited by the
                        # choke point (belt and braces with the
                        # frozen_unfreeze_requires_approval guard).
                        unfreeze_authority="approval" if kind == "approval" else "",
                    )
                _write_task(arguments, task)
                synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
                event_id = str(target.get("eventId") or "") or None
                if not synced:
                    return {
                        "ok": False,
                        "retryable": True,
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "attention": {
                            "kind": kind,
                            "resolved": True,
                            "eventId": event_id,
                        },
                        **({"nmhLock": task["nmhLock"]} if task.get("nmhLock") else {}),
                        "synced": False,
                        "statePersisted": True,
                        "error": (
                            "shared storage sync failed after the attention "
                            f"record of kind '{kind}' was resolved locally; "
                            "the shared meta.json may still show it "
                            "unresolved. Retry request_attention with the "
                            "same payload (idempotent: no new ping is sent)."
                        ),
                    }
                return {
                    "ok": True,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "attention": {
                        "kind": kind,
                        "resolved": True,
                        "eventId": event_id,
                        "notification": {
                            "sent": event_id is not None,
                            "eventId": event_id,
                            "reused": True,
                            "resolved": True,
                        },
                    },
                    **({"nmhLock": task["nmhLock"]} if task.get("nmhLock") else {}),
                    "synced": True,
                }
            # One open loop per kind: an unresolved same-kind record is
            # the loop. An already-notified one (has eventId) is a plain
            # reuse — no new ping. A pending one (created but its first
            # sync failed, so it has no eventId yet) is retried: re-sync
            # and then send/persist exactly one event for it (deterministic
            # transaction id); a retry must never append a second record
            # or send a second event.
            pending = None
            for existing in reversed(attention):
                if (
                    not isinstance(existing, dict)
                    or existing.get("resolved")
                    or str(existing.get("kind") or "") != kind
                ):
                    continue
                if existing.get("eventId"):
                    event_id = str(existing["eventId"])
                    if _protocol_enforce_enabled() and not (existing.get("confirmation_id") and kind != "approval"):
                        # stall chain: an unanswered re-request of the
                        # open loop counts as one more stall; the
                        # decision_status sub-state escalates at the
                        # contracts/attention.json thresholds
                        # (2 -> blocked, 3 -> frozen).
                        existing["stall_count"] = int(existing.get("stall_count") or 0) + 1
                        _attention_stall_escalate(task, existing)
                        _write_task(arguments, task)
                    synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
                    if not synced:
                        return {
                            "ok": False,
                            "retryable": True,
                            "tool": "taskflow",
                            "action": action,
                            "task": task,
                            "attention": {
                                "kind": kind,
                                "reused": True,
                                "notification": {
                                    "sent": True,
                                    "eventId": event_id,
                                    "reused": True,
                                },
                            },
                            "synced": False,
                            "statePersisted": True,
                            "error": (
                                "shared storage sync failed while re-syncing "
                                f"the already-notified attention record of kind "
                                f"'{kind}'; the Matrix event ({event_id}) is not "
                                "re-sent. Retry request_attention (idempotent: "
                                "only the sync is retried)."
                            ),
                        }
                    return {
                        "ok": True,
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "attention": {
                            "kind": kind,
                            "reused": True,
                            "notification": {
                                "sent": True,
                                "eventId": event_id,
                                "reused": True,
                            },
                        },
                        "synced": synced,
                    }
                if pending is None:
                    pending = existing
            if pending is not None:
                record = pending
                if nmh_envelope:
                    record["nmh"] = nmh_envelope
                attempt = int(record.get("attempt") or 1)
                question = str(record.get("question") or question)
                synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
                if not synced:
                    return {
                        "ok": False,
                        "retryable": True,
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "error": (
                            "shared storage sync failed while retrying the pending "
                            f"attention record of kind '{kind}'; the attention "
                            "notification was withheld. The pending record is reused "
                            "on retry (idempotent: no second record, no second "
                            "event)."
                        ),
                    }
            else:
                attempt = sum(
                    1 for item in attention if isinstance(item, dict) and item.get("kind") == kind
                ) + 1
                record: dict[str, Any] = {
                    "kind": kind,
                    "question": question[:500],
                    "attempt": attempt,
                    "requestedAt": datetime.datetime.now(datetime.timezone.utc).isoformat(),
                    # explicit resolved=true never reaches the new-record path
                    # (handled above): a freshly raised record is always open.
                    "resolved": False,
                    "confirmation_id": f"attention:{task_id}:{uuid.uuid4().hex}",
                    "requested_of": _team_human_matrix_ids(),
                }
                # camelCase to match the existing meta.json record fields;
                # each is written only when provided (backward compatible).
                # The deadline is recorded under the canonical timeoutAt;
                # the expiresAt alias is echoed (same value) only when the
                # caller used it, so the #1449/#1434 readers keep working.
                if _protocol_enforce_enabled():
                    # stall chain: a freshly raised loop starts at zero
                    # unanswered re-requests.
                    record["stall_count"] = 0
                if attention_options:
                    record["options"] = attention_options
                if suggested:
                    record["suggested"] = suggested
                if deadline_at:
                    record["timeoutAt"] = deadline_at
                if expires_at:
                    record["expiresAt"] = expires_at
                if nmh_envelope:
                    record["nmh"] = nmh_envelope
                attention.append(record)
                task["attention"] = attention
                _write_task(arguments, task)
                synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
                if not synced:
                    return {
                        "ok": False,
                        "retryable": True,
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "error": (
                            "shared storage sync failed after request_attention; the "
                            "attention notification was withheld. Local attention state "
                            "is recorded — retry request_attention (idempotent)."
                        ),
                    }
            # S2 signal emission (#1394): SIG-ATTENTION, after the raised
            # record is committed to shared storage — the new-record
            # write's sync above, or the pending record's re-sync on a
            # retry; every sync-failure return happens before this line,
            # so the raised event follows the write (the same
            # commit-first policy as SIG-COMPLETE).
            #
            # The event id fingerprints the record's STABLE IDENTITY, not
            # the post-write meta bytes (#1506): the S4a outcome write
            # below (notification_log, and eventId once the send
            # succeeds) rewrites the meta file after this emit, so a
            # same-payload retry of the pending record (no eventId after
            # a failed first send) would hash a different meta state and
            # drop a second SIG-ATTENTION object for the same logical
            # raise. The identity fields are fixed at record creation
            # and never rewritten — the outcome write only wraps the
            # record — so the same pending record re-hashes the same id
            # and _emit_signal_event skips it (one object per raise,
            # consumer dedupe by event_id), while a fresh raise
            # (attempt + 1) hashes a distinct id. Canonical JSON
            # (sorted keys, compact separators, raw unicode) pins the
            # byte form cross-process.
            raise_identity = json.dumps(
                {
                    "kind": str(record.get("kind") or ""),
                    "attempt": attempt,
                    "question": str(record.get("question") or ""),
                    "options": [dict(o) for o in record.get("options") or []],
                    "suggested": str(record.get("suggested") or ""),
                    "timeoutAt": str(record.get("timeoutAt") or ""),
                    "expiresAt": str(record.get("expiresAt") or ""),
                },
                ensure_ascii=False,
                sort_keys=True,
                separators=(",", ":"),
            ).encode("utf-8")
            _emit_signal_event(
                arguments,
                "attention_raised",
                task_id=task_id,
                project_id=str(task.get("project_id") or ""),
                ref=f"shared/tasks/{task_id}/meta.json",
                ref_bytes=raise_identity,
                attempt=attempt,
                payload={
                    "kind": kind,
                    "attempt": attempt,
                    "timeoutAt": str(record.get("timeoutAt") or ""),
                    "status": str(task.get("status") or ""),
                },
            )
            # Every skip path carries an explicit delivery receipt
            # (recipients/gaps, NOTIFICATION_GAP_REASONS vocabulary) so
            # the notification_log entry below is never "sent without a
            # record": a skip is a gap, not a silence.
            room_id = str(task.get("room_id") or "").strip()
            if not room_id:
                notification = {
                    "sent": False,
                    "skipped": True,
                    "error": "task has no room_id",
                    "recipients": [],
                    "gaps": [{"reason": "no_room_id"}],
                }
            else:
                leader = _team_leader_matrix_id()
                if not leader:
                    notification = {
                        "sent": False,
                        "skipped": True,
                        "error": "team leader Matrix ID not found in runtime config",
                        "recipients": [],
                        "gaps": [{"reason": "no_leader_mxid"}],
                    }
                else:
                    membership = _validate_assignee_membership(room_id, leader)
                    if not membership.get("ok"):
                        membership_error = str(
                            membership.get("error") or "room membership check failed"
                        )
                        notification = {
                            "sent": False,
                            "skipped": True,
                            "error": membership_error,
                            "recipients": [],
                            "gaps": [
                                {
                                    "recipient": leader,
                                    "role": "leader",
                                    "reason": "leader_not_in_room",
                                    "error": membership_error[:300],
                                }
                            ],
                        }
                    else:
                        notification = _send_attention_notification(
                            arguments,
                            room_id=room_id,
                            task_id=task_id,
                            kind=kind,
                            question=question,
                            leader=leader,
                            worker=str(task.get("assigned_to") or ""),
                            humans=_team_human_matrix_ids(),
                            attempt=attempt,
                            record=record,
                            nmh=record.get("nmh"),
                        )
                        if notification.get("sent"):
                            record["eventId"] = notification.get("eventId")
            # S4a notification outcome persistence (#1394): one durable
            # entry per logical attempt (one Matrix transaction id).
            # `room_accepted` is Matrix's acceptance of the room event;
            # `channel_accepted` is the per-recipient receipt and stays
            # null unless an adapter reports it — never inferred from room
            # acceptance. `recipients`/`gaps` is the per-recipient
            # delivery receipt from the send result (a gap is not a
            # failure; only room_accepted=false is). A first request
            # appends the entry; a retry of the same pending record
            # (same attempt) re-uses it — the entry's previous physical
            # outcome (including its receipt) is demoted into `retries`
            # and the entry is re-pointed at the new outcome, so the log
            # never grows a second entry per attempt.
            outcome_ts = datetime.datetime.now(datetime.timezone.utc).isoformat()
            log_entries = record.setdefault("notification_log", [])
            folded_entry = None
            for entry in reversed(log_entries):
                if isinstance(entry, dict) and int(entry.get("attempt") or 0) == attempt:
                    folded_entry = entry
                    break
            if folded_entry is not None:
                previous_outcome: dict[str, Any] = {
                    "ts": folded_entry.get("ts"),
                    "room_accepted": bool(folded_entry.get("room_accepted")),
                    "channel_accepted": folded_entry.get("channel_accepted"),
                }
                if "recipients" in folded_entry:
                    previous_outcome["recipients"] = list(folded_entry["recipients"])
                if "gaps" in folded_entry:
                    previous_outcome["gaps"] = list(folded_entry["gaps"])
                if folded_entry.get("error"):
                    previous_outcome["error"] = str(folded_entry["error"])[:300]
                folded_entry.setdefault("retries", []).append(previous_outcome)
                folded_entry["ts"] = outcome_ts
                folded_entry["room_accepted"] = bool(notification.get("sent"))
                folded_entry["channel_accepted"] = notification.get("channel_accepted")
                folded_entry["recipients"] = list(notification.get("recipients") or [])
                folded_entry["gaps"] = list(notification.get("gaps") or [])
                folded_entry.pop("error", None)
                if notification.get("error"):
                    folded_entry["error"] = str(notification["error"])[:300]
            else:
                new_entry: dict[str, Any] = {
                    "attempt": attempt,
                    "ts": outcome_ts,
                    "room_accepted": bool(notification.get("sent")),
                    "channel_accepted": notification.get("channel_accepted"),
                    "recipients": list(notification.get("recipients") or []),
                    "gaps": list(notification.get("gaps") or []),
                    "retries": list(notification.get("retries") or []),
                }
                if notification.get("error"):
                    new_entry["error"] = str(notification["error"])[:300]
                log_entries.append(new_entry)
            _write_task(arguments, task)
            # The outcome write above is local only: push it, so the
            # shared snapshot carries the notification_log and the
            # eventId the send produced. A failed push never rolls the
            # eventId back — a retry takes the reuse path and only
            # re-syncs, never re-sending the Matrix event.
            synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
            if not synced:
                if notification.get("sent"):
                    sync_error = (
                        "shared storage sync failed after the attention "
                        "notification was sent; the outcome and the eventId "
                        "are recorded locally. Retry request_attention "
                        "(idempotent: the recorded Matrix event is not "
                        "re-sent — only the sync is retried)."
                    )
                else:
                    sync_error = (
                        "shared storage sync failed after the attention "
                        "send attempt; the outcome is recorded locally. "
                        "Retry request_attention (idempotent: the pending "
                        "record is reused — no second record, no second "
                        "event)."
                    )
                return {
                    "ok": False,
                    "retryable": True,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "attention": {
                        "kind": kind,
                        "attempt": attempt,
                        "notification": notification,
                    },
                    "synced": False,
                    "statePersisted": True,
                    "error": sync_error,
                }
            return {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "attention": {
                    "kind": kind,
                    "attempt": attempt,
                    "notification": notification,
                },
                "synced": True,
            }

        if action == "review_task":
            return _review_task_action(arguments, payload, role)

        if action == "cancel_task":
            if role != "leader":
                raise ValueError("cancel_task requires leader role")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            # round 9 (#1467): cancel is a cross-actor write like
            # review — the leader's local copy may be a stale cache, and
            # the whole-directory write-back would swallow a
            # decision_status=frozen with the approval records the worker
            # persisted after the cache was pulled. Load the
            # authoritative task (pull first, fail closed on failure).
            task = _load_authoritative_task(arguments, task_id)
            requested_submission_id = _first_text(
                payload.get("submissionId"),
                payload.get("submission_id"),
            )
            persisted_submission_id = _first_text(
                task.get("submission_id"),
                task.get("submissionId"),
            )
            if persisted_submission_id and not requested_submission_id:
                raise ValueError("submissionId is required for the current task submission")
            if requested_submission_id and requested_submission_id != persisted_submission_id:
                raise ValueError("submissionId does not match the current task submission")
            project_id = str(task.get("project_id") or "")
            reason = str(payload.get("reason") or payload.get("cancelReason") or payload.get("cancel_reason") or "").strip()
            if not reason:
                raise ValueError("reason is required")
            replacement_task_id = payload.get("replacementTaskId") or payload.get("replacement_task_id")
            normalized_replacement_task_id = (
                _safe_id(replacement_task_id, "replacementTaskId") if replacement_task_id else ""
            )
            terminal_status = _terminal_task_status(arguments, task, task_id)
            continuation = task.get("continuation") if isinstance(task.get("continuation"), dict) else {}
            cancellation_committed = bool(task.get("cancelled_at")) or continuation.get("status") == "resolved"
            if terminal_status == "cancelled" and cancellation_committed:
                persisted_reason = str(task.get("cancel_reason") or "").strip()
                persisted_replacement_task_id = str(task.get("replacement_task_id") or "").strip()
                if (
                    persisted_reason != reason
                    or persisted_replacement_task_id != normalized_replacement_task_id
                ):
                    raise ValueError("cancel_task conflicts with existing cancellation")
                try:
                    project_synced = _update_project_task(
                        arguments,
                        project_id,
                        task_id,
                        status="cancelled",
                    )
                except OSError as exc:
                    return _persisted_state_failure_result(
                        tool="taskflow",
                        action=action,
                        error=exc,
                        task=task,
                    )
                if not project_synced:
                    return _sync_failure_result({
                        "tool": "taskflow",
                        "action": action,
                        "task": task,
                        "project": _read_json(_project_state_path(arguments, project_id)) if project_id else {},
                        "reused": True,
                    }, "cancel_task project")
                synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
                result = {
                    "ok": True,
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "project": _read_json(_project_state_path(arguments, project_id)) if project_id else {},
                    "reused": True,
                    "synced": synced,
                }
                if not synced:
                    return _sync_failure_result(result, "cancel_task")
                return result
            if terminal_status:
                _reject_task_transition(
                    terminal_status,
                    "cancelled",
                    "cancel_task",
                    (
                        f"cannot cancel terminal task: {terminal_status} "
                        f"(task is in terminal state {terminal_status})"
                    ),
                    arguments=arguments,
                    task_id=task_id,
                )

            _resolve_task_continuation(task, "cancelled")
            if normalized_replacement_task_id:
                replacement_extra = {"replacement_task_id": normalized_replacement_task_id}
            else:
                replacement_extra = {}
                task.pop("replacement_task_id", None)
            try:
                _transition_task(
                    arguments,
                    task,
                    task_id,
                    "cancelled",
                    "cancel_task",
                    note=reason,
                    cancel_reason=reason,
                    cancelled_at=_utc_timestamp(),
                    **replacement_extra,
                )
            except OSError as exc:
                return _uncommitted_state_failure_result(tool="taskflow", action=action, error=exc)

            try:
                project_synced = _update_project_task(
                    arguments,
                    project_id,
                    task_id,
                    status="cancelled",
                )
            except OSError as exc:
                return _persisted_state_failure_result(
                    tool="taskflow",
                    action=action,
                    error=exc,
                    task=task,
                )
            if not project_synced:
                return _sync_failure_result({
                    "tool": "taskflow",
                    "action": action,
                    "task": task,
                    "project": _read_json(_project_state_path(arguments, project_id)) if project_id else {},
                }, "cancel_task project")
            synced = _sync_task(arguments, task_id, exclude=["spec.md", "base/"])
            result = {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "project": _read_json(_project_state_path(arguments, project_id)) if project_id else {},
                "synced": synced,
            }
            if not synced:
                return _sync_failure_result(result, "cancel_task")
            return result

        if action == "check_task":
            if role != "leader":
                raise ValueError("check_task requires leader role")
            task_id = _safe_id(payload.get("taskId") or payload.get("task_id"), "taskId")
            pulled = _pull_task(arguments, task_id)
            task = _load_task(arguments, task_id)
            result, validation_errors = _task_result_from_meta(task)
            effective = task.get("status") == "submitted" and not validation_errors
            reports = {}
            paths = {"spec": _task_dir(arguments, task_id) / "spec.md"}
            try:
                paths["result"] = _task_result_path(arguments, task_id, task.get("result_path") or None)[1]
                if task.get("result_path") and not paths["result"].is_file():
                    validation_errors.append("submitted report is unavailable")
            except ValueError as exc:
                validation_errors.append(str(exc))
            effective = effective and not validation_errors
            for name, path in paths.items():
                if path.is_file() and not path.is_symlink():
                    with path.open(encoding="utf-8", errors="replace") as report:
                        reports[name] = report.read(8193)
            return {
                "ok": True,
                "tool": "taskflow",
                "action": action,
                "task": task,
                "result": result,
                "spec": reports.get("spec", "")[:8192],
                "report": reports.get("result", "")[:8192],
                "contextTruncated": any(len(text) > 8192 for text in reports.values()),
                "validationErrors": validation_errors,
                "effective": effective,
                "pulled": pulled,
            }
    except IllegalTransitionError as exc:
        return {
            "ok": False,
            "tool": "taskflow",
            "action": action,
            "error": "illegal_transition",
            "from": exc.from_status,
            "to": exc.to_status,
            "detail": str(exc),
        }
    except ProtocolGuardError as exc:
        return {
            "ok": False,
            "tool": "taskflow",
            "action": action,
            "error_code": exc.error_code,
            "message": exc.message,
        }
    except ValueError as exc:
        return {"ok": False, "tool": "taskflow", "action": action, "error": str(exc)}

    return {"ok": False, "tool": "taskflow", "action": action, "error": f"unsupported action: {action}"}
