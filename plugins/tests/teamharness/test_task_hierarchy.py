"""Verify historical records and task-only tool discovery."""
import importlib.util
import sys
from pathlib import Path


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


def test_coordinating_parent_has_no_manual_dispatch_path():
    server = load_server()
    assert "taskflow" not in {tool["name"] for tool in server.list_tools()}
    assert not hasattr(server, "_taskflow")
    assert not hasattr(server, "_projectflow")


def test_role_contract_matches_actual_tool_discovery(monkeypatch):
    import json
    server = load_server()
    contract = Path(__file__).resolve().parents[2] / "teamharness/contracts/team-protocol.json"
    for role in json.loads(contract.read_text())["roles"]:
        monkeypatch.setattr(server, "_runtime_role", lambda: role["role"])
        assert [tool["name"] for tool in server.list_tools()] == role["allowed_tools"], role["role"]
