"""Check discovery, direct MCP calls and Project dispatch boundaries."""
import json
from pathlib import Path
import subprocess
import sys

import pytest

MCP = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
sys.path.insert(0, str(MCP))
import server


@pytest.fixture(autouse=True)
def runtime(monkeypatch):
    monkeypatch.delenv("TEAMHARNESS_RUNTIME_CONFIG", raising=False)
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")


def invoke(name, arguments):
    response = server.handle_request({"jsonrpc": "2.0", "id": 1, "method": "tools/call",
                                      "params": {"name": name, "arguments": arguments}})
    return json.loads(response["result"]["content"][0]["text"])


@pytest.mark.parametrize("role", ["worker", "remote-member", "leader", "manager"])
def test_only_common_task_protocol_in_stdio_and_direct_calls(tmp_path, monkeypatch, role):
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", role)
    monkeypatch.setenv("AGENTTEAMS_LEGACY_TASKFLOW", "1")
    assert "taskflow" not in server.TOOL_SCHEMAS
    assert not hasattr(server, "_taskflow")
    actions = ["start_task", "delegate_task", "ack_task", "submit_task", "check_task",
               "cancel_task", "report_progress", "checkpoint_task", "request_attention",
               "review_task", "advance_task", "accept_task_result", "complete_task"]
    requests = [{"id": 1, "method": "tools/list"}]
    for action in actions:
        requests.append({"id": len(requests) + 1, "method": "tools/call", "params": {
            "name": "taskflow", "arguments": {
                "action": action, "role": "leader", "workspaceDir": str(tmp_path),
                "payload": {"taskId": "example", "projectId": "existing"},
            },
        }})
    proc = subprocess.run([sys.executable, str(MCP / "server.py")], cwd=tmp_path, check=True,
                          input="".join(json.dumps(request) + "\n" for request in requests),
                          capture_output=True, text=True, timeout=20)
    results = [json.loads(line)["result"] for line in proc.stdout.splitlines()]
    assert len(results) == len(requests)
    names = {tool["name"] for tool in results[0]["tools"]}
    assert "task" in names and "taskflow" not in names
    if role in {"worker", "remote-member"}:
        assert names == {"health", "filesync", "artifact", "task"}
        for name in ("projectflow", "build_review_context", "roomflow", "message"):
            assert invoke(name, {"role": "leader", "action": "create_project",
                                 "workspaceDir": str(tmp_path)})["error"] == "forbidden_tool"
    for result in results[1:]:
        assert json.loads(result["content"][0]["text"])["error"] == "unknown_tool"
    assert not list(tmp_path.iterdir())


@pytest.mark.parametrize("action", ["start_project", "advance_project", "create_quick_project", "create_project"])
def test_project_dispatch_rejected_before_any_io(tmp_path, monkeypatch, action):
    def unexpected(*args, **kwargs):
        pytest.fail("retired Project dispatch performed IO")
    for name in ("_pull_project", "_sync_project", "_roomflow", "_write_json"):
        monkeypatch.setattr(server, name, unexpected)
    actions = server.TOOL_SCHEMAS["projectflow"]["inputSchema"]["properties"]["action"]["enum"]
    assert not set(actions).intersection({"start_project", "advance_project", "create_quick_project"})
    result = invoke("projectflow", {"action": action, "workspaceDir": str(tmp_path),
                                    "payload": {"projectId": "stage", "dispatchMode": "automatic"}})
    assert not result["ok"] and "retired" in result["error"]
    assert not list(tmp_path.iterdir())


def test_automatic_project_never_partially_accepts_before_dispatch(tmp_path, monkeypatch):
    monkeypatch.setattr(server, "_pull_project", lambda *a: True)
    project = tmp_path / "shared/projects/stage/meta.json"
    server._write_json(project, {"project_id": "stage", "dispatch_mode": "automatic",
                                 "status": "active", "tasks": [{"task_id": "work", "status": "submitted"}]})
    before = project.read_bytes()
    result = invoke("projectflow", {"action": "accept_task_result", "workspaceDir": str(tmp_path),
                                    "payload": {"projectId": "stage", "taskId": "work", "accepted": True}})
    assert not result["ok"] and "retired" in result["error"]
    assert project.read_bytes() == before and not (tmp_path / "shared/tasks").exists()


def test_rejected_dag_replan_preserves_existing_project(tmp_path, monkeypatch):
    monkeypatch.setattr(server, "_pull_project", lambda *a: True)
    monkeypatch.setattr(server, "_sync_project", lambda *a, **kw: True)
    tasks = [{"taskId": "build", "parentTaskId": "group"},
             {"taskId": "test", "parentTaskId": "group", "dependsOn": ["build"]}, {"taskId": "group"}]
    args = {"workspaceDir": str(tmp_path), "payload": {"projectId": "stage", "tasks": tasks}}
    assert invoke("projectflow", {**args, "action": "create_project"})["ok"]
    path = tmp_path / "shared/projects/stage/meta.json"
    before = path.read_bytes()
    assert [t["depends_on"] for t in json.loads(before)["tasks"]] == [[], ["build"], []]
    tasks[0]["dependsOn"] = ["group"]
    result = invoke("projectflow", {**args, "action": "plan_dag"})
    assert not result["ok"] and "cycle" in result["error"]
    assert path.read_bytes() == before


def test_report_arguments_are_preserved_without_overriding_explicit_payload():
    from mcp.common.payload import _payload
    assert _payload({"report": "Final evidence"})["report"] == "Final evidence"
    assert _payload({"report": "outer", "payload": {"report": "inner"}})["report"] == "inner"


@pytest.mark.parametrize("role", ["worker", "standalone", "remote-member"])
def test_worker_cannot_call_unlisted_task_actions(monkeypatch, role):
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", role)
    monkeypatch.setattr(server, "_task", lambda args: pytest.fail("unexpected CLI call"))
    assert {tool["name"] for tool in server.list_tools()} == {"health", "filesync", "artifact", "task"}
    for action in ("plan", "create", "cancel", "accept", "force_finish", "submit_task"):
        assert invoke("task", {"action": action, "role": "leader"})["error"] == "forbidden_action"
