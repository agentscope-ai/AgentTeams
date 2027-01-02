"""The common MCP surface keeps role/source configuration out of Agent input."""
import json
from pathlib import Path
import sys

sys.path.insert(0,str(Path(__file__).resolve().parents[3]/"teamharness/mcp"))
import server


def test_role_schemas_offer_only_relevant_task_operations(monkeypatch):
    for role,expected in {
        "manager":{"create","get","cancel","files_list","files_read","files_get"},
        "leader":{"persist","recover_review","request_blocker_review","retry_execution","amend","rework","create","plan","get","accept","reject","complete","force_finish","cancel","files_list","files_read","files_get"},
        "worker":{"begin","get","submit","files_list","files_read","files_get","files_put"},
    }.items():
        monkeypatch.setattr(server,"_runtime_role",lambda role=role:role)
        tool=next(tool for tool in server.list_tools() if tool["name"]=="task")
        properties=tool["inputSchema"]["properties"]
        assert set(properties["action"]["enum"])==expected
        assert not {"_nativeSource","role","projectId","roomId","recipient","controllerURL","env","command"}.intersection(properties)
        assert tool["inputSchema"]["additionalProperties"] is False


def test_text_file_window_schema_uses_portable_integer_parameters(monkeypatch):
    monkeypatch.setattr(server, "_runtime_role", lambda: "worker")
    task = next(tool for tool in server.list_tools() if tool["name"] == "task")
    props = task["inputSchema"]["properties"]
    for field in ("offset", "limit"):
        assert props[field]["type"] == "integer"
        assert set(props[field]) <= {"type", "description"}


def test_task_result_is_preserved_and_errors_use_mcp_error_status(monkeypatch):
    monkeypatch.setattr(server,"_runtime_role",lambda:"leader")
    result={"task":{"id":"a","submissionId":"s1"},"review":{"id":"review"},"mainProjection":"pending"}
    calls=[]
    def task(arguments):calls.append(arguments);return result
    monkeypatch.setattr(server,"_task",task)
    arguments={"action":"accept","taskId":"a","submissionId":"s1","note":"Evidence"}
    response=server.call_tool("task",arguments)
    assert json.loads(response["content"][0]["text"])==result and calls==[arguments]
    monkeypatch.setattr(server,"_task",lambda args:{"ok":False,"error":"task_operation_failed"})
    assert server.call_tool("task",arguments)["isError"] is True


def test_only_leader_plan_selects_workbenches(monkeypatch):
    import pytest
    from common import task_cli
    monkeypatch.setattr(task_cli.shutil, "which", lambda _: "/bin/agt")
    assert "workbenches" in task_cli.schema("leader")["inputSchema"]["properties"]
    for role in ["worker", "manager", "remote-member"]:
        assert "workbench" not in json.dumps(task_cli.schema(role))
    args = {"action": "plan", "taskId": "main", "nodes": [{"id": "a"}]}
    argv, _ = task_cli.command(args)
    assert json.loads(argv[argv.index("--json")+1]) == {"nodes": args["nodes"]}
    for labels in ([], ["development"], ["video", "music", "ppt", "ppt"]):
        argv, _ = task_cli.command({**args, "workbenches": labels})
        assert json.loads(argv[argv.index("--json")+1]) == {"nodes": args["nodes"], "workbenches": sorted(set(labels))}
    for invalid in (None, "development", ["unknown"], [{}]):
        with pytest.raises(ValueError, match="workbenches"):
            task_cli.command({**args, "workbenches": invalid})
    with pytest.raises(ValueError, match="unsupported arguments"):
        task_cli.command({"action": "get", "taskId": "main", "workbenches": []})


def test_unknown_role_cannot_invoke_operations_from_supplied_role(monkeypatch):
    monkeypatch.setattr(server, "_runtime_role", lambda: "unknown")
    monkeypatch.setattr(server, "_task", lambda _: (_ for _ in ()).throw(AssertionError("unexpected call")))
    result = server.call_tool("task", {"action": "plan", "role": "leader", "taskId": "existing"})
    assert json.loads(result["content"][0]["text"])["error"] == "forbidden_action"


def test_team_guidance_tracks_cli_requirements_by_role():
    from common import task_cli
    for role in ("leader", "worker", "manager", "remote-member"):
        props = task_cli.schema(role)["inputSchema"]["properties"]
        guidance = props["team"]["description"]
        for action in task_cli.role_actions(role):
            mandatory = task_cli._ACTIONS[action][0]
            if "team" in mandatory:
                assert action in guidance
        if role != "leader":
            assert guidance == task_cli.TASK_SCHEMA["inputSchema"]["properties"]["team"]["description"]
