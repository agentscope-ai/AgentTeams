"""Plan writes validate task entries before they reach project state
(#1689).

contracts/task-transitions.json lists the nine task statuses. The project
plan write paths (create_project, plan_dag, plan_loop, start_project and
the main-task plan) used to persist any status string verbatim. An
unknown status has no row in TRANSITIONS, so _assert_transition rejects
every later move and the node can never be acked, submitted, completed or
cancelled.

Covers, through the public projectflow / taskflow entries:

- a status outside the contract is rejected before any state is written,
  naming the node, the attempted value and the allowed set; every plan
  write action behaves the same
- "pending" stays the accepted alias of "planned", and all nine contract
  statuses are accepted
- a plan that carries a node holding an already-persisted unknown status
  must state that node's status explicitly; a contract status repairs it
- a non-object task entry is rejected instead of being dropped from the
  plan
- a non-list dependsOn is rejected instead of raising TypeError out of
  the tool call (or being split into characters)
- TASK_STATUSES is the contract's "states" list
"""

from __future__ import annotations

import importlib.util
import json
import sys
from pathlib import Path
from typing import Any

import pytest


REPO_ROOT = Path(__file__).resolve().parents[3]
MCP_DIR = REPO_ROOT / "plugins" / "teamharness" / "mcp"
CONTRACT = REPO_ROOT / "plugins" / "teamharness" / "contracts" / "task-transitions.json"

# The required fields of every projectflow action that writes a task plan.
_PLAN_ACTIONS = {
    "create_project": {"title": "Repro"},
    "plan_dag": {},
    "plan_loop": {"goal": "g", "stopCondition": "done", "iterationTemplate": "t", "maxIterations": 3},
}

# Spellings that are legal elsewhere (project status, loop status, the
# frontend enum, JSON booleans) but are not task statuses.
_NON_CONTRACT_STATUSES = ["running", "in-progress", " Planned ", "True"]


def _load_server() -> Any:
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_plan_validation_test", MCP_DIR / "server.py"
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(MCP_DIR))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(MCP_DIR))
    return module


@pytest.fixture()
def server(monkeypatch: Any) -> Any:
    for key in (
        "TEAMHARNESS_COORDINATION_URL",
        "AGENTTEAMS_AGENT_ROLE",
        "AGENTTEAMS_WORKER_ROLE",
        "TEAMHARNESS_RUNTIME_CONFIG",
        "AGENTTEAMS_CONTROLLER_URL",
    ):
        monkeypatch.delenv(key, raising=False)
    server = _load_server()
    monkeypatch.setattr(server, "_pull_project", lambda *a, **k: True)
    monkeypatch.setattr(server, "_sync_project", lambda *a, **k: True)
    return server


def _projectflow(server: Any, workspace: Path, action: str, **payload: Any) -> dict[str, Any]:
    """The public MCP entry: a rejected plan is an error payload, never an
    exception out of the tool call."""
    arguments = {"role": "leader", "workspaceDir": str(workspace), "action": action, "payload": payload}
    return json.loads(server.call_tool("projectflow", arguments)["content"][0]["text"])


def _meta_path(workspace: Path, project_id: str) -> Path:
    return workspace / "shared" / "projects" / project_id / "meta.json"


def _write_project(workspace: Path, project_id: str, meta: dict[str, Any]) -> None:
    path = _meta_path(workspace, project_id)
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")


def _node_statuses(result: dict[str, Any]) -> dict[str, str]:
    return {node["task_id"]: node["status"] for node in result["project"]["tasks"]}


def _assert_names_contract_statuses(error: str) -> None:
    for status in ("planned", "prepared", "assigned", "in_progress", "submitted", "completed", "revision", "blocked", "cancelled"):
        assert status in error, f"{status} missing from: {error}"


def test_task_statuses_are_the_contract_states(server: Any) -> None:
    constants = importlib.import_module("mcp.common.constants")
    contract = json.loads(CONTRACT.read_text(encoding="utf-8"))
    assert sorted(constants.TASK_STATUSES) == sorted(contract["states"])


@pytest.mark.parametrize("action", sorted(_PLAN_ACTIONS))
@pytest.mark.parametrize("status", _NON_CONTRACT_STATUSES)
def test_plan_writes_reject_status_outside_contract(server: Any, tmp_path: Path, action: str, status: Any) -> None:
    result = _projectflow(
        server, tmp_path, action, projectId="repro", tasks=[{"taskId": "fe-1", "status": status}], **_PLAN_ACTIONS[action],
    )
    assert result["ok"] is False, result
    assert "fe-1" in result["error"] and f"'{status}'" in result["error"], result["error"]
    _assert_names_contract_statuses(result["error"])
    assert not _meta_path(tmp_path, "repro").exists()


@pytest.mark.parametrize(
    "entry",
    [
        {"taskId": "stage-1", "assignedTo": "@analyst:test", "spec": "Produce requirements.", "status": "running"},
        "build the frontend",
        {"taskId": "stage-1", "assignedTo": "@analyst:test", "spec": "Produce requirements.", "dependsOn": "stage-2"},
    ],
    ids=["status", "non-object", "dependsOn"],
)
def test_start_project_rejects_invalid_entries_before_creating_the_room(
    server: Any, tmp_path: Path, monkeypatch: Any, entry: Any,
) -> None:
    calls: list[str] = []
    monkeypatch.setattr(server, "_roomflow", lambda arguments: calls.append("room") or {"ok": True, "roomId": "!task:test"})
    monkeypatch.setattr(
        server, "_taskflow",
        lambda arguments: calls.append("delegate") or {"ok": True, "task": {"task_id": arguments["payload"]["taskId"]}},
    )
    result = _projectflow(server, tmp_path, "start_project", projectId="stage", tasks=[entry])
    assert result["ok"] is False, result
    if isinstance(entry, dict):
        assert "stage-1" in result["error"], result["error"]
    else:
        assert "object" in result["error"], result["error"]
    assert calls == [], "an invalid plan must fail before any room or delegation side effect"
    assert not _meta_path(tmp_path, "stage").exists()


def test_plan_dag_accepts_every_contract_status(server: Any, tmp_path: Path) -> None:
    contract = json.loads(CONTRACT.read_text(encoding="utf-8"))
    for status in contract["states"]:
        result = _projectflow(server, tmp_path, "plan_dag", projectId="p", tasks=[{"taskId": "a", "status": status}])
        assert result["ok"] is True, (status, result)
        assert _node_statuses(result) == {"a": status}


def test_pending_stays_the_alias_of_planned(server: Any, tmp_path: Path) -> None:
    result = _projectflow(server, tmp_path, "plan_dag", projectId="p", tasks=[{"taskId": "a", "status": "pending"}])
    assert result["ok"] is True, result
    assert _node_statuses(result) == {"a": "planned"}


def test_replan_must_state_status_of_node_holding_unknown_status(server: Any, tmp_path: Path) -> None:
    """A node that received a non-contract status before this check existed
    is not carried forward silently: the replan has to say what the node
    is now, and an explicit contract status repairs it."""
    tasks = [
        {"task_id": "fe-1", "title": "Frontend", "assigned_to": "@dev:test", "depends_on": [], "status": "running"},
        {"task_id": "be-1", "title": "Backend", "assigned_to": "@dev:test", "depends_on": [], "status": "planned"},
    ]
    _write_project(tmp_path, "p", {"project_id": "p", "title": "P", "status": "active", "tasks": tasks})
    stored = _meta_path(tmp_path, "p").read_text(encoding="utf-8")

    carried = _projectflow(server, tmp_path, "plan_dag", projectId="p", tasks=[{"taskId": "be-1"}, {"taskId": "fe-1"}])
    assert carried["ok"] is False, carried
    assert "fe-1" in carried["error"] and "'running'" in carried["error"], carried["error"]
    _assert_names_contract_statuses(carried["error"])
    assert _meta_path(tmp_path, "p").read_text(encoding="utf-8") == stored

    repaired = _projectflow(
        server, tmp_path, "plan_dag", projectId="p", tasks=[{"taskId": "be-1"}, {"taskId": "fe-1", "status": "planned"}],
    )
    assert repaired["ok"] is True, repaired
    assert _node_statuses(repaired) == {"be-1": "planned", "fe-1": "planned"}
    frontend = next(node for node in repaired["project"]["tasks"] if node["task_id"] == "fe-1")
    assert frontend["title"] == "Frontend" and frontend["assigned_to"] == "@dev:test"

    # A replan that does not carry the node replaces the plan as before.
    replaced = _projectflow(server, tmp_path, "plan_dag", projectId="p", tasks=[{"taskId": "be-1"}])
    assert replaced["ok"] is True and _node_statuses(replaced) == {"be-1": "planned"}


@pytest.mark.parametrize("action", sorted(_PLAN_ACTIONS))
def test_plan_writes_reject_non_object_task_entries(server: Any, tmp_path: Path, action: str) -> None:
    result = _projectflow(
        server, tmp_path, action, projectId="repro", tasks=["build the frontend", {"taskId": "be-1"}], **_PLAN_ACTIONS[action],
    )
    assert result["ok"] is False, result
    assert "object" in result["error"], result["error"]
    assert not _meta_path(tmp_path, "repro").exists()


@pytest.mark.parametrize("field", ["dependsOn", "depends_on"])
@pytest.mark.parametrize("value", ["be-1", 5, True])
def test_plan_dag_rejects_non_list_depends_on(server: Any, tmp_path: Path, field: str, value: Any) -> None:
    result = _projectflow(
        server, tmp_path, "plan_dag", projectId="p",
        tasks=[{"taskId": "be-1"}, {"taskId": "fe-1", field: value}],
    )
    assert result["ok"] is False, result
    assert "fe-1" in result["error"] and "dependsOn" in result["error"], result["error"]
    assert not _meta_path(tmp_path, "p").exists()


def test_main_task_plan_rejects_non_list_depends_on(server: Any, tmp_path: Path) -> None:
    """The main-task plan shares _normalize_tasks: a malformed dependsOn is
    an error payload there too, not a TypeError out of the tool call."""
    result = server._taskflow({
        "role": "leader", "workspaceDir": str(tmp_path), "action": "start_task",
        "payload": {
            "taskId": "main-a", "title": "Deliver", "spec": "The original contract.",
            "tasks": [
                {"taskId": "a-1", "assignedTo": "@analyst:test", "spec": "Analyze."},
                {"taskId": "a-2", "assignedTo": "@dev:test", "spec": "Implement.", "dependsOn": 1},
            ],
        },
    })
    assert result["ok"] is False, result
    assert "a-2" in result["error"] and "dependsOn" in result["error"], result["error"]
    assert not (tmp_path / "shared" / "tasks").exists()
