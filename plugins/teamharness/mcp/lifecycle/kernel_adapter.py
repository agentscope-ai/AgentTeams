"""Kernel TaskForge remote adapter for TeamHarness (1.2.8 migration).

When ``AGENTTEAMS_KERNEL_TASKFORGE`` is on, the taskflow/projectflow tools
call the controller gateway (``/api/v1``) instead of reading/writing
``shared/*/meta.json``.  The MCP tool names, actions and payloads stay
unchanged for Agents; this module only maps them to the kernel HTTP surface
and shapes the responses back into the TeamHarness tool-result envelope.

The adapter covers the taskflow actions used by the normal Leader/Worker
loop, the project create/accept/complete/pause/resume actions, and a
degraded ``plan_dag`` / ``ready_nodes`` pair: the kernel task module has no
plan or dependency-graph endpoint, so the DAG structure is validated and
evaluated locally from the plan the agent supplies while per-task state is
reconciled with (and overlaid from) the kernel.  Unsupported actions
(for example ``resolve_project`` and ``mark_requester_report_sent``) fail
with a typed ``unsupported_remote_action`` error rather than silently
falling back to local meta writes.
"""
from __future__ import annotations

import hashlib
import json
import os
import time
import uuid
from typing import Any

from mcp.common import refs
from mcp.common.config import (
    _load_runtime_config,
    _protocol_enforce_enabled,
    _section,
)
from mcp.common.paths import _optional_governance_root
from mcp.lifecycle.policy_effects import policy_fingerprint, policy_warning_marker
from mcp.lifecycle.review import ProtocolGuardError, _guard_delegate_decision_class
from mcp.lifecycle.taskforge_client import (
    KERNEL_TASKS,
    TaskForgeClient,
    TaskForgeConflict,
    TaskForgeError,
    TaskForgeUnavailable,
    task_sub,
)
from mcp.room.matrix import _ensure_matrix_room_members

# Call-time indirection (taskflow.py pattern): the delegate notification
# path lives in room/notify.py; the proxy resolves against the bound
# server copy so test-installed replacements are honoured.
_send_delegate_notification = refs.proxy("_send_delegate_notification")

_WORKER_ROLES = {"worker", "remote-member"}

# U8 : kernel/21 HTTP error codes -> TeamHarness MCP error vocabulary
# (contracts/error-codes.json). Codes without a counterpart stay verbatim so
# callers still see a stable machine code.
_TH_ERROR_CODE_MAP = {
    "invalid_transition": "illegal_transition",
    "terminal_state_immutable": "terminal_state_immutable",
    "review_not_passed": "review_not_passed",
    "self_review_forbidden": "self_review_forbidden",
    "approval_required": "approval_required",
    "frozen_unfreeze_requires_approval": "frozen_unfreeze_requires_approval",
    "submission_identity_required": "submission_identity_required",
    "submission_identity_mismatch": "submission_identity_mismatch",
    "submission_conflict": "submission_conflict",
    "cancellation_conflict": "cancellation_conflict",
    "result_digest_mismatch": "result_digest_mismatch",
    "result_status_mismatch": "result_status_mismatch",
    "cancel_reason_required": "cancel_reason_required",
    "attention_kind_invalid": "attention_kind_invalid",
    "unknown_decision_class": "unknown_decision_class",
}


def _translate_error_code(code: str, tool: str) -> str:
    """Map a kernel error code to the TeamHarness MCP vocabulary (U8)."""
    if not code:
        return code
    if code == "not_found":
        return "project_not_found" if tool == "projectflow" else "task_not_found"
    if code == "already_exists":
        return "project_already_exists" if tool == "projectflow" else "task_already_exists"
    return _TH_ERROR_CODE_MAP.get(code, code)

ENV_FLAG = "AGENTTEAMS_KERNEL_TASKFORGE"
ENV_BASE = "AGENTTEAMS_CONTROLLER_URL"
ENV_TOKEN = "AGENTTEAMS_AUTH_TOKEN"
ENV_TOKEN_FILE = "AGENTTEAMS_AUTH_TOKEN_FILE"

_TRUE = {"1", "true", "yes", "on"}
TASK_LIST_PAGE_LIMIT = 200


def flag_enabled() -> bool:
    """True when the kernel integration flag is on, even if config is incomplete."""
    return str(os.getenv(ENV_FLAG, "")).strip().lower() in _TRUE


def configuration_error() -> str:
    """Describe an enabled-but-incomplete kernel configuration, or return ''."""
    if not flag_enabled():
        return ""
    if not str(os.getenv(ENV_BASE, "")).strip():
        return f"{ENV_FLAG} is set but {ENV_BASE} is missing"
    if not _token():
        path = str(os.getenv(ENV_TOKEN_FILE, "")).strip()
        if path:
            return f"{ENV_FLAG} is set but {ENV_TOKEN_FILE} ({path}) is unreadable or empty"
        return f"{ENV_FLAG} is set but neither {ENV_TOKEN} nor {ENV_TOKEN_FILE} supplies a token"
    return ""


def enabled() -> bool:
    """True only when the remote flag, controller URL and a token are set."""
    return flag_enabled() and not configuration_error()


def _token() -> str:
    token = str(os.getenv(ENV_TOKEN, "")).strip()
    if token:
        return token
    path = str(os.getenv(ENV_TOKEN_FILE, "")).strip()
    if path:
        try:
            return open(path, encoding="utf-8").read().strip()
        except OSError:
            return ""
    return ""


def _client() -> TaskForgeClient:
    base = str(os.getenv(ENV_BASE, "")).strip().rstrip("/")
    token = _token()
    if not base or not token:
        raise TaskForgeUnavailable("kernel adapter is not configured")
    return TaskForgeClient(base, token, timeout=15.0)


def _create_task(client: TaskForgeClient, body: dict[str, Any]) -> dict[str, Any]:
    """Create one agent-authored task through the kernel adapter's own lane.

    The adapter must not POST /api/v1/tasks: on R1 stacks that path is the
    task/v1 protocol CreateTask handler, which verifies Matrix provenance,
    re-derives the task id and returns a receipt envelope. Kernel planning
    creates are agent-authored service rows with leader-chosen ids and are
    served by the controller's dedicated kernel create lane. The caller
    still keeps its GET-before-create convergence; the stable Idempotency-Key
    closes the lost-response window for the same task id without changing
    body semantics. Hashing the id keeps the key bounded and independent of
    body field order.
    """
    task_id = str(body.get("id") or "").strip()
    if not task_id:
        raise ValueError("kernel task create requires an explicit id")
    digest = hashlib.sha256(task_id.encode("utf-8")).hexdigest()
    return client.post(
        KERNEL_TASKS,
        body,
        idempotency_key=f"kernel-create:{digest}",
    )


def _identity() -> str:
    return str(os.getenv("AGENTTEAMS_WORKER_NAME", "")).strip() or "agent"


def _explicit_identity() -> str:
    """Configured worker identity, or '' when unset.

    The file-backed ack guard only cross-checks the assignee against the
    runtime identity when a trusted identity actually exists (taskflow.py
    _require_task_assignee); mirror that leniency so unconfigured dev
    setups are not rejected.
    """
    return str(os.getenv("AGENTTEAMS_WORKER_NAME", "")).strip()


def _room(arguments: dict[str, Any], payload: dict[str, Any]) -> str:
    return str(arguments.get("roomId") or payload.get("roomId") or payload.get("room_id") or "").strip()


def _residual_doc(row: dict[str, Any]) -> dict[str, Any]:
    """Decode a task row's opaque residual meta document (metadata_json)."""
    raw = row.get("metadata_json") if isinstance(row, dict) else None
    if isinstance(raw, dict):
        return dict(raw)
    if isinstance(raw, (bytes, str)) and raw:
        try:
            decoded = json.loads(raw)
        except (TypeError, ValueError):
            decoded = None
        if isinstance(decoded, dict):
            return dict(decoded)
    return {}


def _mandate_workspace(arguments: dict[str, Any]) -> Any:
    """Governance root of the current harness workspace (None when unresolved).

    A per-agent harness root is resolved to the runtime's governance
    directory (QwenPaw's agent workspace, DSH/Pi's ``TEAMHARNESS_WORKSPACE``)
    so the fingerprint hashes the files the runtime actually reads; legacy
    calls passing ``workspaceDir`` keep pointing at that directory when the
    controller did not pin the harness root.
    """
    try:
        return _optional_governance_root(arguments)
    except (OSError, ValueError):
        return None


def _mandate_account() -> str:
    """Trusted runtime member identity, mirroring server._runtime_identity.

    The kernel adapter runs outside ``mcp/server.py`` (and its tests import it
    without binding the server refs), so it reads the same operator-set
    runtime data directly: AGENTTEAMS_WORKER_NAME, then the runtime config
    member block. A payload ``account_id`` is only a provenance fallback.
    """
    identity = os.getenv("AGENTTEAMS_WORKER_NAME", "").strip()
    if identity:
        return identity
    try:
        member = _section(_load_runtime_config(), "member")
    except Exception:
        member = {}
    identity = (
        str(member.get("name") or "").strip()
        or str(member.get("runtimeName") or member.get("runtime_name") or "").strip()
    )
    if identity:
        return identity
    matrix = str(member.get("matrixUserId") or member.get("matrix_user_id") or "").strip()
    if matrix.startswith("@") and ":" in matrix:
        return matrix[1:].partition(":")[0]
    return ""


def _dispatch_mandate(
    arguments: dict[str, Any],
    *,
    role: str,
    task_id: str,
    project_id: str,
    assigned_to: str,
) -> dict[str, Any]:
    """TH-21 mandate quadruple for the kernel dispatch path.

    The governance fingerprint is a plugin-workspace concept the service
    cannot compute, so the plugin stamps it into the task's residual meta
    document at dispatch; ack_task revalidates it against the current
    workspace. No workspace (or no governance files) records version 0, the
    pre-fence baseline that is never rejected; a pinned harness workspace
    with no governance files at its governance root also records a
    ``policy_warning`` audit marker (fail-open kept).
    """
    root = _mandate_workspace(arguments)
    account = _mandate_account()
    if not account:
        account = str(arguments.get("account_id") or "default").strip() or "default"
    version = policy_fingerprint(root) if root is not None else 0
    mandate = {
        "policy_version": version,
        "basis": "taskflow.delegate_task",
        "actor": f"{role or 'unknown'}:{account}",
        "scope": {
            "task_id": task_id,
            "project_id": project_id,
            "assigned_to": assigned_to or "",
        },
    }
    warning = policy_warning_marker(root, version)
    if warning:
        mandate["policy_warning"] = warning
    return mandate


def _dispatch_mandate_error(
    arguments: dict[str, Any], task: dict[str, Any], task_id: str
) -> dict[str, Any] | None:
    """Reject a resume when governance moved since dispatch (TH-21 parity).

    Mirrors taskflow._revalidate_dispatch_mandate: only a recorded
    ``dispatch.policy_version`` > 0 is enforced; records without a mandate or
    with the version-0 baseline keep the legacy behavior. Returns a typed
    policy_changed envelope, or None when the resume is covered.
    """
    dispatch = _residual_doc(task).get("dispatch")
    if not isinstance(dispatch, dict):
        return None
    try:
        recorded = int(dispatch.get("policy_version") or 0)
    except (TypeError, ValueError):
        recorded = 0
    if recorded <= 0:
        return None
    root = _mandate_workspace(arguments)
    if root is None:
        return _error(
            "taskflow", "ack_task",
            f"policy_changed: cannot verify the dispatch mandate because "
            f"workspaceDir is unavailable (recorded policy_version {recorded}); "
            f"ack from the task workspace, or re-delegate {task_id} "
            f"(delegate_task) to the same assignee to re-anchor under the "
            f"current policy, or reassign to a new assignee, or cancel+redelegate",
            code="policy_changed", status=409,
        )
    current = policy_fingerprint(root)
    if current != recorded:
        return _error(
            "taskflow", "ack_task",
            f"policy_changed: the governance policy moved since dispatch "
            f"(recorded policy_version {recorded}, current {current}); "
            f"re-delegate {task_id} (delegate_task) to the same assignee to "
            f"re-anchor under the current policy, or reassign to a new "
            f"assignee, or cancel+redelegate",
            code="policy_changed", status=409,
        )
    return None


def _dispatch_reanchor_needed(arguments: dict[str, Any], task: dict[str, Any]) -> bool:
    """TH-21 follow-up: is the recorded dispatch mandate absent or stale?

    A missing residual dispatch is always re-anchored (a failed residual
    write or a pre-fence record must not be stranded; without a workspace
    the established version-0 baseline is recorded). When a mandate is
    already present but the workspace cannot be resolved, never downgrade
    it: keep the recorded version and its ack enforcement untouched.
    """
    dispatch = _residual_doc(task).get("dispatch")
    if not isinstance(dispatch, dict):
        return True
    root = _mandate_workspace(arguments)
    if root is None:
        return False
    try:
        recorded = int(dispatch.get("policy_version") or 0)
    except (TypeError, ValueError):
        recorded = 0
    return recorded != policy_fingerprint(root)


# TH-21 follow-up: the residual dispatch-mandate commit is retried on
# transient failures; a still-failing write surfaces as a typed error so
# delegate never returns OK without the residual.  A CAS conflict is not
# transient (the row moved) and is surfaced immediately.
_META_COMMIT_ATTEMPTS = 3
_META_COMMIT_DELAY_SECONDS = 0.05


class DispatchMandateNotRecorded(TaskForgeError):
    """The task was assigned but its residual dispatch mandate was not
    committed. Callers must not report success; a same-assignee delegate
    retry re-anchors the residual (without re-notifying)."""


def _meta_put_is_transient(exc: BaseException) -> bool:
    if isinstance(exc, TaskForgeUnavailable):
        return True
    if isinstance(exc, TaskForgeConflict):
        return False
    if isinstance(exc, TaskForgeError):
        return exc.status is None or exc.status >= 500
    return isinstance(exc, OSError)


def _commit_task_meta(
    client: TaskForgeClient, task_id: str, doc: dict[str, Any], version: str
) -> None:
    """Commit the residual under the row version, retrying transient errors.

    ``If-Match`` is kept across attempts.  When an earlier attempt failed
    transiently, a later 409 may mean the commit landed before its
    response was lost; in that case the row is re-read and an already
    matching mandate is accepted as success (idempotent repair).  Every
    other non-success surfaces; exhausting the retries raises the typed
    :class:`DispatchMandateNotRecorded`.
    """
    last: BaseException | None = None
    for attempt in range(_META_COMMIT_ATTEMPTS):
        try:
            client.put(f"/api/v1/tasks/{task_id}/meta", doc, if_match=version or None)
            return
        except TaskForgeConflict:
            if last is not None:
                try:
                    current = _get_task(client, task_id)
                except TaskForgeError:
                    current = None
                if (
                    isinstance(current, dict)
                    and _residual_doc(current).get("dispatch") == doc.get("dispatch")
                ):
                    return
            raise
        except (TaskForgeError, OSError) as exc:
            if not _meta_put_is_transient(exc):
                raise
            last = exc
        if attempt + 1 < _META_COMMIT_ATTEMPTS and _META_COMMIT_DELAY_SECONDS > 0:
            time.sleep(_META_COMMIT_DELAY_SECONDS * (attempt + 1))
    status = last.status if isinstance(last, TaskForgeError) else None
    raise DispatchMandateNotRecorded(
        "dispatch_mandate_not_recorded: the task was assigned but its dispatch "
        f"mandate could not be recorded after {_META_COMMIT_ATTEMPTS} attempts "
        f"({last}); retry delegate_task to the same assignee to re-anchor the "
        "residual (no duplicate notification)",
        status=status,
        code="dispatch_mandate_not_recorded",
    )


def _task_view(task: dict[str, Any], room_id: str = "") -> dict[str, Any]:
    """Shape a kernel task into the TeamHarness task-meta vocabulary."""
    view: dict[str, Any] = {
        "task_id": task.get("id") or task.get("task_id") or "",
        # project_uid is the canonical service identity (26-char ULID);
        # project_key (when present) is the readable owner-scoped key. The
        # legacy project_id field stays populated for existing consumers, but
        # new code should address the project by project_uid (or by
        # project_key for shared/projects/<key> paths).
        "project_uid": task.get("project_uid") or task.get("project_id") or "",
        "project_key": task.get("project_key") or "",
        "project_id": task.get("project_uid") or task.get("project_id") or "",
        "parent_task_id": task.get("parent_task_id") or "",
        "status": task.get("status") or "",
        "title": task.get("title") or "",
        "description": task.get("description") or "",
        "priority": task.get("priority") or 0,
        "assigned_to": task.get("assignee_id") or "",
        "assignedTo": task.get("assignee_id") or "",
        "assigned_by": task.get("creator_id") or "",
        "submission_id": task.get("submission_id") or "",
        "result_status": task.get("result_status") or "",
        "result_digest": task.get("result_digest") or "",
        "decision_class": task.get("decision_class") or "",
        "decision_status": task.get("decision_status") or "open",
        "room_id": room_id,
    }
    result = task.get("result")
    if isinstance(result, dict):
        view["result"] = result
    dispatch = _residual_doc(task).get("dispatch")
    if isinstance(dispatch, dict):
        view["dispatch"] = dispatch
    return view


def _error(tool: str, action: str, message: str, *, code: str = "invalid_request", status: int | None = None) -> dict[str, Any]:
    err: dict[str, Any] = {"ok": False, "tool": tool, "action": action, "error": message, "code": code}
    if status is not None:
        err["status"] = status
    return err


def _call(tool: str, action: str, fn: Any) -> dict[str, Any] | None:
    try:
        return fn()
    except TaskForgeUnavailable as exc:
        return _error(tool, action, str(exc), code="taskforge_unavailable")
    except TaskForgeConflict as exc:
        return _error(tool, action, str(exc), code=_translate_error_code(exc.code or "conflict_version", tool), status=409)
    except TaskForgeError as exc:
        return _error(tool, action, str(exc), code=_translate_error_code(getattr(exc, "code", None) or "taskforge_error", tool), status=exc.status)
    except (OSError, ValueError) as exc:
        return _error(tool, action, str(exc), code="invalid_request")


def _get_task(client: TaskForgeClient, task_id: str) -> dict[str, Any]:
    return client.get(f"/api/v1/tasks/{task_id}")


def _list_tasks(
    client: Any,
    *,
    project_id: str,
    parent_task_id: str = "",
) -> list[dict[str, Any]]:
    """Read one complete project task view, following service pages.

    The service list defaults to 50 rows and caps an individual page at 200.
    All-useful deployments return ``has_more`` (and may omit ``next_offset``);
    the current kernel cutover returns ``next_offset``.  Send an explicit
    ``offset=0`` so services that only page when ``offset`` is present still
    use their bounded probe path.  If a deployment signals no pagination and
    returns a full 200-row page, refuse the partial view instead of building
    a DAG, ready set, or dispatch choice from truncated data.
    """
    tasks: list[dict[str, Any]] = []
    offset = 0
    while True:
        query: dict[str, str] = {
            "project_uid": project_id,
            "limit": str(TASK_LIST_PAGE_LIMIT),
            "offset": str(offset),
        }
        if parent_task_id:
            query["parent_task_id"] = parent_task_id
        listed = client.get("/api/v1/tasks", query)
        page = listed.get("tasks") if isinstance(listed, dict) else None
        if not isinstance(page, list):
            page = []
        tasks.extend(task for task in page if isinstance(task, dict))
        next_offset = listed.get("next_offset") if isinstance(listed, dict) else None
        if isinstance(next_offset, int) and next_offset > offset:
            offset = next_offset
            continue
        has_more = listed.get("has_more") if isinstance(listed, dict) else None
        if has_more is True:
            # All-useful services report the conservative raw-page flag; use
            # the page size, not the possibly ACL-filtered visible count.
            offset += TASK_LIST_PAGE_LIMIT
            continue
        if has_more is None and len(page) == TASK_LIST_PAGE_LIMIT:
            raise TaskForgeError(
                "task list was truncated at "
                f"{TASK_LIST_PAGE_LIMIT} rows and the service did not return next_offset or has_more",
                code="task_list_truncated",
            )
        return tasks


def _taskflow_check(arguments: dict[str, Any], payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "check_task", "taskId is required")
    client = _client()
    task = _get_task(client, task_id)
    view = _task_view(task, room)
    try:
        review = client.get(f"/api/v1/tasks/{task_id}/reviews")
        if isinstance(review.get("review"), dict):
            view["review"] = review["review"]
    except TaskForgeError:
        pass
    try:
        attention = client.get(f"/api/v1/tasks/{task_id}/attention")
        if isinstance(attention.get("attention"), list):
            view["attention"] = attention["attention"]
    except TaskForgeError:
        pass
    return {"ok": True, "tool": "taskflow", "action": "check_task", "task": view, "remote": True}


def _delegation_residual(
    arguments: dict[str, Any],
    payload: dict[str, Any],
    *,
    role: str,
    task_id: str,
    project_id: str,
    assigned: str,
    residual: dict[str, Any],
    txn: str,
) -> dict[str, Any]:
    """Build the full residual document (REPLACE semantics: existing keys
    are carried, the coordination contract and dispatch mandate are set)."""
    doc = dict(residual)
    doc.update({
        "task_id": task_id,
        "project_id": project_id,
        "assigned_to": assigned,
        "status": "assigned",
        "notifyTxn": txn,
        "dispatch": _dispatch_mandate(
            arguments,
            role=role,
            task_id=task_id,
            project_id=project_id,
            assigned_to=assigned,
        ),
    })
    main_task_id = str(payload.get("mainTaskId") or payload.get("main_task_id") or "").strip()
    if main_task_id:
        doc["main_task_id"] = main_task_id
    return doc


def _delegate_coordination(
    client: TaskForgeClient,
    payload: dict[str, Any],
    arguments: dict[str, Any],
    role: str,
    *,
    task_id: str,
    project_id: str,
    assigned: str,
    room: str,
    row: dict[str, Any],
    previous_assignee: str,
) -> dict[str, Any]:
    """Materialize the delegate coordination contract on the service
    row (DEF-COORD-503 face 3), file-mode contract parity:

    1. notifyTxn - reused from the row residual when the assignee did
       not change (same-attempt retry, deduplicated server-side),
       minted fresh on redelegate (a genuinely new attempt).
    2. PUT /tasks/{id}/meta - commit the protocol residual (task_id,
       project_id, assigned_to, status, notifyTxn plus any pre-existing
       residual keys) under the row's version; the controller's
       coordination admission reads this row. REPLACE semantics: the
       whole residual is carried, so nothing pre-existing is lost.
       TH-21: the residual also carries the dispatch mandate
       (policy_version/basis/actor/scope), which ack_task revalidates.
       The commit retries transient failures and raises the typed
       DispatchMandateNotRecorded when the residual still cannot be
       recorded, so delegate never reports OK without it.
    3. Room membership - the assignee is invited into the task room
       before any notification (F5 root fix).
    4. Notification - the file-mode delegate notification path
       (coordination-API delivery when the endpoint resolves, Matrix
       direct send with the same txid otherwise); failures surface in
       the tool result envelope instead of aborting the assignment.
    """
    residual = _residual_doc(row)
    previous_txn = str(residual.get("notifyTxn") or "").strip()
    redelegate = bool(previous_assignee) and previous_assignee != assigned
    if not previous_txn or redelegate:
        previous_txn = f"delegate-{task_id}-{uuid.uuid4().hex[:12]}"
    doc = _delegation_residual(
        arguments, payload, role=role, task_id=task_id, project_id=project_id,
        assigned=assigned, residual=residual, txn=previous_txn,
    )
    version = str(row.get("version") or "").strip()
    _commit_task_meta(client, task_id, doc, version)
    # Reflect the committed residual in the caller's task view without an
    # extra GET (the meta commit is the last write before the response).
    row["metadata_json"] = doc
    if room and assigned:
        try:
            _ensure_matrix_room_members(room, [assigned])
        except Exception:
            # Membership failure must not block the assignment itself;
            # the notification attempt below still reaches the room.
            pass
    spec = str(payload.get("spec") or payload.get("description") or "")
    title = str(payload.get("title") or task_id)
    try:
        notification = _send_delegate_notification(
            payload,
            room_id=room,
            task_id=task_id,
            title=title,
            assignee=assigned,
            spec=spec,
            txn=previous_txn,
        )
    except Exception as exc:
        notification = {"sent": False, "error": f"automatic notification failed: {exc}"}
    if not isinstance(notification, dict):
        notification = {"sent": False, "error": "notification result malformed"}
    return notification


def _reanchor_dispatch_mandate(
    client: TaskForgeClient,
    payload: dict[str, Any],
    arguments: dict[str, Any],
    role: str,
    *,
    task_id: str,
    project_id: str,
    assigned: str,
    row: dict[str, Any],
) -> dict[str, Any]:
    """Rewrite the residual with a mandate anchored under the current policy.

    Same-assignee repair path: keeps the existing notifyTxn (minting one
    only when the record has none), never re-notifies, and commits through
    the same retrying meta write as a fresh dispatch. Returns the committed
    residual; the caller's row is refreshed in place.
    """
    residual = _residual_doc(row)
    txn = str(residual.get("notifyTxn") or "").strip()
    if not txn:
        txn = f"delegate-{task_id}-{uuid.uuid4().hex[:12]}"
    doc = _delegation_residual(
        arguments, payload, role=role, task_id=task_id, project_id=project_id,
        assigned=assigned, residual=residual, txn=txn,
    )
    version = str(row.get("version") or "").strip()
    _commit_task_meta(client, task_id, doc, version)
    row["metadata_json"] = doc
    return doc


def _delegate_coordination_checked(
    client: TaskForgeClient,
    payload: dict[str, Any],
    arguments: dict[str, Any],
    role: str,
    **kwargs: Any,
) -> tuple[dict[str, Any] | None, dict[str, Any] | None]:
    """Run ``_delegate_coordination`` and convert a failed residual commit
    into a typed tool error (delegate must never report OK without it)."""
    try:
        return _delegate_coordination(client, payload, arguments, role, **kwargs), None
    except DispatchMandateNotRecorded as exc:
        return None, _error(
            "taskflow", "delegate_task", str(exc),
            code="dispatch_mandate_not_recorded", status=exc.status,
        )


def _loop_pause_sources(loop: dict[str, Any]) -> list[str]:
    """Normalize a service loop row's pause sources (toLoopView shape)."""
    sources: list[str] = []
    for raw in loop.get("pause_sources") or []:
        source = str(raw).strip().lower()
        if source and source not in sources:
            sources.append(source)
    return sources


def _loop_is_paused(loop: dict[str, Any]) -> bool:
    """True when a service loop row carries an effective pause."""
    if _loop_pause_sources(loop):
        return True
    return str(loop.get("status") or "").strip().lower() == "paused"


def _delegate_loop_veto(
    client: TaskForgeClient,
    project_id: str,
    payload: dict[str, Any],
    task: dict[str, Any] | None = None,
) -> dict[str, Any] | None:
    """Return the loop_paused error when a paused project loop vetoes dispatch.

    #1402 parity for the kernel/cutover path: the file-backed delegate
    gate reads ``loop.pause_sources`` from the project meta, so a loop
    pause blocks new dispatch even while the project itself is active,
    and it applies to every task of that project (taskflow.py
    delegate_task ``_loop_pause_state``; #1634/doc 23: an effective pause
    starts no new task, downstream release or loop iteration).  On the
    kernel contract the authoritative loop state is the service ``loops``
    row, so list the project's loops (``GET /api/v1/loops
    ?project_uid=``, handler_feed.go listLoops) and reject when any of
    them is paused -- the same project-wide scope as file mode.

    The payload may additionally name its loop (``loopId``/``loop_id``):
    that row is included when the project list does not carry it yet
    (eventual consistency), resolved by id OR name like the service
    ``GetLoop`` route.  A loop of another project is never considered.

    A resolution problem (unreadable list, 404 on the explicit id)
    degrades to the pre-existing project-status gate -- a loop read
    failure must not fail delegation, mirroring the file-mode gate
    reading from the merged meta snapshot.

    ``task`` (when given) is the readable task view: it carries the project's
    paused-loop summary (``project_paused_loops``) so a paused loop still
    vetoes dispatch when the project read is ACL-hidden and the list is
    filtered (standalone/global projects, team leaders).
    """
    loops: list[dict[str, Any]] = []
    try:
        listed = client.get("/api/v1/loops", {"project_uid": project_id})
        rows = listed.get("loops") if isinstance(listed, dict) else None
        loops = [
            row for row in (rows or [])
            if isinstance(row, dict) and str(row.get("project_uid") or "") in ("", project_id)
        ]
    except TaskForgeError:
        loops = []
    explicit = str(payload.get("loopId") or payload.get("loop_id") or "").strip()
    if explicit and not any(
        str(row.get("id") or row.get("name") or "").strip() == explicit for row in loops
    ):
        try:
            candidate = client.get(f"/api/v1/loops/{explicit}")
        except TaskForgeError:
            candidate = None
        candidate_project = str(candidate.get("project_uid") or "") if isinstance(candidate, dict) else ""
        if isinstance(candidate, dict) and candidate_project in ("", project_id):
            loops.append(candidate)
    if isinstance(task, dict):
        for row in task.get("project_paused_loops") or []:
            if not isinstance(row, dict):
                continue
            key = str(row.get("id") or row.get("name") or "").strip()
            if key and any(
                str(seen.get("id") or seen.get("name") or "").strip() == key for seen in loops
            ):
                continue
            loops.append(row)
    paused = [loop for loop in loops if _loop_is_paused(loop)]
    if not paused:
        return None
    sources = sorted({source for loop in paused for source in _loop_pause_sources(loop)})
    message = "loop is paused"
    if sources:
        message += " (sources: %s)" % ", ".join(sources)
    error = _error("taskflow", "delegate_task", message, code="loop_paused", status=409)
    error["pause_sources"] = sources
    return error


def _taskflow_delegate(
    payload: dict[str, Any], role: str, room: str, arguments: dict[str, Any]
) -> dict[str, Any] | None:
    if role != "leader":
        return _error("taskflow", "delegate_task", "delegate_task requires leader role")
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not task_id or not project_id:
        return _error("taskflow", "delegate_task", "taskId and projectId are required")
    assigned = str(payload.get("assignedTo") or payload.get("assigned_to") or "").strip()
    client = _client()
    # The task view is readable for the task's assignee/leader even when the
    # enclosing project is not (project reads are project-ACL gated and
    # standalone/global projects hide them from team leaders). It carries the
    # project pause state, so the gates below stay effective for such projects.
    existing = None
    try:
        existing = client.get(f"/api/v1/tasks/{task_id}")
    except TaskForgeError as exc:
        if exc.status != 404:
            raise
    # File-backed delegate refuses while the project is paused
    # (taskflow.py delegate_task pause gate); the kernel has no such gate,
    # so the adapter checks the project status first, falling back to the
    # pause state carried on the readable task view when the project read is
    # hidden/absent (404).
    project = None
    try:
        project = client.get(f"/api/v1/projects/{project_id}")
    except TaskForgeError as exc:
        if exc.status != 404:
            raise
    pause_status = ""
    pause_sources: list[str] = []
    if project is not None:
        pause_status = str(project.get("status") or "")
        pause_sources = [str(s) for s in (project.get("pause_sources") or [])]
    elif existing is not None:
        pause_status = str(existing.get("project_status") or "")
        pause_sources = [str(s) for s in (existing.get("project_pause_sources") or [])]
    if pause_status == "paused":
        return _error("taskflow", "delegate_task", "project is paused (sources: %s)" % ", ".join(pause_sources), code="project_paused", status=409)
    # #1402 loop veto parity: a paused loop blocks dispatch even while the
    # project is active, for every task of that project (file-backed
    # taskflow.py ``_loop_pause_state`` reads the project meta loop).  The
    # kernel loop is its own service row, so the gate lists the project's
    # loops; an unresolvable list degrades to the project-only gate above.
    loop_veto = _delegate_loop_veto(client, project_id, payload, existing)
    if loop_veto is not None:
        return loop_veto
    # #1640: Worker delegation is limited to executable leaf tasks; a
    # coordinating parent must have its subtasks delegated instead
    # (taskflow.py raises the same ValueError). The kernel has no
    # parent-in-task endpoint, so list the project and filter locally.
    try:
        listed = client.get(
            "/api/v1/tasks",
            {"project_uid": project_id, "parent_task_id": task_id, "limit": 1},
        )
    except TaskForgeError:
        listed = {}
    for candidate in (listed.get("tasks") if isinstance(listed, dict) else None) or []:
        if isinstance(candidate, dict) and str(candidate.get("parent_task_id") or "") == task_id:
            return _error("taskflow", "delegate_task",
                          "delegate subtasks instead of their coordinating parent task",
                          code="invalid_request", status=400)
    # protocol guard (shared with the file-backed path): with the switch
    # on, delegate requires a known r1..r6 decision class.
    decision_class = str(payload.get("decisionClass") or payload.get("decision_class") or "").strip()
    if _protocol_enforce_enabled():
        try:
            decision_class = _guard_delegate_decision_class(payload)
        except ProtocolGuardError as exc:
            return _error("taskflow", "delegate_task", exc.message, code=exc.error_code, status=400)
    if existing is not None:
        # The degraded plan_dag may have created this task already; the
        # the kernel create lane is a plain insert for an existing id, so a
        # replayed delegate must never re-create.  The kernel assign action
        # is only valid from planned/prepared (state.go transition contract),
        # so mirror the file-backed delegate (taskflow.py): a retry for the
        # same assignee on an assigned task is an idempotent no-op; a
        # different assignee goes through /reassign (state stays put, the
        # kernel's task.reassigned path).
        status = str(existing.get("status") or "")
        current = str(existing.get("assignee_id") or "").strip()
        notification = None
        if assigned and status in {"planned", "prepared"}:
            if not current:
                # A degraded plan_dag may have created the task without an
                # assignee.  /assign only performs the state transition
                # (kernel contract), so set the assignee first via
                # /reassign, which works from any non-terminal state and
                # leaves the state unchanged.
                client.post(f"/api/v1/tasks/{task_id}/reassign",
                            {"assignee_type": "worker", "assignee_id": assigned})
            client.post(f"/api/v1/tasks/{task_id}/assign", {"assignee_type": "worker", "assignee_id": assigned})
            existing = _get_task(client, task_id)
            notification, failure = _delegate_coordination_checked(
                client, payload, arguments, role, task_id=task_id, project_id=project_id,
                assigned=assigned, room=room, row=existing,
                previous_assignee=current)
            if failure is not None:
                return failure
        elif assigned and status == "assigned" and current != assigned:
            client.post(f"/api/v1/tasks/{task_id}/reassign", {"assignee_type": "worker", "assignee_id": assigned})
            existing = _get_task(client, task_id)
            notification, failure = _delegate_coordination_checked(
                client, payload, arguments, role, task_id=task_id, project_id=project_id,
                assigned=assigned, room=room, row=existing,
                previous_assignee=current)
            if failure is not None:
                return failure
        elif assigned and status == "assigned" and current == assigned:
            # TH-21 follow-up: a same-assignee retry is a no-op only while
            # the residual dispatch mandate is present and covers the
            # current policy. A missing mandate (the previous delegate's
            # residual commit after /assign failed, or a pre-fence record)
            # or one recorded under an older policy is re-anchored here
            # without re-notifying or rotating the notifyTxn.
            if _dispatch_reanchor_needed(arguments, existing):
                try:
                    _reanchor_dispatch_mandate(
                        client, payload, arguments, role, task_id=task_id,
                        project_id=project_id, assigned=assigned, row=existing)
                except DispatchMandateNotRecorded as exc:
                    return _error(
                        "taskflow", "delegate_task", str(exc),
                        code="dispatch_mandate_not_recorded", status=exc.status,
                    )
        elif assigned and status not in {"planned", "prepared", "assigned"}:
            return _error(
                "taskflow", "delegate_task",
                f"task is '{status}'; delegate_task can only prepare, assign or reassign it",
                code="invalid_transition", status=409,
            )
        # same-assignee retry on an assigned task: idempotent no-op when the
        # residual mandate is present and current (no POST, no re-notify, no
        # meta re-commit: file-mode "auto notification already sent"). A
        # missing/stale mandate is repaired by the re-anchor above, still
        # without re-notifying.
        result = {
            "ok": True, "tool": "taskflow", "action": "delegate_task",
            "task": _task_view(existing, room), "synced": True, "remote": True,
        }
        if notification is not None:
            result["notification"] = notification
        return result
    body = {
        "id": task_id,
        "project_uid": project_id,
        "title": str(payload.get("title") or task_id),
        "description": str(payload.get("spec") or payload.get("description") or ""),
        "decision_class": decision_class,
        "assignee_type": "worker",
        "assignee_id": assigned,
    }
    created = _create_task(client, body)
    notification = None
    if assigned:
        client.post(f"/api/v1/tasks/{task_id}/assign", {"assignee_type": "worker", "assignee_id": assigned})
        created = _get_task(client, task_id)
        notification, failure = _delegate_coordination_checked(
            client, payload, arguments, role, task_id=task_id, project_id=project_id,
            assigned=assigned, room=room, row=created, previous_assignee="")
        if failure is not None:
            return failure
    result = {
        "ok": True, "tool": "taskflow", "action": "delegate_task",
        "task": _task_view(created, room), "synced": True, "remote": True,
    }
    if notification is not None:
        result["notification"] = notification
    return result


def _taskflow_ack(
    payload: dict[str, Any], room: str, role: str, arguments: dict[str, Any]
) -> dict[str, Any] | None:
    if role not in _WORKER_ROLES:
        return _error("taskflow", "ack_task", "ack_task requires worker or remote-member role", code="invalid_role", status=403)
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "ack_task", "taskId is required")
    client = _client()
    task = _get_task(client, task_id)
    cur = str(task.get("status") or "")
    # File-backed ack discipline (taskflow.py ack_task): only assigned /
    # in_progress tasks may be acknowledged (planned/prepared -> "delegate
    # it first"); a re-ack of an already-submitted task is a no-op.  The
    # kernel claim edge additionally allows start from planned, which the
    # TH protocol forbids, so the gate is applied here.
    if cur == "submitted":
        return {"ok": True, "tool": "taskflow", "action": "ack_task", "task": _task_view(task, room), "remote": True}
    if cur not in {"assigned", "in_progress"}:
        return _error("taskflow", "ack_task", "task is '%s'; delegate_task it first (ack_task requires an assigned task)" % cur, code="invalid_transition", status=409)
    assignee = str(task.get("assignee_id") or "").strip()
    identity = _explicit_identity()
    if assignee and identity and assignee != identity:
        return _error("taskflow", "ack_task", "task is assigned to %s, not runtime member %s" % (assignee, identity), code="assignee_mismatch", status=409)
    # TH-21: assigned -> in_progress is the resume point; revalidate the
    # recorded dispatch mandate before the claim moves the task. A re-ack of
    # an already in_progress task stays an idempotent no-op (file-mode parity).
    if cur == "assigned":
        mandate_error = _dispatch_mandate_error(arguments, task, task_id)
        if mandate_error is not None:
            return mandate_error
    client.post(f"/api/v1/tasks/{task_id}/claim", {"holder_type": "worker", "holder_id": _identity(), "ttl_seconds": 300})
    task = _get_task(client, task_id)
    return {"ok": True, "tool": "taskflow", "action": "ack_task", "task": _task_view(task, room), "remote": True}


def _taskflow_submit(payload: dict[str, Any], room: str, role: str) -> dict[str, Any] | None:
    if role not in _WORKER_ROLES:
        return _error("taskflow", "submit_task", "submit_task requires worker or remote-member role", code="invalid_role", status=403)
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "submit_task", "taskId is required")
    client = _client()
    # Durable-ACK gate (taskflow.py submit_task L816-824): a worker may
    # submit only after a durable ack, i.e. from in_progress (or
    # resubmit, idempotently, from submitted).  The kernel transition
    # table also allows submit straight from planned/assigned, which the
    # TH protocol forbids, so the gate is applied here.
    current = _get_task(client, task_id)
    cur = str(current.get("status") or "")
    if cur not in {"in_progress", "submitted"}:
        return _error("taskflow", "submit_task", "task is '%s'; submit_task requires a durable acknowledgment: delegate the task first, then call ack_task" % cur, code="invalid_transition", status=409)
    status = str(payload.get("resultStatus") or payload.get("result_status") or payload.get("status") or "SUCCESS").strip().upper()
    if status not in {"SUCCESS", "SUCCESS_WITH_NOTES", "REVISION_NEEDED", "BLOCKED"}:
        return _error("taskflow", "submit_task", f"unsupported result status: {status}")
    result = {
        "status": status,
        "summary": str(payload.get("summary") or payload.get("notes") or ""),
        "deliverables": payload.get("deliverables") or [],
    }
    submission_id = str(payload.get("submissionId") or payload.get("submission_id") or uuid.uuid4().hex)
    task = client.post(
        f"/api/v1/tasks/{task_id}/submit",
        {"submission_id": submission_id, "result_status": status, "result": result},
        idempotency_key=str(payload.get("idempotencyKey") or payload.get("idempotency_key") or submission_id),
    )
    view = _task_view(task, room)
    view["review"] = None
    return {"ok": True, "tool": "taskflow", "action": "submit_task", "task": view, "submission_id": submission_id, "remote": True}


def _taskflow_cancel(payload: dict[str, Any], room: str, role: str) -> dict[str, Any] | None:
    if role != "leader":
        return _error("taskflow", "cancel_task", "cancel_task requires leader role", code="invalid_role", status=403)
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    reason = str(payload.get("reason") or payload.get("cancelReason") or payload.get("cancel_reason") or "").strip()
    if not task_id or not reason:
        return _error("taskflow", "cancel_task", "taskId and reason are required")
    client = _client()
    # (BUG-5 follow-up): mirror the file-backed submission-identity fence
    # (taskflow.py:1831-1834, always on locally) so kernel-mode cancel is
    # equivalent regardless of the service's PROTOCOL_ENFORCE flag (the
    # kernel enforces it only when enforce is on: store.go:305-312).
    current = _get_task(client, task_id)
    persisted_sub = str(current.get("submission_id") or "").strip()
    requested_sub = str(payload.get("submissionId") or payload.get("submission_id") or "").strip()
    if persisted_sub and not requested_sub:
        return _error("taskflow", "cancel_task", "submissionId is required for the current task submission", code="submission_identity_required", status=409)
    if requested_sub and requested_sub != persisted_sub:
        return _error("taskflow", "cancel_task", "submissionId does not match the current task submission", code="submission_identity_mismatch", status=409)
    task = client.post(
        f"/api/v1/tasks/{task_id}/cancel",
        {
            "reason": reason,
            "submission_id": str(payload.get("submissionId") or payload.get("submission_id") or ""),
            "replacement_task_id": str(payload.get("replacementTaskId") or payload.get("replacement_task_id") or ""),
        },
        idempotency_key=str(payload.get("idempotencyKey") or payload.get("idempotency_key") or f"cancel-{task_id}"),
    )
    return {"ok": True, "tool": "taskflow", "action": "cancel_task", "task": _task_view(task, room), "remote": True}


def _taskflow_attention(payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "request_attention", "taskId is required")
    body = {
        "kind": str(payload.get("kind") or "decision"),
        "question": str(payload.get("question") or payload.get("summary") or ""),
        "suggested": str(payload.get("suggested") or ""),
        "timeout_at": str(
            payload.get("timeoutAt")
            or payload.get("timeout_at")
            or payload.get("expiresAt")
            or payload.get("expires_at")
            or ""
        ),
        "resolved": bool(payload.get("resolved", False)),
        "resolved_via": str(payload.get("resolvedVia") or payload.get("resolved_via") or ""),
        "resolved_by": str(payload.get("resolvedBy") or payload.get("resolved_by") or "").strip(),
    }
    # options[] is forwarded only when the caller supplied it. The service's
    # raise-time guard owns the decision-options rule, so an absent list must
    # stay absent (not become [] and reject a self-contained NMH caller that
    # nests its options inside nmh.options).
    raw_options = payload.get("options")
    if raw_options is not None:
        body["options"] = raw_options
    # NMH structured envelope (contracts/attention.json nmh): forward it
    # verbatim. The service validates the envelope, merges the nested
    # options / suggested / expires_at aliases with the top-level fields and
    # returns the envelope as attention[].nmh.
    raw_nmh = payload.get("nmh")
    if raw_nmh is not None:
        body["nmh"] = raw_nmh
    client = _client()
    out = client.post(f"/api/v1/tasks/{task_id}/attention", body)
    return {"ok": True, "tool": "taskflow", "action": "request_attention", "attention": out.get("attention"), "task": _task_view(out.get("task") or {}, room), "remote": True}


def _taskflow_progress(payload: dict[str, Any], room: str, role: str) -> dict[str, Any] | None:
    if role not in _WORKER_ROLES:
        return _error("taskflow", "report_progress", "report_progress requires worker or remote-member role", code="invalid_role", status=403)
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "report_progress", "taskId is required")
    status = str(payload.get("status") or payload.get("progress") or "").strip()
    notes = str(payload.get("notes") or payload.get("note") or "").strip()
    client = _client()
    out = client.post(f"/api/v1/tasks/{task_id}/progress", {"status": status, "notes": notes})
    return {
        "ok": True, "tool": "taskflow", "action": "report_progress", "remote": True,
        "progress": {"status": status or str(out.get("status") or ""), "notes": notes},
        "persisted": bool(out.get("recorded")), "event_id": out.get("event_id"), "seq": out.get("seq"),
    }


def _taskflow_review(payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("taskflow", "review_task", "taskId is required")
    verdict = str(payload.get("verdict") or "").strip().lower()
    if not verdict:
        accepted = payload.get("accepted")
        verdict = "pass" if accepted is True else "fail"
    if verdict not in {"pass", "fail"}:
        return _error("taskflow", "review_task", "verdict must be pass|fail")
    client = _client()
    review = client.post(f"/api/v1/tasks/{task_id}/reviews", {"verdict": verdict, "note": str(payload.get("notes") or payload.get("note") or "")})
    return {"ok": True, "tool": "taskflow", "action": "review_task", "task": _task_view(_get_task(client, task_id), room), "review": review, "remote": True}


def taskflow(arguments: dict[str, Any], action: str, payload: dict[str, Any], role: str) -> dict[str, Any] | None:
    """Return a kernel-backed result, or None to use the file-backed path.

    None means "adapter off" (dispatch never runs) or an explicit
    pass-through: ``checkpoint_task`` targets the controller-plane task
    recovery API (shared/lib/task_recovery.py, etag CAS against the
    controller), not the service task module, so it keeps working in
    kernel mode without touching service routes or local meta state.
    """
    if not flag_enabled():
        return None
    if not enabled():
        return _error(
            "taskflow", action,
            "kernel TaskForge adapter is enabled but misconfigured: "
            + configuration_error(),
            code="kernel_adapter_misconfigured", status=503,
        )
    if action == "checkpoint_task":
        return None
    room = _room(arguments, payload)
    handlers = {
        "check_task": lambda: _taskflow_check(arguments, payload, room),
        "delegate_task": lambda: _taskflow_delegate(payload, role, room, arguments),
        "ack_task": lambda: _taskflow_ack(payload, room, role, arguments),
        "submit_task": lambda: _taskflow_submit(payload, room, role),
        "cancel_task": lambda: _taskflow_cancel(payload, room, role),
        "request_attention": lambda: _taskflow_attention(payload, room),
        "review_task": lambda: _taskflow_review(payload, room),
        "accept_task_result": lambda: _taskflow_accept(payload, role, room),
        "start_task": lambda: _taskflow_start(arguments, payload, role, room),
        "advance_task": lambda: _taskflow_advance(arguments, payload, role, room),
        "complete_task": lambda: _taskflow_complete(arguments, payload, role, room),
    }
    if action == "report_progress":
        return _call("taskflow", action, lambda: _taskflow_progress(payload, room, role))
    handler = handlers.get(action)
    if handler is None:
        return _error("taskflow", action, f"action {action!r} is not supported by the kernel adapter yet", code="unsupported_remote_action")
    return _call("taskflow", action, handler)


def _checklist_write(payload: dict[str, Any]) -> dict[str, Any]:
    """checklist.write: replace the task checklist (CAS via baseVersion)."""
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("checklist", "write", "taskId is required")
    items = payload.get("items")
    if not isinstance(items, list):
        return _error("checklist", "write", "items must be a list of {text, done} objects")
    normalized: list[dict[str, Any]] = []
    for item in items:
        if not isinstance(item, dict):
            return _error("checklist", "write", "each checklist item must be an object")
        normalized.append({
            "text": str(item.get("text") or "").strip(),
            "done": bool(item.get("done")),
        })
    if_match = None
    base_version = payload.get("baseVersion")
    if base_version not in (None, ""):
        if_match = str(int(base_version))
    client = _client()
    out = client.post(task_sub(task_id, "checklist"), {"items": normalized}, if_match=if_match)
    # the write response is the task view; re-read the checklist for the
    # fresh counters so the agent gets immediate done/total feedback
    detail = client.get(task_sub(task_id, "checklist"))
    return {
        "ok": True, "tool": "checklist", "action": "write", "remote": True,
        "task_id": task_id,
        "status": out.get("status") or "",
        "version": out.get("version"),
        "checklist": detail,
    }


def _checklist_get(payload: dict[str, Any]) -> dict[str, Any]:
    """checklist.get: read the task checklist with its counters."""
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error("checklist", "get", "taskId is required")
    client = _client()
    detail = client.get(task_sub(task_id, "checklist"))
    return {
        "ok": True, "tool": "checklist", "action": "get", "remote": True,
        "task_id": task_id,
        "checklist": detail,
    }


def checklist(arguments: dict[str, Any]) -> dict[str, Any] | None:
    """Return a kernel-backed checklist result, or None when disabled."""
    if not flag_enabled():
        return None
    if not enabled():
        return _error(
            "checklist", str(arguments.get("action") or ""),
            "kernel TaskForge adapter is enabled but misconfigured: "
            + configuration_error(),
            code="kernel_adapter_misconfigured", status=503,
        )
    action = str(arguments.get("action") or "").strip()
    if action == "write":
        return _call("checklist", action, lambda: _checklist_write(arguments))
    if action == "get":
        return _call("checklist", action, lambda: _checklist_get(arguments))
    return _error("checklist", action, f"action {action!r} is not supported by the kernel adapter", code="unsupported_remote_action")


def _project_create(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any] | None:
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "create_project", "projectId is required")
    team_id = str(payload.get("teamId") or payload.get("team_id") or "").strip()
    client = _client()
    # The server mints the canonical project_uid (26-char ULID); the caller's
    # projectId stays the human-readable project_key so shared/projects/<key>
    # paths keep working. Sending project_uid here would mint an id client-side
    # (and could exceed the CHAR(26) project_uid column).
    body: dict[str, Any] = {
        "project_key": project_id,
        "name": str(payload.get("title") or payload.get("name") or project_id),
        "owner_scope": "team" if team_id else "global",
        "owner_team_id": team_id,
    }
    # The project room is created by roomflow (Matrix plane) before this
    # call. It is the authoritative role=project binding, not provenance;
    # sourceRoomId stays provenance-only.
    room_id = str(payload.get("roomId") or payload.get("room_id") or "").strip()
    if room_id:
        body["project_room_id"] = room_id
        body["project_room_kind"] = str(payload.get("roomKind") or payload.get("room_kind") or "project_room").strip()
    elif not team_id:
        body["standalone"] = True
    source_room_id = str(payload.get("sourceRoomId") or payload.get("source_room_id") or "").strip()
    if source_room_id:
        body["source_room_id"] = source_room_id
    if payload.get("projectType") or payload.get("project_type"):
        body["project_type"] = str(payload.get("projectType") or payload.get("project_type")).strip()
    project = client.post("/api/v1/projects", body)
    sync_error = _sync_room_project_identity(
        arguments,
        str(payload.get("roomId") or payload.get("room_id") or ""),
        payload,
        project,
    )
    if sync_error is not None:
        return {**sync_error, "tool": "projectflow", "action": "create_project", "project": project, "remote": True}
    return {"ok": True, "tool": "projectflow", "action": "create_project", "project": project, "synced": True, "remote": True}


def _accept_via_service(tool: str, payload: dict[str, Any]) -> dict[str, Any] | None:
    """Shared accept/reject against the kernel task API.

    The service is the authority for acceptance gates (hierarchy guard,
    checklist gate, protocol enforce) — the file-mode local gates in
    project/flow.py are intentionally NOT re-implemented here.
    """
    task_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not task_id:
        return _error(tool, "accept_task_result", "taskId is required")
    accepted = payload.get("accepted", True)
    accepted = True if accepted is None else bool(accepted)
    client = _client()
    if accepted:
        task = client.post(f"/api/v1/tasks/{task_id}/accept", {
            "submission_id": str(payload.get("submissionId") or payload.get("submission_id") or ""),
            "result_status": str(payload.get("resultStatus") or payload.get("result_status") or ""),
        })
    else:
        task = client.post(f"/api/v1/tasks/{task_id}/reject", {"reason": str(payload.get("reason") or "revision requested")})
    return {"ok": True, "tool": tool, "action": "accept_task_result", "task": _task_view(task), "accepted": accepted, "remote": True}


def _project_accept(payload: dict[str, Any]) -> dict[str, Any] | None:
    return _accept_via_service("projectflow", payload)


def _taskflow_start(arguments: dict[str, Any], payload: dict[str, Any], role: str, room: str) -> dict[str, Any] | None:
    """start_task (coordinating main) on the kernel task API.

    The service owns the task state (main + execution leaves, created
    with the leader-chosen ids); the local DAG structure is validated
    with the same rules as the file-backed path and is never written to
    local meta state.  The task room stays on the Matrix plane
    (roomflow create_task_room), identical to file mode, because rooms
    are the communication plane, not task state.
    """
    if role != "leader":
        return _error("taskflow", "start_task", "start_task requires leader role", code="invalid_role", status=403)
    from mcp.project import state as project_state

    main_id = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not main_id:
        return _error("taskflow", "start_task", "taskId is required")
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error(
            "taskflow", "start_task",
            "projectId is required (kernel start_task lists service tasks per project)",
            code="invalid_request", status=400,
        )
    spec = payload.get("spec")
    if not isinstance(spec, str) or not spec.strip():
        return _error("taskflow", "start_task", "start_task requires the original request in spec")
    raw = payload.get("tasks")
    if not isinstance(raw, list) or not raw or any(not isinstance(n, dict) for n in raw):
        return _error("taskflow", "start_task", "start_task requires execution subtasks in tasks")
    if any(n.get("task_kind", n.get("taskKind", "execution")) != "execution" for n in raw):
        return _error("taskflow", "start_task", "a coordinating main task cannot be an execution subtask")
    try:
        nodes = project_state._normalize_tasks(raw, {})
        for node in nodes:
            if node["task_id"] == main_id or node.get("parent_task_id", main_id) != main_id:
                raise ValueError("every execution task must belong to this main task")
            if not node.get("assigned_to") or not node.get("spec") or node["status"] != "planned":
                raise ValueError("every execution task requires spec, assignedTo and initial planned status")
            node.pop("parent_task_id", None)
        project_state._validate_task_graph(nodes)
        for node in nodes:
            node["parent_task_id"] = main_id
            node["task_kind"] = "execution"
            node["spec"] = (
                "# Original request\n"
                + spec.strip()
                + "\n\n# Your assignment\n"
                + node["spec"]
            )
    except ValueError as exc:
        return _error("taskflow", "start_task", str(exc))

    client = _client()
    try:
        project = client.get(f"/api/v1/projects/{project_id}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return _error(
                "taskflow", "start_task",
                "projectId must identify an existing active Project; start_task never creates Projects",
                code="project_not_found", status=404,
            )
        raise
    if str(project.get("status") or "") not in {"active", "running"}:
        return _error(
            "taskflow", "start_task",
            "projectId must identify an existing active Project; start_task never creates Projects",
            code="invalid_request", status=409,
        )

    try:
        existing = client.get(f"/api/v1/tasks/{main_id}")
    except TaskForgeError as exc:
        if exc.status != 404:
            raise
        existing = None
    if existing is not None:
        # Retry consistency (plans.py _start_task): the service description
        # is the original assigned request; a retry must preserve it.
        if str(existing.get("description") or "") != spec.strip():
            return _error(
                "taskflow", "start_task",
                "start_task retry must preserve the original assigned request",
                code="invalid_request", status=409,
            )
    else:
        _create_task(client, {
            "id": main_id,
            "project_uid": project_id,
            "title": str(payload.get("title") or main_id),
            "description": spec.strip(),
            "task_kind": "main",
        })
    for node in nodes:
        try:
            child = client.get(f"/api/v1/tasks/{node['task_id']}")
        except TaskForgeError as exc:
            if exc.status != 404:
                raise
            child = None
        if child is None:
            _create_task(client, {
                "id": node["task_id"],
                "project_uid": project_id,
                "parent_task_id": main_id,
                "main_task_id": main_id,
                "title": str(node.get("title") or node["task_id"]),
                "description": str(node.get("spec") or "").strip(),
                "assignee_id": str(node.get("assigned_to") or ""),
                "decision_class": str(node.get("decision_class") or node.get("decisionClass") or ""),
                # Subtasks are execution-kind; the service defaults task_kind
                # to "main" when omitted, which makes recoveryStatus skip them.
                "task_kind": "execution",
            })

    # Room plane: unchanged from the file-backed path.  A new main task
    # gets its task room (the coordination room); a retry reuses the
    # caller's room context because the service task row has no room id.
    room_id = room
    if existing is None:
        from mcp.common import refs
        from mcp.room.matrix import _assignee_matrix_id

        invite = list(dict.fromkeys(_assignee_matrix_id(n["assigned_to"]) for n in nodes))
        if "" in invite:
            return _error("taskflow", "start_task", "assignedTo must resolve to a full Matrix identity")
        room_result = refs.resolve("_roomflow")({
            **arguments,
            "action": "create_task_room",
            "payload": {**payload, "projectId": "", "taskId": main_id, "invite": invite},
        })
        if not room_result.get("ok"):
            return room_result
        room_id = room_result["roomId"]

    # Dispatch the ready nodes through the covered delegate handler.
    main_view = {"task_id": main_id, "project_id": project_id, "room_id": room_id, "tasks": nodes}
    assignments: list[dict[str, Any]] = []
    for node in project_state._ready_nodes(main_view):
        if node.get("status") != "planned":
            continue
        result = _taskflow_delegate({
            "mainTaskId": main_id,
            "projectId": project_id,
            "taskId": node["task_id"],
            "assignedTo": node["assigned_to"],
            "roomId": room_id,
            "spec": node["spec"],
            "decisionClass": "r3",
        }, role, room, arguments)
        assignments.append(result)
        if not result.get("ok"):
            return {
                "ok": False, "tool": "taskflow", "action": "start_task",
                "assignments": assignments, "retryable": True, "error": result.get("error"),
            }

    main_task = client.get(f"/api/v1/tasks/{main_id}")
    receipt = {
        **_task_view(main_task, room_id),
        "tasks": [{k: v for k, v in n.items() if k != "spec"} for n in nodes],
    }
    return {
        "ok": True,
        "tool": "taskflow",
        "action": "start_task",
        "task": receipt,
        "roomId": room_id,
        "reused": existing is not None,
        "dispatch": {"ok": True, "assignments": assignments},
    }


def _kernel_main_children(client: Any, main_id: str, project_id: str) -> list[dict[str, Any]]:
    """List the main task's execution children from the service."""
    tasks = _list_tasks(client, project_id=project_id, parent_task_id=main_id)
    return [
        t for t in (tasks or [])
        if isinstance(t, dict) and str(t.get("parent_task_id") or "") == main_id
    ]


def _taskflow_advance(arguments: dict[str, Any], payload: dict[str, Any], role: str, room: str) -> dict[str, Any] | None:
    """advance_task (dispatch the next ready subtasks) on the kernel task API.

    The service has no dependency endpoint (K1/K2), so the DAG structure
    travels in the payload when the leader has it (same convention as
    plan_dag); otherwise the ready set degrades to dependency-free
    planned children.  Task status always comes from the service.
    """
    if role != "leader":
        return _error("taskflow", "advance_task", "advance_task requires leader role", code="invalid_role", status=403)
    from mcp.project import state as project_state

    main_id = str(payload.get("mainTaskId") or payload.get("main_task_id") or "").strip()
    if not main_id:
        return _error("taskflow", "advance_task", "mainTaskId is required")
    client = _client()
    try:
        main = client.get(f"/api/v1/tasks/{main_id}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return _error("taskflow", "advance_task", "mainTaskId must identify an existing main task", code="task_not_found", status=404)
        raise
    if str(main.get("status") or "") not in {"planned", "assigned", "in_progress"}:
        return _error("taskflow", "advance_task", "dispatch requires an active main task", code="invalid_request", status=409)
    project_id = str(payload.get("projectId") or payload.get("project_id") or main.get("project_uid") or "").strip()
    if not project_id:
        return _error("taskflow", "advance_task", "projectId is required (kernel dispatch lists service tasks per project)", code="invalid_request", status=400)

    children = _kernel_main_children(client, main_id, project_id)
    status_by_id = {str(t.get("id") or ""): str(t.get("status") or "") for t in children}
    raw_plan = payload.get("tasks")
    if isinstance(raw_plan, list) and raw_plan and all(isinstance(n, dict) for n in raw_plan):
        nodes = []
        for n in raw_plan:
            task_id = str(n.get("taskId") or n.get("task_id") or "").strip()
            if not task_id:
                continue
            nodes.append({
                "task_id": task_id,
                "title": str(n.get("title") or task_id),
                "depends_on": [str(d) for d in (n.get("dependsOn") or n.get("depends_on") or [])],
                "status": status_by_id.get(task_id, str(n.get("status") or "planned")),
                "assigned_to": str(n.get("assignedTo") or n.get("assigned_to") or ""),
                "spec": str(n.get("spec") or ""),
                "task_kind": "execution",
            })
        known = {t["task_id"] for t in nodes}
        missing = [t for t in children if str(t.get("id") or "") not in known]
        for t in missing:
            nodes.append({
                "task_id": str(t.get("id") or ""),
                "title": str(t.get("title") or t.get("id") or ""),
                "depends_on": [],
                "status": str(t.get("status") or "planned"),
                "assigned_to": str(t.get("assignee_id") or ""),
                "spec": str(t.get("description") or ""),
                "task_kind": "execution",
            })
    else:
        nodes = [
            {
                "task_id": str(t.get("id") or ""),
                "title": str(t.get("title") or t.get("id") or ""),
                "depends_on": [],
                "status": str(t.get("status") or "planned"),
                "assigned_to": str(t.get("assignee_id") or ""),
                "spec": str(t.get("description") or ""),
                "task_kind": "execution",
            }
            for t in children
        ]

    main_view = {"task_id": main_id, "project_id": project_id, "room_id": room,
                 "status": main.get("status"), "task_kind": "main", "tasks": nodes}
    assignments: list[dict[str, Any]] = []
    for node in project_state._ready_nodes(main_view):
        if node.get("status") != "planned":
            continue
        if node.get("task_kind") not in {None, "execution"}:
            return _error("taskflow", "advance_task", "a coordinating main task cannot be dispatched as Worker execution")
        result = _taskflow_delegate({
            "mainTaskId": main_id,
            "projectId": project_id,
            "taskId": node["task_id"],
            "assignedTo": node["assigned_to"],
            "roomId": room,
            "spec": node["spec"],
            "decisionClass": "r3",
        }, role, room, arguments)
        assignments.append(result)
        if not result.get("ok"):
            return {"ok": False, "tool": "taskflow", "action": "advance_task", "assignments": assignments, "retryable": True, "error": result.get("error"), "remote": True}
    return {"ok": True, "tool": "taskflow", "action": "advance_task", "assignments": assignments, "remote": True}


def _taskflow_complete(arguments: dict[str, Any], payload: dict[str, Any], role: str, room: str) -> dict[str, Any] | None:
    """complete_task (leader closes the main task) on the kernel task API.

    Service gates do the heavy lifting: POST /tasks/{main}/submit then
    /tasks/{main}/accept (the service refuses accept while any subtask
    is unfinished or the checklist is incomplete - hierarchy.go).  The
    artifact gate mirrors file mode C-1: every completed child must
    carry a registered artifact.  Idempotent: an already-completed main
    returns the stored result when the report matches, 409 otherwise
    (completed task report is immutable).
    """
    if role != "leader":
        return _error("taskflow", "complete_task", "complete_task requires leader role", code="invalid_role", status=403)
    main_id = str(payload.get("taskId") or payload.get("mainTaskId") or payload.get("task_id") or "").strip()
    if not main_id:
        return _error("taskflow", "complete_task", "taskId is required")
    report = payload.get("report")
    if not isinstance(report, str) or not report.strip():
        return _error("taskflow", "complete_task", "complete_task requires the verified final report")
    client = _client()
    try:
        main = client.get(f"/api/v1/tasks/{main_id}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return _error("taskflow", "complete_task", "taskId must identify an existing main task", code="task_not_found", status=404)
        raise
    status = str(main.get("status") or "")
    if status not in {"in_progress", "submitted", "completed"}:
        return _error("taskflow", "complete_task", "main task must be active and unpaused before completion", code="invalid_request", status=409)
    project_id = str(main.get("project_uid") or payload.get("projectId") or "").strip()
    children = _kernel_main_children(client, main_id, project_id) if project_id else []
    unfinished = [str(t.get("id") or "") for t in children if str(t.get("status") or "") != "completed"]
    if unfinished:
        return _error("taskflow", "complete_task", "complete_task requires every execution subtask to be accepted (unfinished: %s)" % ", ".join(unfinished))
    for child in children:
        child_id = str(child.get("id") or "")
        try:
            artifacts = client.get(f"/api/v1/tasks/{child_id}/artifacts")
        except TaskForgeError:
            artifacts = {}
        items = artifacts.get("artifacts") if isinstance(artifacts, dict) else None
        if not items:
            return _error("taskflow", "complete_task", f"complete_task requires accepted, artifact-registered subtasks of this main task (missing artifact for {child_id})")
    if status == "completed":
        stored = main.get("result")
        stored_report = stored if isinstance(stored, str) else (str(stored.get("report") or "") if isinstance(stored, dict) else "")
        if stored_report != report.strip():
            return _error("taskflow", "complete_task", "completed task report is immutable", code="invalid_request", status=409)
        return {"ok": True, "tool": "taskflow", "action": "complete_task", "task": _task_view(main, room), "report": report.strip(), "idempotent": True, "remote": True}
    result_body: dict[str, Any] = {"report": report.strip()}
    submission = client.post(f"/api/v1/tasks/{main_id}/submit", dict(result_body))
    if str(submission.get("status") or "") != "submitted":
        # Idempotent resubmit of an already-submitted main task (409 is
        # a conflict error; treat a submitted row as the intended state).
        pass
    completed = client.post(f"/api/v1/tasks/{main_id}/accept", {
        "submission_id": str(submission.get("submission_id") or submission.get("submissionId") or ""),
        "result_status": "SUCCESS",
        "result": report.strip(),
    })
    return {"ok": True, "tool": "taskflow", "action": "complete_task", "task": _task_view(completed, room), "report": report.strip(), "remote": True}


def _taskflow_accept(payload: dict[str, Any], role: str, room: str) -> dict[str, Any] | None:
    if role != "leader":
        return _error("taskflow", "accept_task_result", "accept_task_result requires leader role", code="invalid_role", status=403)
    result = _accept_via_service("taskflow", payload)
    if not result or not result.get("ok") or not result.get("accepted"):
        return result
    # Main-task follow-up (file-mode _main_task_action parity): after a
    # subtask acceptance, report whether the main is ready to complete,
    # hint the next action, and dispatch any newly ready planned subtask
    # while the main is still in_progress.
    task = result.get("task") or {}
    main_id = str(task.get("parent_task_id") or "").strip()
    if not main_id:
        return result
    client = _client()
    project_id = str(task.get("project_id") or "")
    try:
        main = client.get(f"/api/v1/tasks/{main_id}")
    except TaskForgeError:
        return result
    children = _kernel_main_children(client, main_id, project_id) if project_id else []
    statuses = [str(t.get("status") or "") for t in children]
    result["mainTaskReady"] = bool(statuses) and all(s == "completed" for s in statuses)
    if result["mainTaskReady"] and not os.getenv("TEAMHARNESS_COORDINATION_URL"):
        result["nextAction"] = {
            "tool": "taskflow", "action": "complete_task",
            "taskId": main_id, "requires": "verified final report",
        }
    if str(main.get("status") or "") == "in_progress":
        dispatch = _taskflow_advance(
            {"action": "accept_task_result", "payload": payload},
            {"mainTaskId": main_id, "projectId": project_id, "roomId": room},
            role, room,
        )
        if dispatch is not None:
            result["dispatch"] = dispatch
            if not dispatch.get("ok"):
                result.update(ok=False, retryable=True, error="result accepted; downstream dispatch needs retry")
    return result


def _project_action(action: str, payload: dict[str, Any]) -> dict[str, Any] | None:
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", action, "projectId is required")
    client = _client()
    # The kernel reference-counts pause sources (service projects.go
    # ProjectAction: pause adds the source, resume removes it, and an empty
    # source defaults to "user"). Tag the adapter's actions as
    # "teamharness" so its pause/resume pairs are not conflated with pauses
    # taken by a human "user" source.
    project = client.post(f"/api/v1/projects/{project_id}/{action}", {"source": "teamharness"})
    return {"ok": True, "tool": "projectflow", "action": f"{action}_project", "project": project, "remote": True}


# -- degraded plan_dag / ready_nodes ---------------------------------------
#
# The kernel task module has no plan or dependency-graph endpoint (K1/K2 in
# FACTS/DAG-LOOP.md): there is no batch plan write and no public endpoint
# exposing task dependencies.  This degraded slice therefore (a) validates
# and evaluates the DAG locally with the same rules the file-backed path
# uses, (b) reconciles every planned task against the kernel one by one
# (create when missing), and (c) overlays the authoritative remote task
# status onto the local structure.  Nothing is written to local meta state.
#
# Kernel -> TeamHarness status mapping: planned/prepared/assigned/
# in_progress/submitted/completed/cancelled map 1:1 (prepared degrades to
# planned, which TeamHarness treats as equally assignable); "revision" maps
# to "submitted" (TeamHarness has no revision status; a rejected submission
# stays submitted until re-reviewed).  Unknown statuses pass through.
#
# The kernel create lane is a plain insert (agentteams-service store.go:
# Store.Create) -- not idempotent for an existing task id -- so plan_dag only
# creates tasks missing remotely and delegate_task treats an existing task
# as create-or-assign (GET first).  plan_dag replays stay safe because the
# second run sees the tasks it created on the first.
_KERNEL_TO_TH_STATUS = {
    "planned": "planned",
    "prepared": "planned",
    "assigned": "assigned",
    "in_progress": "in_progress",
    "submitted": "submitted",
    "completed": "completed",
    "revision": "submitted",
    "cancelled": "cancelled",
}

_DEGRADED_PLAN_REASON = (
    "kernel task module has no plan/dependency endpoint; DAG structure "
    "validated locally, tasks reconciled one by one with the kernel, "
    "remote statuses overlaid (K1/K2 gap)"
)


def _map_status(status: Any) -> str:
    key = str(status or "").strip()
    return _KERNEL_TO_TH_STATUS.get(key, key)


def _remote_project(client: TaskForgeClient, project_id: str) -> dict[str, Any]:
    project = client.get(f"/api/v1/projects/{project_id}")
    if not isinstance(project, dict) or not project:
        raise ValueError(f"project {project_id!r} returned an empty view from the kernel")
    return project


def _remote_tasks_by_id(client: TaskForgeClient, project_id: str) -> dict[str, dict[str, Any]]:
    tasks = _list_tasks(client, project_id=project_id)
    by_id: dict[str, dict[str, Any]] = {}
    for task in tasks:
        if isinstance(task, dict):
            by_id[str(task.get("id") or task.get("task_id") or "")] = task
    return by_id


def _plan_dag_view(project_id: str, payload: dict[str, Any], remote_project: dict[str, Any], tasks: list[dict[str, Any]]) -> dict[str, Any]:
    return {
        "project_id": project_id,
        "title": str(remote_project.get("name") or payload.get("title") or project_id),
        "status": str(remote_project.get("status") or "active"),
        "team_id": str(remote_project.get("owner_team_id") or payload.get("teamId") or payload.get("team_id") or ""),
        "plan_type": "dag",
        "tasks": tasks,
    }


def _overlay_remote(tasks: list[dict[str, Any]], remote_tasks: dict[str, dict[str, Any]]) -> None:
    for task in tasks:
        remote = remote_tasks.get(str(task.get("task_id") or ""))
        if remote is None:
            task["status"] = "planned"
            continue
        task["status"] = _map_status(remote.get("status") or "planned")
        task["assigned_to"] = str(remote.get("assignee_id") or task.get("assigned_to") or "")
        task["parent_task_id"] = str(remote.get("parent_task_id") or task.get("parent_task_id") or "")


def _kernel_role(arguments: dict[str, Any]) -> str:
    from mcp.common import refs

    try:
        role = refs.resolve("_role")(arguments)
    except AttributeError:
        # Test installs (and other contexts) may not have the server-owned
        # _role definition; arguments carry the role the MCP layer passes.
        role = arguments.get("role")
    return str(role or "").strip()


def _kernel_project_view(client: Any, project_id: str) -> dict[str, Any] | None:
    try:
        return client.get(f"/api/v1/projects/{project_id}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return None
        raise


def _kernel_project_primary_room(client: Any, project_id: str) -> str:
    """Return the project's authoritative primary room id, or ""."""
    try:
        body = client.get(f"/api/v1/projects/{project_id}/rooms")
    except TaskForgeError as exc:
        if exc.status in {404, 405}:
            return ""
        raise
    rooms = body.get("rooms") if isinstance(body, dict) else None
    if not isinstance(rooms, list):
        return ""
    for room in rooms:
        if not isinstance(room, dict):
            continue
        if str(room.get("role") or room.get("kind") or "") != "project":
            continue
        room_id = str(room.get("room_id") or "").strip()
        if room_id.startswith("!"):
            return room_id
    return ""


def _kernel_create_project_row(client: Any, project_id: str, payload: dict[str, Any]) -> dict[str, Any]:
    team_id = str(payload.get("teamId") or payload.get("team_id") or "").strip()
    # Let the server mint project_uid (26-char ULID). The caller's projectId is
    # sent as project_key, which the service resolves on every project-scoped
    # read/write (GetProjectByRef, task create, loops, lifecycle actions) while
    # shared/projects/<project_key> stays the readable path.
    body: dict[str, Any] = {
        "project_key": project_id,
        "name": str(payload.get("title") or payload.get("name") or project_id),
        "owner_scope": "team" if team_id else "global",
        "owner_team_id": team_id,
    }
    room_id = str(payload.get("roomId") or payload.get("room_id") or "").strip()
    if room_id:
        body["project_room_id"] = room_id
        body["project_room_kind"] = str(payload.get("roomKind") or payload.get("room_kind") or "project_room").strip()
    elif not team_id:
        body["standalone"] = True
    source_room_id = str(payload.get("sourceRoomId") or payload.get("source_room_id") or "").strip()
    if source_room_id:
        body["source_room_id"] = source_room_id
    return client.post("/api/v1/projects", body)


def _sync_room_project_identity(
    arguments: dict[str, Any],
    room_id: str,
    payload: dict[str, Any],
    project: Any,
) -> dict[str, Any] | None:
    """Make a project room's room.meta point at the canonical project_uid.

    The project room is created before the project row exists (the room id is
    part of the create request), so create_task_room can only write the
    caller's readable key. Once the service has minted the 26-char ULID, the
    room.meta must match the row: projectId=project_uid and projectKey=the
    readable key. Returns an error envelope on failure; None on success or
    when there is no project room / no minted uid (standalone rooms and
    caller-owned rooms are never rewritten).
    """
    room_id = str(room_id or "").strip()
    project = project if isinstance(project, dict) else {}
    project_uid = str(project.get("project_uid") or "").strip()
    if not room_id.startswith("!") or not project_uid:
        return None
    project_key = str(
        project.get("project_key")
        or payload.get("projectId")
        or payload.get("project_id")
        or ""
    ).strip()
    from mcp.common import refs

    try:
        result = refs.resolve("_roomflow")({
            **arguments,
            "action": "set_room_project",
            "payload": {
                "roomId": room_id,
                "projectUid": project_uid,
                "projectKey": project_key,
            },
        })
    except Exception as exc:  # noqa: BLE001 - surfaced as a retryable failure
        return {"ok": False, "error": f"room meta sync failed: {exc}", "retryable": True}
    if not isinstance(result, dict) or not result.get("ok"):
        error = result.get("error") if isinstance(result, dict) else "room meta sync failed"
        return {"ok": False, "error": f"project created but room meta sync failed: {error}", "retryable": True}
    return None


def _projectflow_list_events(payload: dict[str, Any]) -> dict[str, Any] | None:
    """list_events on the service event feed.

    The service feed is time-window based (limit/before/after plus
    project_uid/task_id filters); the file-mode cursor contract is a
    local-mirror concern, so cursors do not map here.
    """
    params: dict[str, Any] = {}
    limit = payload.get("limit")
    if isinstance(limit, int) and not isinstance(limit, bool) and limit > 0:
        params["limit"] = limit
    for param, keys in (("project_uid", ("projectId", "project_id")), ("task_id", ("taskId", "task_id"))):
        for key in keys:
            value = str(payload.get(key) or "").strip()
            if value:
                params[param] = value
                break
    for key in ("before", "after"):
        value = payload.get(key)
        if isinstance(value, (int, float)) and not isinstance(value, bool) and 0 <= value <= 253402300799:
            params[key] = int(value)
    out = _client().get("/api/v1/events", params)
    events = out.get("events") if isinstance(out, dict) else None
    return {"ok": True, "tool": "projectflow", "action": "list_events", "events": events or [], "remote": True}


def _projectflow_start(arguments: dict[str, Any], payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    """start_project on the kernel project + task APIs.

    The service project row carries no task array, requester, or
    dispatch mode (projects.go projectColumns), so the plan structure
    is validated locally with the file-mode rules and every task row is
    created with the leader-chosen ids; retry consistency is checked
    against the service task rows (assignee + parent per task).  The
    project room stays on the Matrix plane, identical to file mode.
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "start_project", "start_project requires Leader role", code="invalid_role", status=403)
    from mcp.project import state as project_state

    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "start_project", "projectId is required")
    raw_tasks = payload.get("tasks")
    if not isinstance(raw_tasks, list) or not raw_tasks:
        return _error("projectflow", "start_project", "start_project requires a nonempty tasks plan")
    common_spec = payload.get("spec", "")
    if not isinstance(common_spec, str):
        return _error("projectflow", "start_project", "start_project spec must be text")
    if common_spec.strip():
        parents = {t.get("parentTaskId") or t.get("parent_task_id") for t in raw_tasks if isinstance(t, dict)}
        raw_tasks = [
            {**t, "spec": "# Original request\n" + common_spec.strip() + "\n\n# Your assignment\n" + t["spec"]}
            if isinstance(t, dict) and (t.get("taskId") or t.get("task_id")) not in parents
            and isinstance(t.get("spec"), str) and t["spec"].strip() else t
            for t in raw_tasks
        ]
    try:
        tasks = project_state._normalize_tasks(raw_tasks, {})
        project_state._validate_task_graph(tasks)
    except ValueError as exc:
        return _error("projectflow", "start_project", str(exc))
    if str(payload.get("dispatchMode") or payload.get("dispatch_mode") or "") == "automatic":
        parents = {t.get("parent_task_id") for t in tasks}
        missing = [
            t["task_id"] + " (" + ", ".join(
                field for field, key in (("spec", "spec"), ("assignedTo", "assigned_to")) if not t.get(key)
            ) + ")"
            for t in tasks if t["task_id"] not in parents and (not t.get("spec") or not t.get("assigned_to"))
        ]
        if missing:
            return _error("projectflow", "start_project", "automatic dispatch requires a spec and assignedTo for every execution task; missing: " + ", ".join(missing))

    caller_room = room
    client = _client()
    existing = _kernel_project_view(client, project_id)
    reused = existing is not None
    room = _kernel_project_primary_room(client, project_id) if reused else ""
    # A new project gets its Matrix project room before the project row is
    # created, then the row + the project_rooms binding commit in one service
    # create transaction. Existing projects keep their authoritative room
    # (legacy ones are backfilled by the migration tool, not silently repaired
    # on a task retry).
    if not reused:
        # Each initially ready task needs a spec and an assignee before any
        # dispatch can happen (file-mode _start_project check).
        for node in project_state._ready_nodes({"tasks": tasks}):
            if not node.get("spec") or not node.get("assigned_to"):
                return _error("projectflow", "start_project", "each initially ready task requires spec and assignedTo")
        from mcp.common import refs
        from mcp.room.matrix import _assignee_matrix_id

        invite = list(dict.fromkeys(_assignee_matrix_id(t.get("assigned_to", "")) for t in tasks if t.get("assigned_to")))
        if "" in invite:
            return _error("projectflow", "start_project", "assignedTo must resolve to a full Matrix ID in the runtime roster")
        room_result = refs.resolve("_roomflow")({
            **arguments,
            "action": "create_task_room",
            "payload": {
                **payload,
                "projectId": project_id,
                "taskId": project_id,
                "roomKind": "project_room",
                "name": str(payload.get("title") or payload.get("name") or project_id),
                "invite": invite,
            },
        })
        if not room_result.get("ok"):
            return {**room_result, "action": "start_project"}
        room = room_result["roomId"]

    if not reused:
        existing = _kernel_create_project_row(client, project_id, {**payload, "roomId": room})
    sync_error = _sync_room_project_identity(arguments, room, payload, existing)
    if sync_error is not None:
        return {**sync_error, "tool": "projectflow", "action": "start_project", "roomId": room, "project": existing, "remote": True}
    if not room:
        # Standalone project: no project room is required; reuse the caller's
        # room as the execution/session room, never as a project_rooms binding.
        room = caller_room

    # Retry consistency against the service task rows: the plan travels in
    # the payload (the service stores no task array on the project row), so
    # every node must match its row when the row already exists.
    for node in tasks:
        try:
            row = client.get(f"/api/v1/tasks/{node['task_id']}")
        except TaskForgeError as exc:
            if exc.status != 404:
                raise
            row = None
        if row is not None:
            if str(row.get("assignee_id") or "") != str(node.get("assigned_to") or ""):
                return _error("projectflow", "start_project", "start_project retry must preserve the original plan and requester", code="invalid_request", status=409)
            if str(row.get("parent_task_id") or "") != str(node.get("parent_task_id") or ""):
                return _error("projectflow", "start_project", "start_project retry must preserve the original plan and requester", code="invalid_request", status=409)
        else:
            _create_task(client, {
                "id": node["task_id"],
                "project_uid": project_id,
                "title": str(node.get("title") or node["task_id"]),
                "description": str(node.get("spec") or "").strip(),
                "parent_task_id": str(node.get("parent_task_id") or ""),
                "assignee_id": str(node.get("assigned_to") or ""),
                "decision_class": str(node.get("decision_class") or node.get("decisionClass") or ""),
            })
    specs = {t["task_id"]: str(t.get("spec") or "") for t in tasks}
    assignments: list[dict[str, Any]] = []
    main_view = {"project_id": project_id, "status": str(existing.get("status") or "active"), "tasks": tasks}
    for node in project_state._ready_nodes(main_view):
        task_id = node["task_id"]
        if node.get("status") != "planned" or not specs.get(task_id):
            continue
        result = _taskflow_delegate({
            "mainTaskId": "",
            "projectId": project_id,
            "taskId": task_id,
            "assignedTo": node["assigned_to"],
            "roomId": room,
            "spec": specs[task_id],
            "decisionClass": "r3",
        }, "leader", room, arguments)
        assignments.append(result)
        if not result.get("ok"):
            return {"ok": False, "tool": "projectflow", "action": "start_project", "roomId": room,
                    "project": _kernel_project_view(client, project_id) or existing, "assignments": assignments,
                    "retryable": bool(result.get("retryable")), "error": result.get("error"), "remote": True}
    return {
        "ok": True, "tool": "projectflow", "action": "start_project",
        "project": _kernel_project_view(client, project_id) or existing,
        "roomId": room, "reused": reused, "assignments": assignments, "remote": True,
    }


def _projectflow_advance(arguments: dict[str, Any], payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    """advance_project (automatic dispatch) on the kernel task API.

    The service project row stores no dispatch mode, so the caller
    declares it (dispatchMode in the payload, same value the leader
    used at start/plan time).  Manual mode is a documented no-op, the
    project must be active and unpaused, and each ready planned node
    needs a persisted spec (service description) and assignee.
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "advance_project", "advance_project requires Leader role", code="invalid_role", status=403)
    from mcp.project import state as project_state

    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "advance_project", "projectId is required")
    if str(payload.get("dispatchMode") or payload.get("dispatch_mode") or "") != "automatic":
        return {"ok": True, "tool": "projectflow", "action": "advance_project", "assignments": [], "skipped": "manual dispatch", "remote": True}
    client = _client()
    project = _kernel_project_view(client, project_id)
    if project is None:
        return _error("projectflow", "advance_project", "projectId must identify an existing project", code="project_not_found", status=404)
    status = str(project.get("status") or "")
    if status not in {"active", "running"}:
        return _error("projectflow", "advance_project", "automatic dispatch requires an active, unpaused project", code="invalid_request", status=409)

    rows = _list_tasks(client, project_id=project_id)
    status_by_id = {str(t.get("id") or ""): str(t.get("status") or "") for t in rows}
    row_by_id = {str(t.get("id") or ""): t for t in rows}
    raw_plan = payload.get("tasks")
    if isinstance(raw_plan, list) and raw_plan and all(isinstance(n, dict) for n in raw_plan):
        nodes = []
        seen = set()
        for n in raw_plan:
            task_id = str(n.get("taskId") or n.get("task_id") or "").strip()
            if not task_id:
                continue
            seen.add(task_id)
            row = row_by_id.get(task_id, {})
            nodes.append({
                "task_id": task_id,
                "title": str(n.get("title") or task_id),
                "depends_on": [str(d) for d in (n.get("dependsOn") or n.get("depends_on") or [])],
                "status": status_by_id.get(task_id, str(n.get("status") or "planned")),
                "assigned_to": str(n.get("assignedTo") or n.get("assigned_to") or row.get("assignee_id") or ""),
                "spec": str(n.get("spec") or row.get("description") or ""),
            })
        for t in rows:
            task_id = str(t.get("id") or "")
            if task_id not in seen:
                nodes.append({
                    "task_id": task_id,
                    "title": str(t.get("title") or task_id),
                    "depends_on": [],
                    "status": str(t.get("status") or "planned"),
                    "assigned_to": str(t.get("assignee_id") or ""),
                    "spec": str(t.get("description") or ""),
                })
    else:
        nodes = [
            {
                "task_id": str(t.get("id") or ""),
                "title": str(t.get("title") or t.get("id") or ""),
                "depends_on": [],
                "status": str(t.get("status") or "planned"),
                "assigned_to": str(t.get("assignee_id") or ""),
                "spec": str(t.get("description") or ""),
            }
            for t in rows
        ]
    assignments: list[dict[str, Any]] = []
    for node in project_state._ready_nodes({"project_id": project_id, "status": status, "tasks": nodes}):
        if node.get("status") != "planned":
            continue
        if not node.get("spec") or not node.get("assigned_to"):
            return _error("projectflow", "advance_project", "automatic dispatch requires a persisted spec and assignee")
        result = _taskflow_delegate({
            "mainTaskId": "",
            "projectId": project_id,
            "taskId": node["task_id"],
            "assignedTo": node["assigned_to"],
            "roomId": room,
            "spec": node["spec"],
            "decisionClass": "r3",
        }, "leader", room, arguments)
        assignments.append(result)
        if not result.get("ok"):
            return {"ok": False, "tool": "projectflow", "action": "advance_project",
                    "assignments": assignments, "retryable": bool(result.get("retryable")),
                    "error": result.get("error"), "remote": True}
    return {"ok": True, "tool": "projectflow", "action": "advance_project", "assignments": assignments, "remote": True}


def _projectflow_replan(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any] | None:
    """replan_project on the service intent-event route.

    File mode has no Python dispatch branch for replan (durability.json
    note: the native route performs the replan); the kernel maps it to
    the service POST /projects/{uid}/replan, which records the
    project.replan audit + outbox event without changing the lifecycle
    state.  The new plan structure itself lands through plan_dag.
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "replan_project", "replan_project requires Leader role", code="invalid_role", status=403)
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "replan_project", "projectId is required")
    client = _client()
    if _kernel_project_view(client, project_id) is None:
        return _error("projectflow", "replan_project", "projectId must identify an existing project", code="project_not_found", status=404)
    client.post(f"/api/v1/projects/{project_id}/replan", {"source": "teamharness"})
    return {"ok": True, "tool": "projectflow", "action": "replan_project",
            "project": _kernel_project_view(client, project_id), "remote": True}


def _projectflow_create_quick(arguments: dict[str, Any], payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    """create_quick_project on the kernel project + task APIs.

    Single-task quick project: the project row is created when missing,
    the task row is created with the caller-chosen id (default
    <projectId>-01, must carry the project prefix) and moved to
    assigned so it can start immediately (file-mode quick tasks are
    born assigned).  No new room: the quick task runs in the caller's
    room.
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "create_quick_project", "create_quick_project requires Leader role", code="invalid_role", status=403)
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "create_quick_project", "projectId is required")
    assigned_to = str(payload.get("assignedTo") or payload.get("assigned_to") or "").strip()
    if not assigned_to:
        return _error("projectflow", "create_quick_project", "assignedTo is required")
    room_id = str(payload.get("roomId") or payload.get("room_id") or room).strip()
    if not room_id:
        return _error("projectflow", "create_quick_project", "roomId is required")
    spec = str(payload.get("spec") or "").strip()
    if not spec:
        return _error("projectflow", "create_quick_project", "spec is required")
    task_id = str(payload.get("taskId") or payload.get("task_id") or f"{project_id}-01").strip()
    if not task_id.startswith(f"{project_id}-"):
        return _error("projectflow", "create_quick_project", "taskId must belong to projectId")
    client = _client()
    project = _kernel_project_view(client, project_id)
    project_room = ""
    if project is None:
        from mcp.common import refs
        from mcp.room.matrix import _assignee_matrix_id

        assignee = _assignee_matrix_id(assigned_to)
        room_result = refs.resolve("_roomflow")({
            **arguments,
            "action": "create_task_room",
            "payload": {
                **payload,
                "projectId": project_id,
                "taskId": project_id,
                "roomKind": "project_room",
                "name": str(payload.get("title") or project_id),
                "invite": [assignee] if assignee else [],
            },
        })
        if not room_result.get("ok"):
            return {**room_result, "action": "create_quick_project"}
        project_room = room_result["roomId"]
        project = _kernel_create_project_row(client, project_id, {**payload, "roomId": project_room})
    else:
        # A retried quick start may find a project whose room meta still
        # carries the old projectId=key; resolve the primary room so the
        # identity sync below can migrate it (no write when already correct).
        project_room = _kernel_project_primary_room(client, project_id)
    sync_error = _sync_room_project_identity(arguments, project_room, payload, project)
    if sync_error is not None:
        return {**sync_error, "tool": "projectflow", "action": "create_quick_project", "roomId": project_room, "project": project, "remote": True}
    try:
        row = client.get(f"/api/v1/tasks/{task_id}")
    except TaskForgeError as exc:
        if exc.status != 404:
            raise
        row = None
    if row is not None:
        return _error("projectflow", "create_quick_project", f"task already exists: {task_id}", code="conflict", status=409)
    _create_task(client, {
        "id": task_id,
        "project_uid": project_id,
        "title": str(payload.get("title") or project_id),
        "description": spec,
        "assignee_id": assigned_to,
    })
    client.post(f"/api/v1/tasks/{task_id}/assign", {})
    task = client.get(f"/api/v1/tasks/{task_id}")
    return {
        "ok": True, "tool": "projectflow", "action": "create_quick_project",
        "project": _kernel_project_view(client, project_id) or project,
        "task": _task_view(task, room_id), "remote": True,
    }


def _projectflow_plan_dag(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    from mcp.project import state as project_state

    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "plan_dag", "projectId is required")
    raw_tasks = payload.get("tasks")
    if not isinstance(raw_tasks, list):
        return _error("projectflow", "plan_dag", "tasks must be a list", code="invalid_request")
    try:
        planned = project_state._normalize_tasks(raw_tasks, {})
        project_state._validate_task_graph(planned)
    except ValueError as exc:
        return _error("projectflow", "plan_dag", str(exc), code="invalid_request")
    raw_by_id = {
        str(task.get("taskId") or task.get("task_id") or ""): task
        for task in raw_tasks
        if isinstance(task, dict)
    }
    client = _client()
    remote_project = _remote_project(client, project_id)
    remote_tasks = _remote_tasks_by_id(client, project_id)
    # #1640 hierarchy: create a main task before its subtasks so the kernel
    # parent reference always resolves. The graph was validated above (cycles
    # rejected), so the ancestor walk terminates; a replay that already sees
    # the task remotely just skips it (the kernel has no parent-patch API, so
    # a remote task that predates its parent keeps no parent link).
    parent_by_id = {str(t["task_id"]): str(t.get("parent_task_id") or "") for t in planned}

    def _hierarchy_depth(task_id: str) -> int:
        depth, current, guard = 0, parent_by_id.get(task_id, ""), 0
        while current and guard <= 64:
            depth += 1
            current = parent_by_id.get(current, "")
            guard += 1
        return depth

    for task in sorted(planned, key=lambda item: _hierarchy_depth(str(item["task_id"]))):
        task_id = str(task["task_id"])
        if task_id in remote_tasks:
            continue
        raw = raw_by_id.get(task_id, {})
        assignee = str(raw.get("assignedTo") or raw.get("assigned_to") or "").strip()
        body: dict[str, Any] = {
            "id": task_id,
            "project_uid": project_id,
            "title": task["title"],
            "description": str(raw.get("description") or ""),
        }
        parent_task_id = str(task.get("parent_task_id") or "").strip()
        if parent_task_id:
            body["parent_task_id"] = parent_task_id
        if assignee:
            body["assignee_type"] = "worker"
            body["assignee_id"] = assignee
        created = _create_task(client, body)
        if assignee:
            # Mirror delegate_task: the create call persists the assignee
            # fields but stays planned; /assign performs the transition.
            client.post(f"/api/v1/tasks/{task_id}/assign", {"assignee_type": "worker", "assignee_id": assignee})
            created = _get_task(client, task_id)
        remote_tasks[task_id] = created if isinstance(created, dict) and created else {}
    _overlay_remote(planned, remote_tasks)
    project_view = _plan_dag_view(project_id, payload, remote_project, planned)
    return {
        "ok": True,
        "tool": "projectflow",
        "action": "plan_dag",
        "project": project_view,
        "readyNodes": project_state._ready_nodes(project_view),
        "remote": True,
        "degraded": True,
        "degradedReason": _DEGRADED_PLAN_REASON,
    }


def _projectflow_ready_nodes(payload: dict[str, Any]) -> dict[str, Any]:
    from mcp.project import state as project_state

    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "ready_nodes", "projectId is required")
    client = _client()
    remote_project = _remote_project(client, project_id)
    remote_tasks = _remote_tasks_by_id(client, project_id)
    raw_tasks = payload.get("tasks")
    reason = _DEGRADED_PLAN_REASON
    if isinstance(raw_tasks, list) and raw_tasks:
        try:
            planned = project_state._normalize_tasks(raw_tasks, {})
            project_state._validate_task_graph(planned)
        except ValueError as exc:
            return _error("projectflow", "ready_nodes", str(exc), code="invalid_request")
        _overlay_remote(planned, remote_tasks)
        project_view = _plan_dag_view(project_id, payload, remote_project, planned)
        return {
            "ok": True,
            "tool": "projectflow",
            "action": "ready_nodes",
            "project": project_view,
            "readyNodes": project_state._ready_nodes(project_view),
            "remote": True,
            "degraded": True,
            "degradedReason": reason,
        }
    # No plan structure supplied: the kernel cannot be asked for it (K1),
    # so readiness cannot be computed; report the remote tasks only.
    tasks_view = [
        {
            "task_id": str(task.get("id") or task.get("task_id") or ""),
            "title": str(task.get("title") or ""),
            "status": _map_status(task.get("status") or "planned"),
            "assigned_to": str(task.get("assignee_id") or ""),
            "parent_task_id": str(task.get("parent_task_id") or ""),
            "depends_on": [],
        }
        for task in remote_tasks.values()
    ]
    project_view = _plan_dag_view(project_id, payload, remote_project, tasks_view)
    return {
        "ok": True,
        "tool": "projectflow",
        "action": "ready_nodes",
        "project": project_view,
        "readyNodes": [],
        "remote": True,
        "degraded": True,
        "degradedReason": reason
        + "; no plan tasks supplied and the kernel does not expose the "
        "dependency graph, so readyNodes is empty -- pass the plan tasks "
        "(with depends_on) to compute readiness",
    }


# ---------------------------------------------------------------------------
# loop actions on the service loop + task APIs.
#
# The service loop row (0012_loops.sql) stores loop identity, goal,
# trigger, max_iterations, current_iteration, pause sources and the
# dispatch target (task_id / target_kind / target_room_id).  The external
# create body accepts no id and no stop_condition (stop_condition_json is
# an unwired column) and there is no loop update route, so the kernel
# addresses loops by their TeamHarness loop id stored as the service name
# (GetLoop resolves id OR name) and a re-plan preserves the existing row.
# The iteration ledger has no loop endpoint (the taskforge engine is
# scheduler-driven in its own binary), so iteration decisions are
# persisted as append-only task.progress events on the loop's anchor task
# (POST /api/v1/tasks/{id}/progress), which meets the sync durability
# level.  The service timeline/feed views expose no event payload, so an
# exact duplicate cannot be detected remotely: records always append and
# the newest event per iteration is the decision (documented degradation
# of the file-mode idempotent re-decision contract).
_LOOP_DECISIONS = {"continue", "replan", "ask_user", "stop_success", "stop_blocked"}


def _kernel_loop_id(payload: dict[str, Any], project_id: str) -> str:
    return str(payload.get("loopId") or payload.get("loop_id") or "").strip() or f"{project_id}-loop"


def _kernel_get_loop(client: Any, loop_id: str) -> dict[str, Any] | None:
    try:
        return client.get(f"/api/v1/loops/{loop_id}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return None
        raise


def _kernel_loop_project_rows(client: Any, project_id: str) -> list[dict[str, Any]]:
    return _list_tasks(client, project_id=project_id)


def _kernel_loop_ready(project: dict[str, Any], loop: dict[str, Any], rows: list[dict[str, Any]], payload: dict[str, Any]) -> tuple[list[dict[str, Any]], bool, list[str], str]:
    """Assemble the file-mode loop view and compute the ready loop nodes.

    Returns (ready_nodes, paused, pause_sources, loop_status).  The
    service loop row only ever carries active/paused (there is no
    terminal-status route), so the file-mode completed/blocked/
    waiting_user gates never fire in kernel mode: the leader ends the
    loop by stopping the loop flow (documented degradation).
    """
    from mcp.project import state as project_state

    pause_sources = {str(s).strip().lower() for s in (loop.get("pause_sources") or []) if str(s).strip()}
    if str(project.get("status") or "") == "paused":
        pause_sources.add("project")
    paused = bool(pause_sources)
    row_by_id = {str(t.get("id") or ""): t for t in rows}
    raw_plan = payload.get("tasks")
    if isinstance(raw_plan, list) and raw_plan and all(isinstance(n, dict) for n in raw_plan):
        nodes: list[dict[str, Any]] = []
        for n in raw_plan:
            task_id = str(n.get("taskId") or n.get("task_id") or "").strip()
            if not task_id:
                continue
            row = row_by_id.get(task_id, {})
            nodes.append({
                "task_id": task_id,
                "parent_task_id": str(n.get("parentTaskId") or n.get("parent_task_id") or row.get("parent_task_id") or ""),
                "depends_on": [str(d) for d in (n.get("dependsOn") or n.get("depends_on") or [])],
                "status": str(row.get("status") or n.get("status") or "planned"),
            })
    else:
        nodes = [
            {
                "task_id": str(t.get("id") or ""),
                "parent_task_id": str(t.get("parent_task_id") or ""),
                "depends_on": [],
                "status": str(t.get("status") or "planned"),
            }
            for t in rows
        ]
    view = {
        "project_id": str(project.get("project_uid") or project.get("project_id") or ""),
        "status": str(project.get("status") or "active"),
        "loop": {
            "status": str(loop.get("status") or "active"),
            "pause_sources": sorted(pause_sources),
            "tasks": nodes,
        },
    }
    return project_state._ready_loop_nodes(view), paused, sorted(pause_sources), str(loop.get("status") or "active")


def _projectflow_plan_loop(arguments: dict[str, Any], payload: dict[str, Any], room: str) -> dict[str, Any] | None:
    """plan_loop on the service loop + task APIs.

    The loop row is addressed by its TeamHarness loop id stored as the
    service name (the external create body accepts no id; GetLoop
    resolves id OR name).  A re-plan of an existing loop preserves the
    service row (no update route) and only ensures the task rows.
    iterationTemplate maps to the service prompt field; stopCondition and
    currentIteration have no service column/route and are not persisted.
    The anchor task is delegated (assigned) so iteration records can be
    written to it as task.progress events.
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "plan_loop", "plan_loop requires Leader role", code="invalid_role", status=403)
    from mcp.project import state as project_state

    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "plan_loop", "projectId is required")
    if not str(payload.get("stopCondition") or payload.get("stop_condition") or "").strip():
        return _error("projectflow", "plan_loop", "stopCondition is required")
    if not str(payload.get("iterationTemplate") or payload.get("iteration_template") or "").strip():
        return _error("projectflow", "plan_loop", "iterationTemplate is required")
    raw_tasks = payload.get("tasks")
    if not isinstance(raw_tasks, list) or not raw_tasks:
        return _error("projectflow", "plan_loop", "plan_loop requires a nonempty tasks plan")
    max_iterations = payload.get("maxIterations") or payload.get("max_iterations")
    if not isinstance(max_iterations, int) or isinstance(max_iterations, bool) or max_iterations <= 0:
        return _error("projectflow", "plan_loop", "maxIterations must be a positive integer")
    current_iteration = payload.get("currentIteration") or payload.get("current_iteration") or 0
    if not isinstance(current_iteration, int) or isinstance(current_iteration, bool) or current_iteration < 0:
        return _error("projectflow", "plan_loop", "currentIteration must be a non-negative integer")
    if current_iteration > max_iterations:
        return _error("projectflow", "plan_loop", "currentIteration cannot exceed maxIterations")
    try:
        tasks = project_state._normalize_tasks(raw_tasks, {})
        project_state._validate_task_graph(tasks)
    except ValueError as exc:
        return _error("projectflow", "plan_loop", str(exc))

    client = _client()
    project = _kernel_project_view(client, project_id)
    if project is None:
        return _error("projectflow", "plan_loop", "projectId must identify an existing project", code="project_not_found", status=404)
    if str(project.get("status") or "") not in {"active", "running"}:
        return _error("projectflow", "plan_loop", "loop planning requires an active, unpaused project", code="invalid_request", status=409)
    team_uid = str(project.get("owner_team_id") or payload.get("teamId") or payload.get("team_id") or "").strip()
    if not team_uid:
        return _error("projectflow", "plan_loop", "loop planning requires a team-scoped project (owner_team_id) or teamId in the payload")

    loop_id = _kernel_loop_id(payload, project_id)
    loop_row = _kernel_get_loop(client, loop_id)
    reused_loop = loop_row is not None
    parents = {t["parent_task_id"] for t in tasks if t.get("parent_task_id")}
    anchor = str(payload.get("taskId") or payload.get("task_id") or "").strip()
    if not anchor:
        for t in tasks:
            if t["task_id"] not in parents:
                anchor = t["task_id"]
                break
    if anchor and anchor in parents:
        return _error("projectflow", "plan_loop", "loop anchor task must be an execution task, not a coordinating parent")

    if loop_row is None:
        trigger = payload.get("trigger")
        if not isinstance(trigger, dict) or not trigger:
            trigger = {"kind": "manual"}
        body: dict[str, Any] = {
            "name": loop_id,
            "project_uid": project_id,
            "team_uid": team_uid,
            "goal": str(payload.get("goal") or "").strip(),
            "prompt": str(payload.get("iterationTemplate") or payload.get("iteration_template") or "").strip(),
            "trigger": trigger,
            "max_iterations": max_iterations,
        }
        if anchor:
            body["task_id"] = anchor
            body["target_kind"] = "task"
            body["target_id"] = anchor
            if room:
                body["target_room_id"] = room
        loop_row = client.post("/api/v1/loops", body)

    created: list[str] = []
    for node in tasks:
        try:
            client.get(f"/api/v1/tasks/{node['task_id']}")
        except TaskForgeError as exc:
            if exc.status != 404:
                raise
            _create_task(client, {
                "id": node["task_id"],
                "project_uid": project_id,
                "title": str(node.get("title") or node["task_id"]),
                "description": str(node.get("spec") or "").strip(),
                "parent_task_id": str(node.get("parent_task_id") or ""),
                "assignee_id": str(node.get("assigned_to") or ""),
                "decision_class": str(node.get("decision_class") or ""),
            })
            created.append(node["task_id"])

    anchor_dispatch = None
    if anchor:
        anchor_node = next((t for t in tasks if t["task_id"] == anchor), None)
        if anchor_node is not None and anchor_node.get("assigned_to"):
            anchor_dispatch = _taskflow_delegate({
                "mainTaskId": "",
                "projectId": project_id,
                "taskId": anchor,
                "assignedTo": anchor_node["assigned_to"],
                "roomId": room,
                "spec": str(anchor_node.get("spec") or payload.get("iterationTemplate") or ""),
                "decisionClass": str(anchor_node.get("decision_class") or "r3"),
            }, "leader", room, arguments)
            if not anchor_dispatch.get("ok"):
                return {
                    "ok": False, "tool": "projectflow", "action": "plan_loop",
                    "loop": loop_row, "project": _kernel_project_view(client, project_id) or project,
                    "anchorTask": anchor, "anchorDispatch": anchor_dispatch,
                    "retryable": bool(anchor_dispatch.get("retryable")),
                    "error": anchor_dispatch.get("error"), "remote": True,
                }

    rows = _kernel_loop_project_rows(client, project_id)
    ready, paused, pause_sources, loop_status = _kernel_loop_ready(project, loop_row, rows, payload)
    return {
        "ok": True, "tool": "projectflow", "action": "plan_loop",
        "project": _kernel_project_view(client, project_id) or project,
        "loop": loop_row, "loopId": loop_id, "reusedLoop": reused_loop,
        "anchorTask": anchor or None, "anchorDispatch": anchor_dispatch,
        "tasksCreated": created, "loopStatus": loop_status,
        "readyLoopNodes": ready, "paused": paused, "pauseSources": pause_sources,
        "remote": True,
    }


def _projectflow_ready_loop_nodes(payload: dict[str, Any]) -> dict[str, Any] | None:
    """ready_loop_nodes on the service loop + task rows.

    DAG edges come from the payload when supplied (the kernel does not
    store the loop's task graph), same as advance_project.  The service
    loop row has only active/paused, so the file-mode terminal-status
    gates never fire (documented).
    """
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "ready_loop_nodes", "projectId is required")
    client = _client()
    loop = _kernel_get_loop(client, _kernel_loop_id(payload, project_id))
    if loop is None:
        return _error("projectflow", "ready_loop_nodes", "loop not found", code="loop_not_found", status=404)
    project = _kernel_project_view(client, project_id)
    if project is None:
        return _error("projectflow", "ready_loop_nodes", "projectId must identify an existing project", code="project_not_found", status=404)
    rows = _kernel_loop_project_rows(client, project_id)
    ready, paused, pause_sources, loop_status = _kernel_loop_ready(project, loop, rows, payload)
    return {
        "ok": True, "tool": "projectflow", "action": "ready_loop_nodes",
        "project": project, "loop": loop, "loopStatus": loop_status,
        "readyLoopNodes": ready, "paused": paused, "pauseSources": pause_sources,
        "remote": True,
    }


def _projectflow_record_loop_iteration(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any] | None:
    """record_loop_iteration on the anchor task's progress ledger.

    The service has no loop iteration endpoint, so the decision is
    persisted as an append-only task.progress event on the loop's anchor
    task (POST /api/v1/tasks/{id}/progress): the sync durability level is
    met because the event is committed before the result.  The service
    timeline/feed views expose no event payload, so an exact duplicate
    cannot be detected remotely and every call appends; the newest event
    per iteration is the decision (documented degradation of the
    file-mode idempotent re-decision contract).
    """
    if _kernel_role(arguments) != "leader":
        return _error("projectflow", "record_loop_iteration", "record_loop_iteration requires Leader role", code="invalid_role", status=403)
    project_id = str(payload.get("projectId") or payload.get("project_id") or "").strip()
    if not project_id:
        return _error("projectflow", "record_loop_iteration", "projectId is required")
    iteration = payload.get("iteration")
    if not isinstance(iteration, int) or isinstance(iteration, bool) or iteration < 1:
        return _error("projectflow", "record_loop_iteration", "iteration must be a positive integer")
    decision = str(payload.get("decision") or "").strip()
    if decision not in _LOOP_DECISIONS:
        return _error("projectflow", "record_loop_iteration", "decision must be one of: continue, replan, ask_user, stop_success, stop_blocked")
    summary = str(payload.get("summary") or "").strip()
    next_action = str(payload.get("nextAction") or payload.get("next_action") or "").strip()

    client = _client()
    loop = _kernel_get_loop(client, _kernel_loop_id(payload, project_id))
    if loop is None:
        return _error("projectflow", "record_loop_iteration", "loop not found", code="loop_not_found", status=404)
    if str(loop.get("project_uid") or "") != project_id:
        return _error("projectflow", "record_loop_iteration", "loop does not belong to projectId", code="invalid_request", status=409)
    max_iterations = loop.get("max_iterations")
    if isinstance(max_iterations, int) and max_iterations > 0 and iteration > max_iterations:
        return _error("projectflow", "record_loop_iteration", "iteration cannot exceed maxIterations")
    anchor = str(loop.get("task_id") or "")
    if not anchor:
        return _error("projectflow", "record_loop_iteration", "loop has no anchor task; re-run plan_loop with a taskId anchor")
    try:
        task = client.get(f"/api/v1/tasks/{anchor}")
    except TaskForgeError as exc:
        if exc.status == 404:
            return _error("projectflow", "record_loop_iteration", "loop anchor task row is missing", code="task_not_found", status=404)
        raise
    if str(task.get("status") or "") not in {"assigned", "in_progress"}:
        return _error("projectflow", "record_loop_iteration",
                      "loop anchor task must be assigned or in progress to accept iteration records (status: "
                      + str(task.get("status") or "") + ")", code="invalid_request", status=409)

    notes = json.dumps(
        {"iteration": iteration, "decision": decision, "summary": summary, "next_action": next_action},
        ensure_ascii=False, sort_keys=True,
    )
    if len(notes) > 4000:
        return _error("projectflow", "record_loop_iteration", "summary/nextAction too long for the service progress ledger (4000 characters)")
    client.post(f"/api/v1/tasks/{anchor}/progress", {"status": decision, "notes": notes})

    project = _kernel_project_view(client, project_id) or {}
    rows = _kernel_loop_project_rows(client, project_id)
    ready, paused, pause_sources, loop_status = _kernel_loop_ready(project, loop, rows, payload)
    return {
        "ok": True, "tool": "projectflow", "action": "record_loop_iteration",
        "iteration": iteration, "decision": decision, "summary": summary, "nextAction": next_action,
        "anchorTask": anchor, "loop": loop, "project": project,
        "readyLoopNodes": ready, "paused": paused, "pauseSources": pause_sources,
        "loopStatus": loop_status, "remote": True,
    }



def projectflow(arguments: dict[str, Any], action: str, payload: dict[str, Any]) -> dict[str, Any] | None:
    if not flag_enabled():
        return None
    if not enabled():
        return _error(
            "projectflow", action,
            "kernel TaskForge adapter is enabled but misconfigured: "
            + configuration_error(),
            code="kernel_adapter_misconfigured", status=503,
        )
    room = _room(arguments, payload)
    handlers = {
        "create_project": lambda: _project_create(arguments, payload),
        "accept_task_result": lambda: _project_accept(payload),
        "complete_project": lambda: _project_action("complete", payload),
        "pause_project": lambda: _project_action("pause", payload),
        "resume_project": lambda: _project_action("resume", payload),
        "start_project": lambda: _projectflow_start(arguments, payload, room),
        "advance_project": lambda: _projectflow_advance(arguments, payload, room),
        "replan_project": lambda: _projectflow_replan(arguments, payload),
        "list_events": lambda: _projectflow_list_events(payload),
        "create_quick_project": lambda: _projectflow_create_quick(arguments, payload, room),
        "plan_dag": lambda: _projectflow_plan_dag(arguments, payload),
        "ready_nodes": lambda: _projectflow_ready_nodes(payload),
        "plan_loop": lambda: _projectflow_plan_loop(arguments, payload, room),
        "ready_loop_nodes": lambda: _projectflow_ready_loop_nodes(payload),
        "record_loop_iteration": lambda: _projectflow_record_loop_iteration(arguments, payload),
    }
    handler = handlers.get(action)
    if handler is None:
        return _error("projectflow", action, f"action {action!r} is not supported by the kernel adapter yet", code="unsupported_remote_action")
    return _call("projectflow", action, handler)
