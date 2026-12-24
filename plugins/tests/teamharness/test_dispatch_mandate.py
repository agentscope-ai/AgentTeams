# -*- coding: utf-8 -*-
"""TH-21 Mandate quadruple: dispatch anchored to the policy version.

delegate_task records ``dispatch = {policy_version, basis, actor, scope}``
on the task meta (the taskflow dispatch path). The assigned -> in_progress
resume (ack_task) revalidates the recorded policy version against the
current workspace governance state:

- policy moved since dispatch -> reject with a re-dispatch hint (the
  recorded mandate no longer covers this run; never a silent resume)
- unchanged policy -> proceed
- no dispatch mandate / version-0 baseline (pre-fence) -> legacy
  behavior, never rejected

Follow-up (same-assignee re-anchor): a same-assignee re-delegate whose
residual mandate is missing or stale rewrites the dispatch block under the
current policy without re-notifying or rotating notifyTxn; an unchanged
mandate stays a pure no-op (no task write, no sync, no notification).
"""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


ROOM = "!taskroom:example.test"
WORKER = "@alice:example.test"


def _write_project(workspace: Path, project_id: str, task_id: str) -> None:
    project = {
        "project_id": project_id,
        "title": "Mandate project",
        "status": "active",
        "tasks": [
            {
                "task_id": task_id,
                "title": "Do the thing",
                "assigned_to": WORKER,
                "depends_on": [],
                "status": "planned",
            }
        ],
    }
    server._write_json(workspace / "shared" / "projects" / project_id / "meta.json", project)


def _write_task(workspace: Path, task_id: str, meta: dict[str, Any]) -> None:
    server._write_json(workspace / "shared" / "tasks" / task_id / "meta.json", meta)


def _read_task(workspace: Path, task_id: str) -> dict[str, Any]:
    return server._read_json(workspace / "shared" / "tasks" / task_id / "meta.json")


@pytest.fixture
def side_effects(monkeypatch: pytest.MonkeyPatch) -> None:
    # These tests pass an explicit workspaceDir and assert the governance
    # fingerprint of that directory. Clear a controller-pinned harness root:
    # it wins over a divergent workspaceDir by design (covered by
    # test_harness_workspace_env.py), so keep the file hermetic.
    for key in (
        "AGENTTEAMS_HARNESS_WORKSPACE_DIR",
        "AGENT_WORKSPACE",
        "TEAMHARNESS_WORKSPACE",
    ):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    monkeypatch.setattr(server, "_pull_project", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_pull_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_sync_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_update_project_task", lambda *_a, **_k: True)
    monkeypatch.setattr(
        server, "_validate_assignee_membership", lambda *_a, **_k: {"ok": True}
    )
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *_a, **_k: {
            "sent": True,
            "eventId": "$evt-mandate",
            "roomId": ROOM,
            "assignee": WORKER,
        },
    )


def _delegate(workspace: Path, project_id: str, task_id: str) -> dict[str, Any]:
    arguments = {
        "role": "leader",
        "action": "delegate_task",
        "workspaceDir": str(workspace),
        "payload": {
            "projectId": project_id,
            "taskId": task_id,
            "roomId": ROOM,
            "assignedTo": WORKER,
            "title": "Do the thing",
            "spec": "Do the thing.",
        },
    }
    response = server.call_tool("taskflow", arguments)
    return json.loads(response["content"][0]["text"])


def _ack(workspace: Path, task_id: str) -> dict[str, Any]:
    arguments = {
        "role": "worker",
        "action": "ack_task",
        "workspaceDir": str(workspace),
        "payload": {"taskId": task_id},
    }
    response = server.call_tool("taskflow", arguments)
    return json.loads(response["content"][0]["text"])


def test_delegate_persists_mandate_quadruple(tmp_path, side_effects):
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    result = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert result["ok"] is True, result
    dispatch = result["task"].get("dispatch")
    assert dispatch is not None, sorted(result["task"].keys())
    # The recorded version is the workspace governance state at dispatch.
    assert dispatch["policy_version"] == server.policy_effects.policy_fingerprint(tmp_path)
    assert dispatch["basis"]
    assert dispatch["actor"]
    assert dispatch["scope"]["task_id"] == "mandate-t"
    assert dispatch["scope"]["project_id"] == "mandate-p"
    assert dispatch["scope"]["assigned_to"] == WORKER
    # Persisted on the task meta, not just returned in the response:
    assert _read_task(tmp_path, "mandate-t")["dispatch"] == dispatch


def test_policy_change_blocks_resume_with_re_dispatch_hint(tmp_path, side_effects):
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    delegated = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert delegated["ok"] is True, delegated
    # Governance moves after dispatch:
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is False, acked
    assert "policy" in acked["error"]
    # The hint says how to recover: re-dispatch under the current policy.
    assert "delegate_task" in acked["error"]
    # The task was not resumed:
    assert _read_task(tmp_path, "mandate-t")["status"] == "assigned"


def test_unchanged_policy_allows_resume(tmp_path, side_effects):
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    delegated = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert delegated["ok"] is True, delegated
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is True, acked
    assert _read_task(tmp_path, "mandate-t")["status"] == "in_progress"


def test_legacy_record_without_dispatch_is_compatible(tmp_path, side_effects):
    # A pre-TH-21 record (no dispatch mandate) never revalidates, whatever
    # the governance state is.
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    _write_task(
        tmp_path,
        "mandate-t",
        {
            "task_id": "mandate-t",
            "project_id": "mandate-p",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
            "eventId": "$evt-legacy",
        },
    )
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is True, acked
    assert _read_task(tmp_path, "mandate-t")["status"] == "in_progress"


def test_version_zero_baseline_is_never_rejected(tmp_path, side_effects):
    # The pre-fence baseline (no governance files at dispatch) records
    # policy_version 0 and is never rejected afterwards.
    _write_project(tmp_path, "mandate-p", "mandate-t")
    _write_task(
        tmp_path,
        "mandate-t",
        {
            "task_id": "mandate-t",
            "project_id": "mandate-p",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
            "eventId": "$evt-zero",
            "dispatch": {
                "policy_version": 0,
                "basis": "taskflow.delegate_task",
                "actor": "leader:default",
                "scope": {
                    "task_id": "mandate-t",
                    "project_id": "mandate-p",
                    "assigned_to": WORKER,
                },
            },
        },
    )
    (tmp_path / "SOUL.md").write_text("governance appeared", encoding="utf-8")
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is True, acked
    assert _read_task(tmp_path, "mandate-t")["status"] == "in_progress"


def test_same_assignee_redelegate_reanchors_after_policy_change(
    tmp_path, side_effects, monkeypatch
):
    # TH-21 follow-up: a same-assignee re-delegate must re-anchor a stale
    # mandate (the policy moved since dispatch) instead of returning a
    # silent no-op that leaves ack blocked. No duplicate notification and
    # no notifyTxn rotation; the repaired residual reaches shared storage.
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    sends: list[dict[str, Any]] = []
    syncs: list[dict[str, Any]] = []
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *a, **k: sends.append(k) or {
            "sent": True,
            "eventId": "$evt-reanchor",
            "roomId": ROOM,
            "assignee": WORKER,
        },
    )
    monkeypatch.setattr(server, "_sync_task", lambda *a, **k: syncs.append(k) or True)
    delegated = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert delegated["ok"] is True, delegated
    assert len(sends) == 1
    original = _read_task(tmp_path, "mandate-t")
    txn = original["notifyTxn"]
    event_id = original["eventId"]
    assert original["dispatch"]["policy_version"] == server.policy_effects.policy_fingerprint(tmp_path)
    synced_before = len(syncs)
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    blocked = _ack(tmp_path, "mandate-t")
    assert blocked["ok"] is False, blocked
    for hint in ("same assignee", "reassign to a new assignee", "cancel+redelegate", "delegate_task"):
        assert hint in blocked["error"], blocked["error"]
    repaired = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert repaired["ok"] is True, repaired
    task = _read_task(tmp_path, "mandate-t")
    assert task["dispatch"]["policy_version"] == server.policy_effects.policy_fingerprint(tmp_path)
    assert task["notifyTxn"] == txn
    assert task["eventId"] == event_id
    assert task["status"] == "assigned"
    assert len(sends) == 1  # no duplicate notification
    assert len(syncs) == synced_before + 1  # repaired residual was synced
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is True, acked
    assert _read_task(tmp_path, "mandate-t")["status"] == "in_progress"


def test_same_assignee_redelegate_repairs_missing_mandate(
    tmp_path, side_effects, monkeypatch
):
    # TH-21 follow-up: a residual that never recorded its dispatch mandate
    # (partial write / pre-fence record) is re-anchored by the next
    # same-assignee retry; the existing attempt's notification is reused.
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    sends: list[dict[str, Any]] = []
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *a, **k: sends.append(k) or {
            "sent": True,
            "eventId": "$evt-repair",
            "roomId": ROOM,
            "assignee": WORKER,
        },
    )
    delegated = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert delegated["ok"] is True, delegated
    assert len(sends) == 1
    task = _read_task(tmp_path, "mandate-t")
    txn = task["notifyTxn"]
    event_id = task["eventId"]
    task.pop("dispatch", None)  # residual lacks the mandate
    _write_task(tmp_path, "mandate-t", task)
    repaired = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert repaired["ok"] is True, repaired
    task = _read_task(tmp_path, "mandate-t")
    assert task["dispatch"]["policy_version"] == server.policy_effects.policy_fingerprint(tmp_path)
    assert task["notifyTxn"] == txn
    assert task["eventId"] == event_id
    assert len(sends) == 1
    acked = _ack(tmp_path, "mandate-t")
    assert acked["ok"] is True, acked


def test_same_assignee_redelegate_keeps_unchanged_mandate_a_noop(
    tmp_path, side_effects, monkeypatch
):
    # Unchanged policy + present mandate: the same-assignee re-delegate is
    # the exact pre-existing no-op (no task write, no sync, no notification).
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(tmp_path, "mandate-p", "mandate-t")
    sends: list[dict[str, Any]] = []
    syncs: list[dict[str, Any]] = []
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *a, **k: sends.append(k) or {
            "sent": True,
            "eventId": "$evt-noop",
            "roomId": ROOM,
            "assignee": WORKER,
        },
    )
    monkeypatch.setattr(server, "_sync_task", lambda *a, **k: syncs.append(k) or True)
    delegated = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert delegated["ok"] is True, delegated
    meta_path = tmp_path / "shared" / "tasks" / "mandate-t" / "meta.json"
    before = meta_path.read_bytes()
    before_mtime = meta_path.stat().st_mtime_ns
    synced_before = len(syncs)
    again = _delegate(tmp_path, "mandate-p", "mandate-t")
    assert again["ok"] is True, again
    assert meta_path.read_bytes() == before
    assert meta_path.stat().st_mtime_ns == before_mtime
    assert len(syncs) == synced_before
    assert len(sends) == 1
