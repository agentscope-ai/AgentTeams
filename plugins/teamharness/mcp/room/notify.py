"""Verify task room membership."""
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
