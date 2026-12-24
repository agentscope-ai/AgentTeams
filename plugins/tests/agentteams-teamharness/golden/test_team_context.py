"""P9 minimal team-context snapshot tests (70 号 §4).

Covers the renderer shape, the stale-snapshot invalidation notice, the 2KB
budget, the monotonic version and the env gate. The adapter only injects the
block when TEAMHARNESS_TEAM_CONTEXT=1, so the default behaviour is unchanged.
"""

import importlib.util
import sys
from pathlib import Path

MODULE_PATH = Path(__file__).resolve().parents[4] / "plugins/agentteams-teamharness/adapters/qwenpaw/team_context.py"


def _load():
    spec = importlib.util.spec_from_file_location("team_context_under_test", MODULE_PATH)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


def test_disabled_by_default(monkeypatch):
    monkeypatch.delenv("TEAMHARNESS_TEAM_CONTEXT", raising=False)
    tc = _load()
    assert tc.enabled() is False


def test_enabled_flag(monkeypatch):
    tc = _load()
    for value in ("1", "true", "YES", "on"):
        monkeypatch.setenv("TEAMHARNESS_TEAM_CONTEXT", value)
        assert tc.enabled() is True
    monkeypatch.setenv("TEAMHARNESS_TEAM_CONTEXT", "0")
    assert tc.enabled() is False


def test_empty_snapshot_renders_nothing():
    tc = _load()
    assert tc.render() == ""


def test_snapshot_shape_and_version(monkeypatch):
    monkeypatch.setenv("TEAMHARNESS_TEAM_CONTEXT", "1")
    tc = _load()
    tc.reset()
    assert tc.record_tool_result("taskflow", {"ok": True, "task": {"task_id": "t1", "status": "in_progress", "assigned_to": "@w:mx", "team": "teamA"}})
    tc.record_tool_result("checklist", {"done": 2, "total": 5})
    tc.record_tool_result("attention", {"pending": 1})
    text = tc.render()
    assert text.startswith('<team-context version="3"')
    assert "team: teamA" in text
    assert "task: t1 status=in_progress assignee=@w:mx" in text
    assert "checklist: 2/5" in text
    assert "attention: 1 pending" in text
    assert tc.STALE_NOTICE in text
    assert text.rstrip().endswith("</team-context>")


def test_unchanged_values_do_not_bump_version():
    tc = _load()
    tc.reset()
    payload = {"task": {"task_id": "t1", "status": "in_progress"}}
    tc.record_tool_result("taskflow", payload)
    version = tc.snapshot().version
    tc.record_tool_result("taskflow", payload)
    assert tc.snapshot().version == version


def test_unknown_tool_and_bad_payload_ignored():
    tc = _load()
    tc.reset()
    assert tc.record_tool_result("filesync", {"ok": True}) is False
    assert tc.record_tool_result("taskflow", "{not json") is False
    assert tc.render() == ""


def test_budget_is_capped():
    tc = _load()
    tc.reset()
    for index in range(20):
        tc.record_note("note " + str(index) + " " + "x" * 400)
    text = tc.render()
    assert len(text.encode("utf-8")) <= tc.MAX_BYTES
    assert tc.STALE_NOTICE in text


def test_notes_are_trimmed_but_notice_kept():
    tc = _load()
    tc.reset()
    for index in range(8):
        tc.record_note("note-" + str(index))
    text = tc.render()
    assert text.count("note: ") <= 5
    assert tc.STALE_NOTICE in text


def test_reset_clears_state():
    tc = _load()
    tc.reset()
    tc.record_tool_result("taskflow", {"task": {"task_id": "t1"}})
    tc.reset()
    assert tc.render() == ""
    assert tc.snapshot().version == 0
