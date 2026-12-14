"""Team context snapshot injection (P9 minimal; 70 号 §4).

A compact <team-context> block keeps the model's view of the current
task/checklist/attention state fresh. The block is rebuilt from facts the
adapter already observed this turn (taskflow / checklist / attention tool
results), carries a monotonically increasing version, and states that earlier
snapshots no longer apply (the DSH-shaped invalidation the research doc asks
for). It is capped at 2KB and only injected when TEAMHARNESS_TEAM_CONTEXT=1
(default off: behaviour is unchanged unless a deployment opts in).
"""
from __future__ import annotations

import json
import os
from dataclasses import dataclass, field

MAX_BYTES = 2048
ENV_FLAG = "TEAMHARNESS_TEAM_CONTEXT"
STALE_NOTICE = "Earlier <team-context> snapshots no longer apply; this block supersedes them."


@dataclass
class TeamContextState:
    version: int = 0
    role: str = ""
    team: str = ""
    task_id: str = ""
    status: str = ""
    assignee: str = ""
    checklist_done: int = 0
    checklist_total: int = 0
    attention_pending: int = 0
    notes: list = field(default_factory=list)


_STATE = TeamContextState()


def enabled() -> bool:
    return os.getenv(ENV_FLAG, "").strip().lower() in {"1", "true", "yes", "on"}


def snapshot() -> TeamContextState:
    return _STATE


def reset() -> None:
    global _STATE
    _STATE = TeamContextState()


def _bump(**fields: object) -> None:
    changed = False
    for key, value in fields.items():
        if value in (None, ""):
            continue
        if getattr(_STATE, key) != value:
            setattr(_STATE, key, value)
            changed = True
    if changed:
        _STATE.version += 1


def _payload_dict(payload: object) -> dict:
    if isinstance(payload, dict):
        return payload
    if isinstance(payload, (bytes, bytearray)):
        payload = payload.decode("utf-8", "replace")
    if isinstance(payload, str):
        try:
            value = json.loads(payload)
        except (TypeError, ValueError):
            return {}
        return value if isinstance(value, dict) else {}
    return {}


def _int(value: object, default: int = 0) -> int:
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def record_tool_result(name: str, payload: object) -> bool:
    """Fold one taskflow/checklist/attention tool result into the snapshot.

    Unknown tools and unparsable payloads are ignored; the adapter calls this
    on every tool result and only the known coordination shapes matter.
    """
    result = _payload_dict(payload)
    if not result:
        return False
    changed = False
    task = result.get("task") if isinstance(result.get("task"), dict) else {}
    if name in {"taskflow", "projectflow"}:
        updates = {
            "task_id": task.get("task_id") or result.get("taskId") or result.get("task_id"),
            "status": task.get("status") or result.get("status"),
            "assignee": task.get("assigned_to") or result.get("assigned_to"),
        }
        team = task.get("team") or result.get("team")
        if team:
            updates["team"] = team
        before = _STATE.version
        _bump(**updates)
        if _STATE.version != before:
            changed = True
    if name in {"checklist", "task_checklist"}:
        done = _int(result.get("done", result.get("completed")))
        total = _int(result.get("total"))
        items = result.get("items")
        if isinstance(items, list) and total == 0:
            total = len(items)
            done = sum(1 for item in items if isinstance(item, dict) and item.get("done") is True)
        if total or done:
            before = _STATE.version
            _bump(checklist_done=done, checklist_total=total)
            if _STATE.version != before:
                changed = True
    if name in {"attention", "task_attention"}:
        pending = result.get("pending", result.get("pending_attention", result.get("count")))
        if pending is not None:
            before = _STATE.version
            _bump(attention_pending=_int(pending))
            if _STATE.version != before:
                changed = True
    return changed


def record_role(role: str, team: str = "") -> None:
    _bump(role=role, team=team)


def record_note(note: str) -> None:
    note = str(note or "").strip()
    if not note or note in _STATE.notes:
        return
    _STATE.notes.append(note[:200])
    del _STATE.notes[:-5]
    _STATE.version += 1


def _has_content(state: TeamContextState) -> bool:
    return bool(
        state.task_id
        or state.team
        or state.checklist_total
        or state.checklist_done
        or state.attention_pending
        or state.notes
    )


def _fit(text: str, limit: int = MAX_BYTES) -> str:
    raw = text.encode("utf-8")
    if len(raw) <= limit:
        return text
    lines = text.splitlines()
    # Trim notes first (they are the least essential), then the closing notice
    # stays: the invalidation statement is the point of the block.
    while len("\n".join(lines).encode("utf-8")) > limit:
        note_indexes = [i for i, line in enumerate(lines) if line.startswith("note: ")]
        if note_indexes:
            lines.pop(note_indexes[-1])
            continue
        if len(lines) > 6:
            lines.pop(-2)
            continue
        return ""
    return "\n".join(lines)


def render(state: TeamContextState | None = None) -> str:
    """Render the <team-context> block; empty string when nothing to say."""
    st = state or _STATE
    if not _has_content(st):
        return ""
    lines = ['<team-context version="' + str(st.version) + '" role="' + (st.role or "worker") + '">']
    if st.team:
        lines.append("team: " + st.team)
    if st.task_id:
        lines.append(
            "task: " + st.task_id
            + " status=" + (st.status or "unknown")
            + " assignee=" + (st.assignee or "-")
        )
    if st.checklist_total or st.checklist_done:
        lines.append("checklist: " + str(st.checklist_done) + "/" + str(st.checklist_total))
    if st.attention_pending:
        lines.append("attention: " + str(st.attention_pending) + " pending")
    for note in st.notes[-5:]:
        lines.append("note: " + note)
    lines.append(STALE_NOTICE)
    lines.append("</team-context>")
    return _fit("\n".join(lines))
