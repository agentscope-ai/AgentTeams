"""b2 (L2 deliverable filesync): submit_task synchronizes the task workspace.

The Controller-native task layout (agentteams-controller/cmd/agt/task_begin_cmd.go:78-85)
puts generated files under `shared/tasks/<task-id>/workspace` with scratch in
`workspace/.scratch`.  The shared-storage submit path must mirror that whole
tree even when the Worker declares no deliverables, and must refuse to submit
when the tree cannot be mirrored faithfully.
"""
from __future__ import annotations

import json
from pathlib import Path
import sys

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "teamharness" / "mcp"))

import server
from mcp.artifact import sync


def _workspace(tmp_path: Path, task_id: str = "t1") -> Path:
    return tmp_path / "shared" / "tasks" / task_id / "workspace"


def _write(path: Path, data: bytes = b"x") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return path


def _tool_payload(name: str, arguments: dict) -> dict:
    return json.loads(server.call_tool(name, arguments)["content"][0]["text"])


def _write_project_and_task(tmp_path: Path, task_id: str = "t1", project_id: str = "p1") -> None:
    server._write_json(tmp_path / "shared" / "projects" / project_id / "meta.json", {
        "project_id": project_id,
        "status": "active",
        "tasks": [{"task_id": task_id, "status": "in_progress"}],
    })
    server._write_json(tmp_path / "shared" / "tasks" / task_id / "meta.json", {
        "task_id": task_id,
        "project_id": project_id,
        "status": "in_progress",
        "assigned_to": "alice",
    })


def _submit(tmp_path: Path, task_id: str = "t1", **overrides) -> dict:
    payload = {"taskId": task_id, "status": "SUCCESS", "summary": "done", "deliverables": []}
    payload.update(overrides)
    return _tool_payload("taskflow", {
        "role": "worker",
        "action": "submit_task",
        "workspaceDir": str(tmp_path),
        "payload": payload,
    })


@pytest.fixture(autouse=True)
def _runtime(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "alice")
    monkeypatch.delenv("TEAMHARNESS_RUNTIME_CONFIG", raising=False)
    monkeypatch.setattr(server, "_pull_project", lambda *args, **kwargs: True)
    monkeypatch.setattr(server, "_pull_task", lambda *args, **kwargs: True)
    monkeypatch.setattr(server, "_update_project_task", lambda *args, **kwargs: True)
    monkeypatch.setattr(server, "_publish_task_artifacts", lambda *args, **kwargs: [])
    monkeypatch.setattr(server, "_task_completion_notification", lambda *args, **kwargs: {"sent": True})


def _capture_sync(monkeypatch: pytest.MonkeyPatch) -> dict:
    captured: dict = {}

    def fake_sync(*args, **kwargs):
        captured.update(kwargs)
        return True

    monkeypatch.setattr(server, "_sync_task", fake_sync)
    return captured


# -- the validation plan -----------------------------------------------------


def test_plan_absent_workspace_needs_no_sync(tmp_path: Path) -> None:
    assert sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1") == (0, None)


def test_plan_counts_regular_files_and_ignores_scratch(tmp_path: Path) -> None:
    workspace = _workspace(tmp_path)
    _write(workspace / "report.md", b"result")
    _write(workspace / "sub" / "evidence.log", b"log")
    _write(workspace / ".scratch" / "tmp.bin", b"tmp")
    assert sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1") == (2, None)


def test_plan_rejects_a_workspace_that_is_not_a_directory(tmp_path: Path) -> None:
    workspace = _workspace(tmp_path)
    workspace.parent.mkdir(parents=True, exist_ok=True)
    workspace.write_text("not a directory")
    count, error = sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1")
    assert count == 0 and "not a directory" in error


def test_plan_rejects_symbolic_links_in_the_workspace(tmp_path: Path) -> None:
    workspace = _workspace(tmp_path)
    target = tmp_path / "outside.txt"
    target.write_text("secret")
    workspace.mkdir(parents=True)
    (workspace / "linked.txt").symlink_to(target)
    count, error = sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1")
    assert count == 0 and "symbolic link" in error


def test_plan_rejects_a_redirected_workspace(tmp_path: Path) -> None:
    task_directory = tmp_path / "shared" / "tasks" / "t1"
    task_directory.mkdir(parents=True)
    outside = tmp_path / "other"
    outside.mkdir(parents=True)
    (task_directory / "workspace").symlink_to(outside, target_is_directory=True)
    count, error = sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1")
    assert count == 0 and "redirected" in error


def test_plan_enforces_the_file_size_and_count_bounds(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    workspace = _workspace(tmp_path)
    big = _write(workspace / "big.bin")
    with big.open("r+b") as handle:
        handle.truncate(sync._TASK_WORKSPACE_MAX_FILE_BYTES + 1)  # sparse file
    count, error = sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1")
    assert count == 0 and "automatic-sync limit" in error
    big.unlink()
    monkeypatch.setattr(sync, "_TASK_WORKSPACE_MAX_FILES", 2)
    for index in range(3):
        _write(workspace / f"f{index}.txt")
    _count, error = sync._task_workspace_plan({"workspaceDir": str(tmp_path)}, "t1")
    assert "more than 2 files" in error


# -- the filesync surface ----------------------------------------------------


def test_workspace_push_is_one_directory_mirror_with_scratch_excluded(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    calls: list[dict] = []
    monkeypatch.setattr(server, "_filesync", lambda arguments: calls.append(dict(arguments)) or {"ok": True})
    assert sync._push_task_workspace({"workspaceDir": str(tmp_path)}, "t1") is True
    assert calls == [{
        "workspaceDir": str(tmp_path),
        "action": "push",
        "path": "shared/tasks/t1/workspace/",
        "exclude": [".scratch/*"],
    }]


def test_list_mode_pushes_declared_files_then_the_workspace(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    calls: list[tuple[str, str]] = []
    monkeypatch.setattr(
        server, "_filesync",
        lambda arguments: calls.append((arguments["action"], arguments["path"])) or {"ok": True},
    )
    assert sync._push_task_files(
        {"workspaceDir": str(tmp_path)},
        "t1",
        ["spec.md", "base/"],
        ["shared/tasks/t1/out.md"],
        sync_workspace=True,
    ) is True
    assert calls == [
        ("push", "shared/tasks/t1/out.md"),
        ("stat", "shared/tasks/t1/out.md"),
        ("push", "shared/tasks/t1/workspace/"),
    ]


def test_task_directory_mirror_also_excludes_workspace_scratch(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    calls: list[dict] = []
    monkeypatch.setattr(server, "_filesync", lambda arguments: calls.append(dict(arguments)) or {"ok": True})
    assert sync._push_task_files({"workspaceDir": str(tmp_path)}, "t1", ["spec.md", "base/"], None) is True
    assert calls[0]["path"] == "shared/tasks/t1"
    assert calls[0]["exclude"] == ["spec.md", "base/", "meta.json", "workspace/.scratch/*"]


# -- submit_task wiring ------------------------------------------------------


def test_submit_syncs_workspace_files_without_any_declared_deliverables(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _write_project_and_task(tmp_path)
    _write(_workspace(tmp_path) / "report.md", b"result")
    _write(_workspace(tmp_path) / "raw" / "trace.log", b"trace")
    captured = _capture_sync(monkeypatch)

    result = _submit(tmp_path)

    assert result["ok"] is True
    assert result["synced"] is True
    assert captured.get("sync_workspace") is True
    assert result["workspaceSync"] == {"mode": "auto", "files": 2}


def test_submit_without_a_workspace_keeps_the_legacy_sync_shape(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _write_project_and_task(tmp_path)
    captured = _capture_sync(monkeypatch)

    result = _submit(tmp_path)

    assert result["ok"] is True
    assert captured.get("sync_workspace") is False
    assert "workspaceSync" not in result


def test_submit_refuses_a_workspace_it_cannot_mirror_and_persists_nothing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _write_project_and_task(tmp_path)
    workspace = _workspace(tmp_path)
    target = tmp_path / "outside.txt"
    target.write_text("secret")
    workspace.mkdir(parents=True)
    (workspace / "linked.txt").symlink_to(target)
    meta_path = tmp_path / "shared" / "tasks" / "t1" / "meta.json"
    before = meta_path.read_bytes()

    result = _submit(tmp_path)

    assert result["ok"] is False
    assert result["errorCode"] == "workspace_sync_invalid"
    assert result["retryable"] is True
    assert result["statePersisted"] is False
    assert "symbolic link" in result["error"]
    assert meta_path.read_bytes() == before
    assert not (tmp_path / "shared" / "tasks" / "t1" / "result.md").exists()


def test_resubmit_retry_still_requests_the_workspace_sync(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _write_project_and_task(tmp_path)
    _capture_sync(monkeypatch)
    assert _submit(tmp_path)["ok"] is True
    _write(_workspace(tmp_path) / "late.md", b"late")
    captured = _capture_sync(monkeypatch)
    retried = _submit(tmp_path)
    assert retried["ok"] is True
    assert retried["reused"] is True
    assert captured.get("sync_workspace") is True
    assert retried["workspaceSync"] == {"mode": "auto", "files": 1}
