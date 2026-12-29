"""Verify authoritative reads before Project operations."""

from __future__ import annotations

import importlib.util
import json
from pathlib import Path
import sys


REPO_ROOT = Path(__file__).resolve().parents[3]
MCP_DIR = REPO_ROOT / "plugins" / "teamharness" / "mcp"


def _load_server() -> object:
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_pull_test",
        MCP_DIR / "server.py",
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(MCP_DIR))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(MCP_DIR))
    return module


def _arguments(workspace: Path, action: str, **payload) -> dict:
    return {
        "workspaceDir": str(workspace),
        "action": action,
        "payload": payload,
    }


def _write_project(workspace: Path, project_id: str, meta: dict) -> None:
    path = workspace / "shared" / "projects" / project_id / "meta.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")


def _write_task(workspace: Path, task_id: str, meta: dict) -> None:
    path = workspace / "shared" / "tasks" / task_id / "meta.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")


class FakeFilesync:
    """Fake for server._filesync that simulates the real mc cp behavior for
    pulls: when a pull path matches a pre-seeded remote file, the remote
    content is written to the local path (exactly what mc cp would do). Other
    actions are recorded and return ok=True."""

    def __init__(self, remote_files: dict[str, dict] | None = None) -> None:
        # remote_files: normalized shared path (e.g. "shared/projects/p1/meta.json")
        # -> meta dict to write locally on pull.
        self.remote_files = remote_files or {}
        self.calls: list[dict] = []

    def __call__(self, arguments: dict):
        self.calls.append(dict(arguments))
        action = arguments.get("action")
        path = str(arguments.get("path") or "").rstrip("/")
        if action == "pull" and path in self.remote_files:
            workspace = Path(arguments.get("workspaceDir") or "")
            local = workspace / path
            local.parent.mkdir(parents=True, exist_ok=True)
            local.write_text(json.dumps(self.remote_files[path], ensure_ascii=False), encoding="utf-8")
        return {"ok": True, "tool": "filesync", "action": action, "path": path}


def test_pull_project_single_file(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {"project_id": "p1", "title": "Old", "status": "active", "tasks": []})

    pulled = server._pull_project(_arguments(workspace, "resolve_project"), "p1")
    assert pulled is True

    # Must be a single-file pull of meta.json, not a directory mirror.
    assert len(fake.calls) == 1
    call = fake.calls[0]
    assert call["action"] == "pull"
    assert call["path"] == "shared/projects/p1/meta.json"


def test_pull_project_rerenders_plan_on_status_change(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync(remote_files={
        "shared/projects/p1/meta.json": {"project_id": "p1", "title": "P1", "status": "paused", "tasks": []},
    })
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})
    plan_path = workspace / "shared" / "projects" / "p1" / "plan.md"
    assert not plan_path.exists()

    server._pull_project(_arguments(workspace, "resolve_project"), "p1")

    assert plan_path.exists()
    text = plan_path.read_text(encoding="utf-8")
    assert "paused" in text


def test_pull_project_no_rerender_when_unchanged(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync(remote_files={
        "shared/projects/p1/meta.json": {"project_id": "p1", "title": "P1", "status": "active", "tasks": [], "plan_type": "dag"},
    })
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": [], "plan_type": "dag"})
    plan_path = workspace / "shared" / "projects" / "p1" / "plan.md"
    plan_path.parent.mkdir(parents=True, exist_ok=True)
    plan_path.write_text("original plan", encoding="utf-8")

    # Same content pulled -> no re-render.
    server._pull_project(_arguments(workspace, "resolve_project"), "p1")

    assert plan_path.read_text(encoding="utf-8") == "original plan"


def test_pull_project_preserves_fields(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync(remote_files={
        # Remote older copy omits the fields the local copy has.
        "shared/projects/p1/meta.json": {"project_id": "p1", "title": "P1", "status": "active", "tasks": []},
    })
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {
        "project_id": "p1", "title": "P1", "status": "active", "tasks": [],
        "reply_route": {"target_session": "!local:server"},
        "source_room_id": "!room:server",
        "team_id": "alpha-team",
    })

    server._pull_project(_arguments(workspace, "resolve_project"), "p1")

    meta = json.loads((workspace / "shared/projects/p1/meta.json").read_text(encoding="utf-8"))
    assert meta["reply_route"] == {"target_session": "!local:server"}
    assert meta["source_room_id"] == "!room:server"
    assert meta["team_id"] == "alpha-team"


def test_pull_project_scalar_fields_survive(tmp_path: Path, monkeypatch) -> None:
    """E1: scalar audit fields (updated_by/updated_at/pause_reason) written by
    the Controller survive the worker's read-modify-write because the worker
    pulls them and then re-writes the whole dict."""
    server = _load_server()
    fake = FakeFilesync(remote_files={
        "shared/projects/p1/meta.json": {
            "project_id": "p1", "title": "P1", "status": "paused", "tasks": [],
            "updated_by": "admin", "updated_at": "2026-08-12T00:00:00Z", "pause_reason": "review",
        },
    })
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    server._pull_project(_arguments(workspace, "resolve_project"), "p1")

    meta = json.loads((workspace / "shared/projects/p1/meta.json").read_text(encoding="utf-8"))
    assert meta["status"] == "paused"
    assert meta["updated_by"] == "admin"
    assert meta["pause_reason"] == "review"


def test_projectflow_read_action_pulls(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    result = server._projectflow(_arguments(workspace, "resolve_project", projectId="p1"))
    assert result.get("ok") is True
    pulls = [c for c in fake.calls if c["action"] == "pull"]
    assert len(pulls) == 1
    assert pulls[0]["path"] == "shared/projects/p1/meta.json"


def test_projectflow_create_excluded(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    result = server._projectflow(_arguments(workspace, "create_project", title="New"))
    assert result.get("ok") is True
    assert [c for c in fake.calls if c["action"] == "pull"] == []


def test_projectflow_taskid_indirect(tmp_path: Path, monkeypatch) -> None:
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t1", {"task_id": "t1", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    # resolve_project may carry only taskId; the entry pull resolves the
    # project via the local task meta.
    result = server._projectflow(_arguments(workspace, "resolve_project", taskId="t1"))
    assert result.get("ok") is True
    pulls = [c for c in fake.calls if c["action"] == "pull"]
    assert len(pulls) == 1
    assert pulls[0]["path"] == "shared/projects/p1/meta.json"


def test_projectflow_plan_loop_pulls(tmp_path: Path, monkeypatch) -> None:
    """plan_loop is a write-type action that also reads the authoritative
    meta.json first; the entry pull must fire for it too (its payload carries
    projectId directly)."""
    server = _load_server()
    fake = FakeFilesync(remote_files={
        "shared/projects/p1/meta.json": {
            "project_id": "p1", "title": "P1", "status": "active",
            "loop": {"goal": "g", "tasks": []},
        },
    })
    monkeypatch.setattr(server, "_filesync", fake)
    # This test isolates pull/plan semantics; durable sync has separate coverage.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {
        "project_id": "p1", "title": "P1", "status": "active",
        "loop": {"goal": "g", "tasks": []},
    })

    result = server._projectflow(_arguments(workspace, "plan_loop", projectId="p1", maxIterations=5, goal="g", stopCondition="done", iterationTemplate="t"))
    assert result.get("ok") is True
    pulls = [c for c in fake.calls if c["action"] == "pull"]
    assert len(pulls) == 1
    assert pulls[0]["path"] == "shared/projects/p1/meta.json"


def test_plan_loop_records_task_id(tmp_path: Path, monkeypatch) -> None:
    """INT-2: plan_loop with a taskId records the task anchor in the loop
    dict (project state, the B side of the B<->C mapping) even without a
    loopId; a call without taskId/loopId adds no fields."""
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)
    # This test isolates pull/plan semantics; durable sync has separate coverage.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t1", {"task_id": "t1", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    result = server._projectflow(_arguments(
        workspace, "plan_loop", projectId="p1", taskId="t1",
        maxIterations=5, goal="g", stopCondition="done", iterationTemplate="t",
    ))
    assert result.get("ok") is True
    assert result["loop"]["task_id"] == "t1"
    assert "loop_id" not in result["loop"]

    meta = json.loads((workspace / "shared" / "projects" / "p1" / "meta.json").read_text(encoding="utf-8"))
    assert meta["loop"]["task_id"] == "t1"


def test_plan_loop_idempotent(tmp_path: Path, monkeypatch) -> None:
    """INT-2: two plan_loop calls with identical arguments produce a
    byte-identical loop dict (history is carried over, never re-appended,
    and the task anchor is stable across re-plans)."""
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)
    # This test isolates pull/plan semantics; durable sync has separate coverage.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t1", {"task_id": "t1", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})
    payload = {
        "projectId": "p1", "taskId": "t1", "maxIterations": 5,
        "goal": "g", "stopCondition": "done", "iterationTemplate": "t",
    }

    first = server._projectflow(_arguments(workspace, "plan_loop", **payload))
    assert first.get("ok") is True
    second = server._projectflow(_arguments(workspace, "plan_loop", **payload))
    assert second.get("ok") is True

    assert first["loop"]["task_id"] == "t1"
    assert json.dumps(first["loop"], ensure_ascii=False, sort_keys=True) == json.dumps(
        second["loop"], ensure_ascii=False, sort_keys=True
    )
    meta = json.loads((workspace / "shared" / "projects" / "p1" / "meta.json").read_text(encoding="utf-8"))
    assert meta["loop"] == second["loop"]


def test_plan_loop_loop_id_mismatch(tmp_path: Path, monkeypatch) -> None:
    """INT-2: a loop already bound to t1 rejects a re-plan pointing at t2
    with the structured loop_id_mismatch error and performs zero writes
    (project state content and mtime untouched)."""
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t2", {"task_id": "t2", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {
        "project_id": "p1", "title": "P1", "status": "active", "tasks": [],
        "plan_type": "loop",
        "loop": {
            "goal": "g", "stop_condition": "done", "iteration_template": "t",
            "max_iterations": 5, "current_iteration": 1, "status": "running",
            "tasks": [], "history": [], "task_id": "t1",
        },
    })
    state_path = workspace / "shared" / "projects" / "p1" / "meta.json"
    before = server._read_json(state_path)

    result = server._projectflow(_arguments(
        workspace, "plan_loop", projectId="p1", taskId="t2",
        maxIterations=5, goal="g", stopCondition="done", iterationTemplate="t",
    ))
    assert result.get("ok") is False
    assert result.get("error") == "loop_id_mismatch"
    assert result.get("crd_task_id") is None
    assert result.get("project_loop_task_id") == "t1"
    assert result.get("task_meta_task_id") == "t2"

    # zero writes by plan_loop: the on-disk state is unchanged in data
    # (the entry pull may normalize formatting, but no value may change;
    # the loop stays bound to t1)
    after = server._read_json(state_path)
    assert after == before
    assert after["loop"]["task_id"] == "t1"


def test_plan_loop_replan_omitted_fields_preserve_anchors(tmp_path: Path, monkeypatch) -> None:
    """INT-2 review round: a re-plan that omits taskId/loopId must keep
    the existing loop anchors instead of silently dropping the loop_id
    anchor that the later reconciler (A<->B check) compares against."""
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)
    # This test isolates pull/plan semantics; durable sync has separate coverage.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t1", {"task_id": "t1", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    first = server._projectflow(_arguments(
        workspace, "plan_loop", projectId="p1", taskId="t1", loopId="loop-1",
        maxIterations=5, goal="g", stopCondition="done", iterationTemplate="t",
    ))
    assert first.get("ok") is True
    assert first["loop"]["task_id"] == "t1"
    assert first["loop"]["loop_id"] == "loop-1"

    # Omitted-field re-plan: only the budget and goal change; neither
    # taskId nor loopId is re-declared.
    second = server._projectflow(_arguments(
        workspace, "plan_loop", projectId="p1",
        maxIterations=8, goal="g2", stopCondition="done", iterationTemplate="t",
    ))
    assert second.get("ok") is True
    # Both anchors survive the re-plan (before the fix, loop_id was dropped).
    assert second["loop"]["task_id"] == "t1"
    assert second["loop"]["loop_id"] == "loop-1"
    assert second["loop"]["max_iterations"] == 8

    meta = json.loads((workspace / "shared" / "projects" / "p1" / "meta.json").read_text(encoding="utf-8"))
    assert meta["loop"]["task_id"] == "t1"
    assert meta["loop"]["loop_id"] == "loop-1"


def test_plan_loop_replan_partial_omission_keeps_both_anchors(tmp_path: Path, monkeypatch) -> None:
    """INT-2 review round: each anchor field falls back independently —
    re-declaring taskId while omitting loopId keeps the recorded loop_id,
    and re-declaring loopId while omitting taskId keeps the recorded
    task_id."""
    server = _load_server()
    fake = FakeFilesync()
    monkeypatch.setattr(server, "_filesync", fake)
    # This test isolates pull/plan semantics; durable sync has separate coverage.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)

    workspace = tmp_path / "agent"
    _write_task(workspace, "t1", {"task_id": "t1", "project_id": "p1", "status": "planned"})
    _write_project(workspace, "p1", {"project_id": "p1", "title": "P1", "status": "active", "tasks": []})

    base = {
        "projectId": "p1", "taskId": "t1", "loopId": "loop-1",
        "maxIterations": 5, "goal": "g", "stopCondition": "done", "iterationTemplate": "t",
    }
    assert server._projectflow(_arguments(workspace, "plan_loop", **base)).get("ok") is True

    # Omit loopId, re-declare taskId -> the recorded loop_id is preserved.
    partial = {k: v for k, v in base.items() if k != "loopId"}
    partial["goal"] = "g-partial"
    second = server._projectflow(_arguments(workspace, "plan_loop", **partial))
    assert second.get("ok") is True
    assert second["loop"]["task_id"] == "t1"
    assert second["loop"]["loop_id"] == "loop-1"

    # Omit taskId, re-declare loopId -> the recorded task_id is preserved.
    partial = {k: v for k, v in base.items() if k != "taskId"}
    partial["goal"] = "g-partial-2"
    third = server._projectflow(_arguments(workspace, "plan_loop", **partial))
    assert third.get("ok") is True
    assert third["loop"]["task_id"] == "t1"
    assert third["loop"]["loop_id"] == "loop-1"


class FailingFilesync(FakeFilesync):
    """Filesync fake that fails pulls — simulates shared storage being
    unreachable, so the authoritative state cannot be refreshed."""

    def __call__(self, arguments: dict):
        self.calls.append(dict(arguments))
        action = arguments.get("action")
        if action == "pull":
            return {"ok": False, "tool": "filesync", "action": action, "error": "storage unreachable"}
        return {"ok": True, "tool": "filesync", "action": action, "path": arguments.get("path")}


def test_projectflow_pull_failure_blocks_pause(tmp_path: Path, monkeypatch) -> None:
    """A mutating projectflow action must fail retryably when the
    authoritative pull fails — proceeding would write back stale state and
    clobber a Controller intervention."""
    server = _load_server()
    fake = FailingFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {
        "project_id": "p1", "title": "P1", "status": "active", "plan_type": "dag", "tasks": [],
    })

    resp = server._projectflow(_arguments(workspace, "pause_project", projectId="p1"))
    assert resp.get("ok") is False
    assert resp.get("retryable") is True
    assert "pull" in resp.get("error", "")

    # The local project state was NOT mutated.
    local = server._read_json(server._project_state_path(_arguments(workspace, "resolve_project"), "p1"))
    assert local["status"] == "active"


def test_projectflow_pull_failure_read_action_tolerated(tmp_path: Path, monkeypatch) -> None:
    """Read actions tolerate a failed pull and serve local state (the pull is
    best-effort for reads) — the retryable failure is only for mutating
    actions."""
    server = _load_server()
    fake = FailingFilesync()
    monkeypatch.setattr(server, "_filesync", fake)

    workspace = tmp_path / "agent"
    _write_project(workspace, "p1", {
        "project_id": "p1", "title": "P1", "status": "active", "plan_type": "dag", "tasks": [],
    })

    resp = server._projectflow(_arguments(workspace, "resolve_project", projectId="p1"))
    assert resp.get("ok") is True
