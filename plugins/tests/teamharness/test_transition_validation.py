"""Only the Project acceptance path may reconcile existing task status."""
from __future__ import annotations

import re
from pathlib import Path

import pytest


REPO_ROOT = Path(__file__).resolve().parents[3]
MCP_DIR = REPO_ROOT / "plugins" / "teamharness" / "mcp"
SCAN_PATHS = (MCP_DIR / "server.py", MCP_DIR / "project" / "flow.py")

STATUS_WRITE_RE = re.compile(r'(?<!\w)(?:task|task_meta)\["status"\]\s*=')
WHITELIST_FUNCS = {"_accept_task_result"}


def _function_at_line(lines: list[str], index: int) -> str | None:
    """Top-level function owning the line at (0-based) index."""
    owner: str | None = None
    for i, line in enumerate(lines):
        if i > index:
            break
        match = re.match(r"^def (\w+)", line)
        if match:
            owner = match.group(1)
    return owner


def _status_write_violations(source: str) -> list[tuple[int, str, str | None]]:
    """(line_no, text, owner) for status writes outside the whitelist."""
    lines = source.splitlines()
    violations: list[tuple[int, str, str | None]] = []
    for i, line in enumerate(lines):
        if not STATUS_WRITE_RE.search(line):
            continue
        owner = _function_at_line(lines, i)
        if owner not in WHITELIST_FUNCS:
            violations.append((i + 1, line.strip(), owner))
    return violations


def test_status_write_coverage_audit() -> None:
    source = "".join(path.read_text(encoding="utf-8") + "\n" for path in SCAN_PATHS)
    lines = source.splitlines()
    write_lines = [i + 1 for i, line in enumerate(lines) if STATUS_WRITE_RE.search(line)]
    assert write_lines, "expected status write points in the scanned sources"
    # Every write point sits in a whitelisted function.
    assert _status_write_violations(source) == []
    # QC self-proof: an injected bypass write is detected (would go red).
    probe = (
        source
        + "\n\ndef _audit_probe_bypass(task: dict[str, Any]) -> None:\n"
        + '    task["status"] = "submitted"  # probe\n'
    )
    violations = _status_write_violations(probe)
    assert len(violations) == 1
    assert violations[0][2] == "_audit_probe_bypass"



def test_acceptance_history_keeps_existing_sequence(monkeypatch):
    monkeypatch.syspath_prepend(str(MCP_DIR.parent))
    from mcp.lifecycle.transitions import _append_transition_history

    task = {"history": [{"action": "submitted"}]}
    _append_transition_history(task, "submitted", "completed", "accept_task_result", "leader:a")
    assert [row["seq"] for row in task["history"]] == [1, 2]
    _append_transition_history(task, "completed", "completed", "accept_task_result", "leader:a")
    assert task["history_seq"] == 2


def test_rejection_audits_conflicting_states(monkeypatch, tmp_path):
    monkeypatch.syspath_prepend(str(MCP_DIR.parent))
    from mcp.lifecycle import transitions

    events = []
    monkeypatch.setattr(transitions, "_emit_signal_event", lambda *args, **kwargs: events.append(kwargs))
    monkeypatch.setattr(transitions, "_task_state_path", lambda *args: tmp_path / "meta.json")
    for state in ("blocked", "completed"):
        with pytest.raises(transitions.IllegalTransitionError) as caught:
            transitions._reject_task_transition(state, "accepted", "accept_task_result", "conflict",
                                                arguments={}, task_id="t1")
        assert caught.value.from_status == state
    assert len({event["discriminator"] for event in events}) == 2
