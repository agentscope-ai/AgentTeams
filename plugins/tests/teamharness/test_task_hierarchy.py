"""Parent tasks and execution dependencies are separate persisted relations."""
import importlib.util
import sys
from pathlib import Path

import pytest


def load_server():
    path = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
    spec = importlib.util.spec_from_file_location("hierarchy_server", path / "server.py")
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(path))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(path))
    return module


def test_parent_survives_replan_and_can_be_cleared():
    server = load_server()
    child = server._normalize_task({"taskId": "p-dev", "parentTaskId": "p-main", "dependsOn": ["p-analysis"]})
    assert child["parent_task_id"] == "p-main"
    assert child["depends_on"] == ["p-analysis"]
    assert server._normalize_task({"taskId": "p-dev"}, child)["parent_task_id"] == "p-main"
    assert "parent_task_id" not in server._normalize_task({"taskId": "p-dev", "parentTaskId": ""}, child)


@pytest.mark.parametrize("plan", ["plan_dag", "plan_loop"])
@pytest.mark.parametrize("field", ["dependsOn", "depends_on"])
def test_replan_can_remove_the_last_prerequisite(tmp_path, monkeypatch, plan, field):
    server = load_server()
    monkeypatch.setattr(server, "_pull_project", lambda *args: True)
    monkeypatch.setattr(server, "_sync_project", lambda *args: True)
    options = {"projectId": "p"}
    if plan == "plan_loop":
        options.update(goal="g", stopCondition="done", iterationTemplate="t", maxIterations=3)
    ready_key = "readyLoopNodes" if plan == "plan_loop" else "readyNodes"

    def replan(*tasks):
        return server._projectflow({
            "workspaceDir": str(tmp_path), "action": plan,
            "payload": {**options, "tasks": list(tasks)},
        })

    first = {"taskId": "p-first"}
    next_task = {"taskId": "p-next"}
    initial = replan(first, {**next_task, field: ["p-first"]})
    assert [t["task_id"] for t in initial[ready_key]] == ["p-first"]
    # Updating another field leaves the prerequisite in force.
    unchanged = replan(first, {**next_task, "title": "Updated"})
    assert [t["task_id"] for t in unchanged[ready_key]] == ["p-first"]

    # Drop the obsolete prerequisite and its edge in the same edit.
    cleared = replan({**next_task, field: []})
    assert cleared["ok"], cleared
    assert [t["task_id"] for t in cleared[ready_key]] == ["p-next"]
    persisted = replan(next_task)[ready_key][0]
    assert persisted["depends_on"] == []
    assert persisted["title"] == "Updated"


def test_invalid_dependency_value_cannot_clear_prerequisites():
    server = load_server()
    previous = {"task_id": "p-next", "depends_on": ["p-first"]}
    assert server._normalize_task({"taskId": "p-next", "dependsOn": None}, previous)["depends_on"] == ["p-first"]
    with pytest.raises(ValueError, match="dependsOn must be a list"):
        server._normalize_task({"taskId": "p-next", "dependsOn": ""}, previous)


def test_parent_validation_and_ready_nodes():
    server = load_server()
    tasks = [
        {"task_id": "p-main", "status": "planned", "depends_on": []},
        {"task_id": "p-a", "status": "planned", "parent_task_id": "p-main", "depends_on": []},
        {"task_id": "p-b", "status": "planned", "parent_task_id": "p-main", "depends_on": ["p-a"]},
    ]
    server._validate_task_graph(tasks)
    assert [t["task_id"] for t in server._ready_nodes({"status": "active", "tasks": tasks})] == ["p-a"]
    tasks[0]["status"] = "completed"
    with pytest.raises(ValueError, match="unfinished subtasks"):
        server._validate_task_graph(tasks)
    tasks[0]["status"] = "planned"
    tasks[0]["parent_task_id"] = "p-b"
    with pytest.raises(ValueError, match="parent cycle"):
        server._validate_task_graph(tasks)
    tasks[0]["parent_task_id"] = "missing"
    with pytest.raises(ValueError, match="unknown parent"):
        server._validate_task_graph(tasks)


def test_legacy_project_migration_preserves_execution_history_and_dependencies():
    path = Path(__file__).resolve().parents[3] / "scripts" / "migrate-task-hierarchy.py"
    spec = importlib.util.spec_from_file_location("migrate_hierarchy", path)
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    original = {"project_id": "p", "title": "完整交付", "status": "active", "tasks": [
        {"task_id": "p-a", "status": "completed", "depends_on": [], "history": [{"action": "accept"}]},
        {"task_id": "p-b", "status": "planned", "depends_on": ["p-a"]},
    ]}
    migrated = migration.migrate_project(original)
    assert migrated["tasks"][0] == {"task_id": "p-main", "title": "完整交付", "assigned_to": "", "depends_on": [], "status": "in_progress"}
    for old, child in zip(original["tasks"], migrated["tasks"][1:]):
        assert child == {**old, "parent_task_id": "p-main"}
    assert migration.migrate_project(migrated) == migrated


def test_coordinating_parent_is_never_delegated(tmp_path, monkeypatch):
    import json
    server = load_server()
    monkeypatch.setattr(server, "_role", lambda arguments: "leader")
    monkeypatch.setattr(server, "_pull_project", lambda *args: True)
    path = tmp_path / "shared/projects/p/meta.json"
    path.parent.mkdir(parents=True)
    path.write_text(json.dumps({"project_id":"p","status":"active","tasks":[{"task_id":"p-main"},{"task_id":"p-child","parent_task_id":"p-main"}]}))
    result = server._taskflow({"workspaceDir":str(tmp_path),"action":"delegate_task","payload":{"projectId":"p","taskId":"p-main","roomId":"!task:test","assignedTo":"worker"}})
    assert result["ok"] is False
    assert "coordinating parent" in result["error"]
    assert not (tmp_path / "shared/tasks/p-main").exists()
