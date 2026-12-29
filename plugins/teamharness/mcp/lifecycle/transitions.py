"""Project acceptance history."""
from __future__ import annotations

from typing import Any

from mcp.common import refs
from mcp.common.constants import TASK_HISTORY_LIMIT
from mcp.common.io import _safe_read_bytes, _utc_timestamp
from mcp.common.paths import _task_state_path
from .signal_events import _emit_signal_event

_role = refs.proxy("_role")
_runtime_identity = refs.proxy("_runtime_identity")


def _transition_actor(arguments: dict[str, Any]) -> str:
    """history actor: ``role:account`` (precedent: ``_ack_`` role stamping).

    The account is the trusted runtime member identity
    (server._runtime_identity: the operator-set AGENTTEAMS_WORKER_NAME
    env / runtime config member block), never a payload field. The
    payload's ``account_id`` is provenance only: it is used when no
    trusted identity exists (local / test runs) and can never override
    one (#1467 round 6: the identity used for an authorization decision
    comes from the runtime, and two different members must never
    collapse into one identity)."""
    role = _role(arguments) or "unknown"
    account = _runtime_identity()
    if not account:
        account = str(arguments.get("account_id") or "default").strip() or "default"
    return f"{role}:{account}"


class IllegalTransitionError(ValueError):
    """The requested Project decision conflicts with a terminal state."""

    def __init__(self, from_status: str, to_status: str, action: str, message: str) -> None:
        super().__init__(message)
        self.from_status = from_status
        self.to_status = to_status
        self.action = action


def _reject_task_transition(
    from_status: str,
    to_status: str,
    action: str,
    message: str,
    *,
    arguments: dict[str, Any] | None = None,
    task_id: str = "",
) -> None:
    """Reject the decision and identify each distinct conflict for auditing."""
    if arguments is not None and task_id:
        _emit_signal_event(
            arguments,
            "illegal_transition_rejected",
            task_id=task_id,
            ref=f"shared/tasks/{task_id}/meta.json",
            ref_bytes=_safe_read_bytes(_task_state_path(arguments, task_id)),
            payload={
                "from_status": from_status,
                "to_status": to_status,
                "action": action,
            },
            discriminator=f"{action}|{from_status}|{to_status}",
        )
    raise IllegalTransitionError(from_status, to_status, action, message)


def _append_transition_history(
    task: dict[str, Any],
    from_status: str,
    to_status: str,
    action: str,
    actor: str,
    note: str = "",
    record_noop: bool = False,
) -> None:
    """Append a transition entry to task meta ``history`` (cap
    TASK_HISTORY_LIMIT, dropping the oldest).  Mutates in place; the caller
    persists.  No-op re-entries are not recorded unless ``record_noop``
    (report_progress uses from == to on purpose).

    Each entry carries ``seq``, the per-task monotonic sequence stored in
    the task meta as ``history_seq``: timestamps are second-resolution and
    repeated progress entries are allowed, so content cannot identify an
    event, and the reader's /events cursor needs a stable identity that
    survives cap truncation.  Legacy entries predating the field are
    backfilled in list order on this write (append order is stable)."""
    if from_status == to_status and not record_noop:
        return
    history = task.get("history")
    if not isinstance(history, list):
        history = []
    # Stable event identity for the /events cursor (see docstring): the
    # counter lives on the task meta, so it survives history truncation.
    try:
        seq = int(task.get("history_seq") or 0)
    except (TypeError, ValueError):
        seq = 0
    for existing in history:
        if isinstance(existing, dict) and existing.get("seq") is None:
            seq += 1
            existing["seq"] = seq
    seq += 1
    task["history_seq"] = seq
    entry: dict[str, Any] = {
        "ts": _utc_timestamp(),
        "from": from_status,
        "to": to_status,
        "actor": actor,
        "action": action,
        "seq": seq,
    }
    if note:
        entry["note"] = note
    history.append(entry)
    if len(history) > TASK_HISTORY_LIMIT:
        history = history[-TASK_HISTORY_LIMIT:]
    task["history"] = history
