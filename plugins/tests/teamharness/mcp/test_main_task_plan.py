"""Upgrade coverage for plans persisted before TaskFlow retirement."""

import json
from pathlib import Path
import sys

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "teamharness/mcp"))
import server


@pytest.mark.parametrize("parent", [
    {"projectId": "missing-project"}, {"mainTaskId": "main-a"}, {"mainTaskId": "missing-main"},
])
def test_no_standalone_delegation_or_managed_plan_bypass(plan, parent):
    args, rooms = plan
    root = Path(args["workspaceDir"]) / "shared/tasks"
    path = root / "main-a/meta.json"
    server._write_json(path, {**json.loads(path.read_text()), "task_plan": {"nodes": []}})
    before = path.read_bytes()
    result = invoke({**args, "action": "delegate_task", "payload": {
        **parent, "taskId": "analysis-a", "assignedTo": "@analyst:test",
        "roomId": "!main-a:test", "spec": "Separate work", "decisionClass": "r3",
    }})
    assert not result["ok"] and not rooms
    assert not (root / "analysis-a").exists() and path.read_bytes() == before


@pytest.fixture
def plan(tmp_path, monkeypatch):
    for key in (
        "TEAMHARNESS_COORDINATION_URL",
        "AGENTTEAMS_AGENT_ROLE",
        "AGENTTEAMS_WORKER_ROLE",
        "TEAMHARNESS_RUNTIME_CONFIG",
        "AGENTTEAMS_CONTROLLER_URL",
    ):
        monkeypatch.delenv(key, raising=False)
    def sync_task(arguments, task_id, **kwargs):
        # The live Controller advances the parent after the child's durable ACK.
        path = Path(arguments["workspaceDir"]) / "shared/tasks" / task_id / "meta.json"
        task = json.loads(path.read_text()) if path.exists() else {}
        if task.get("main_task_id") and task.get("status") == "in_progress":
            parent = path.parent.parent / task["main_task_id"] / "meta.json"
            main = json.loads(parent.read_text())
            if main["status"] == "assigned":
                main["status"] = "in_progress"
                parent.write_text(json.dumps(main))
        return True

    monkeypatch.setattr(server, "_sync_task", sync_task)
    monkeypatch.setattr(server, "_pull_task", lambda *a, **k: True)
    monkeypatch.setattr(server, "_sync_project", lambda *a, **k: True)
    monkeypatch.setattr(server, "_pull_project", lambda *a, **k: True)
    calls = []
    monkeypatch.setattr(
        server,
        "_roomflow",
        lambda a: calls.append(a)
        or {"ok": True, "roomId": "!" + a["payload"]["taskId"] + ":test"},
    )
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *a, **k: {"sent": True, "eventId": "$" + k["task_id"]},
    )
    monkeypatch.setattr(
        server, "_validate_assignee_membership", lambda *a: {"ok": True}
    )
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test")
    route = {"channel": "matrix", "target_session": "!source:test", "target_user": "@human:test"}
    args = {
        "role": "leader",
        "workspaceDir": str(tmp_path),
        "action": "advance_task",
        "payload": {"mainTaskId": "main-a", "replyRoute": route},
    }
    server._write_json(tmp_path / "shared/tasks/main-a/meta.json", {
        "task_id": "main-a", "task_kind": "main", "status": "planned",
        "team_id": "alpha", "room_id": "!main-a:test", "source_room_id": "!source:test",
        "requester": "@human:test", "reply_route": route,
        "plan_type": "dag", "dispatch_mode": "automatic",
        "tasks": [
            {"task_id": "analysis-a", "parent_task_id": "main-a", "task_kind": "execution",
             "title": "Analyze", "assigned_to": "@analyst:test", "status": "planned", "depends_on": [],
             "spec": "# Original request\nPreserve the original contract.\n\n# Your assignment\nAnalyze."},
            {"task_id": "dev-a", "parent_task_id": "main-a", "task_kind": "execution",
             "title": "Develop", "assigned_to": "@dev:test", "status": "planned", "depends_on": ["analysis-a"],
             "spec": "Implement."},
        ],
    })
    return args, calls


def invoke(args):
    return json.loads(server.call_tool("taskflow", args)["content"][0]["text"])


def test_native_completion_schema_advertises_the_required_report():
    properties = server._tool_schema("taskflow")["inputSchema"]["properties"]
    assert properties["report"]["type"] == "string"
    assert "complete_task" in properties["report"]["description"]


def test_existing_main_task_advances_without_any_project(plan):
    args, rooms = plan
    result = invoke(args)
    assert result["ok"], json.dumps(result, ensure_ascii=False)
    root = Path(args["workspaceDir"]) / "shared"
    assert not (root / "projects").exists()
    main = json.loads((root / "tasks/main-a/meta.json").read_text())
    child = json.loads((root / "tasks/analysis-a/meta.json").read_text())
    assert main["task_id"] == "main-a" and main["status"] == "assigned"
    assert not main.get("project_id") and not child.get("project_id")
    assert child["main_task_id"] == child["parent_task_id"] == "main-a"
    assert child["task_kind"] == "execution" and child["team_id"] == "alpha"
    assert child["status"] == "assigned" and main["source_room_id"] == "!source:test"
    assert (
        "Original contract" not in (root / "tasks/analysis-a/spec.md").read_text()
    )  # No invented contract.
    assert (
        "Preserve the original contract."
        in (root / "tasks/analysis-a/spec.md").read_text()
    )
    assert not (root / "tasks/dev-a/meta.json").exists()
    assert not rooms


@pytest.mark.parametrize("role", ["leader", "worker", "remote-member", "manager"])
def test_only_task_is_discovered_by_default(plan, monkeypatch, role):
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", role)
    monkeypatch.delenv("AGENTTEAMS_LEGACY_TASKFLOW", raising=False)
    names = {tool["name"] for tool in server.list_tools()}
    assert "task" in names and "taskflow" not in names
    monkeypatch.setenv("AGENTTEAMS_LEGACY_TASKFLOW", "1")
    legacy = [tool for tool in server.list_tools() if tool["name"] == "taskflow"]
    assert bool(legacy) == (role != "manager")
    if legacy:
        assert "start_task" not in legacy[0]["inputSchema"]["properties"]["action"]["enum"]


@pytest.mark.parametrize("task_id", ["main-a", "new-request"])
def test_retired_creation_cannot_overwrite_existing_or_create_new_tasks(plan, task_id, monkeypatch):
    args, rooms = plan
    monkeypatch.setenv("AGENTTEAMS_LEGACY_TASKFLOW", "1")
    root = Path(args["workspaceDir"]) / "shared/tasks"
    before = (root / "main-a/meta.json").read_bytes()
    result = invoke({**args, "action": "start_task",
                     "payload": {"taskId": task_id, "spec": "new work", "tasks": [
                         {"taskId": "child", "spec": "work", "assignedTo": "@dev:test"}]}})
    assert not result["ok"] and "retired" in result["error"]
    assert not rooms and sorted(p.name for p in root.iterdir()) == ["main-a"]
    assert (root / "main-a/meta.json").read_bytes() == before


def test_main_task_retry_preserves_assignments_and_uses_same_room(plan):
    args, rooms = plan
    assert invoke(args)["ok"]
    root = Path(args["workspaceDir"]) / "shared/tasks"
    before = (root / "analysis-a/meta.json").read_bytes()
    result = invoke(args)
    assert result["ok"] and not result["assignments"], result
    assert not rooms and (root / "analysis-a/meta.json").read_bytes() == before


def test_main_task_cannot_close_with_unaccepted_children(plan):
    args, _ = plan
    assert invoke(args)["ok"]
    mainpath = Path(args["workspaceDir"]) / "shared/tasks/main-a/meta.json"
    before = mainpath.read_bytes()
    result = invoke(
        {
            **args,
            "action": "complete_task",
            "payload": {"taskId": "main-a", "report": "Not finished"},
        }
    )
    assert not result["ok"] and mainpath.read_bytes() == before


@pytest.mark.parametrize("failure", ["sync", "io", "persistent", "cold"])
def test_completed_main_retries_project_sync_without_resending(plan, monkeypatch, failure):
    args, _ = plan
    root = Path(args["workspaceDir"]) / "shared"
    main = root / "tasks/main-a/meta.json"
    child = root / "tasks/build/meta.json"
    project = root / "projects/p/meta.json"
    server._write_json(main, {
        "task_kind": "main", "task_id": "main-a", "status": "in_progress",
        "project_id": "p", "reply_route": args["payload"]["replyRoute"],
        "tasks": [{"task_id": "build", "status": "completed"}],
    })
    server._write_json(child, {"task_id": "build", "main_task_id": "main-a", "status": "completed"})
    child.with_name("result.md").write_text("Output")
    remote = {"project_id": "p", "status": "active",
              "tasks": [{"task_id": "main-a", "status": "in_progress"}]}
    server._write_json(project, remote)
    sends, writes, attempts = [], [], []

    def pull(arguments, project_id):
        server._write_json(project, remote)
        return True

    def sync(arguments, project_id, **kwargs):
        attempts.append(kwargs["task_update"])
        if failure == "persistent" or len(attempts) == 1:
            if failure == "io":
                raise OSError("project storage unavailable")
            return False
        remote.update(json.loads(project.read_text()))
        return True

    monkeypatch.setattr(server, "_pull_project", pull)
    monkeypatch.setattr(server, "_sync_project", sync)
    monkeypatch.setattr(server, "_sync_task", lambda a, key: writes.append(key) or True)
    monkeypatch.setattr(server, "_message", lambda a: sends.append(a) or {"ok": True, "messageId": "$final"})
    request = {**args, "action": "complete_task", "payload": {"taskId": "main-a", "report": "Ready"}}
    first = invoke(request)
    assert not first["ok"] and first["retryable"] and first["statePersisted"]
    assert not first["synced"] and not first["projectSynced"]
    assert first["requesterNotification"]["eventId"] == "$final"
    assert json.loads(main.read_text())["status"] == "completed"
    assert remote["tasks"][0]["status"] == "in_progress"
    before = main.read_bytes(), len(writes)
    if failure == "cold":
        project.unlink()
    assert not invoke({**request, "payload": {"taskId": "main-a", "report": "Changed"}})["ok"]
    again = invoke(request)
    assert again["requesterNotification"]["reused"]
    if failure == "persistent":
        assert not again["ok"] and again["retryable"]
        assert remote["tasks"][0]["status"] == "in_progress"
    else:
        assert again["ok"] and again["projectSynced"]
        assert remote["tasks"][0]["status"] == "completed"
    assert (main.read_bytes(), len(writes)) == before
    assert len(sends) == 1
    assert attempts == [("main-a", {"status": "completed"})] * 2


def test_two_main_tasks_in_one_project_have_separate_rooms_and_lifecycles(plan):
    args, rooms = plan
    root = Path(args["workspaceDir"]) / "shared/tasks"
    saved = json.loads((root / "main-a/meta.json").read_text())
    saved["project_id"] = "p"
    server._write_json(root / "main-a/meta.json", saved)
    second = {**saved, "task_id": "main-b", "room_id": "!main-b:test",
              "tasks": [{**saved["tasks"][0], "task_id": "dev-b", "parent_task_id": "main-b"}]}
    server._write_json(root / "main-b/meta.json", second)
    project = root.parent / "projects/p/meta.json"
    server._write_json(project, {"project_id": "p", "status": "active",
                                 "tasks": [{"task_id": "main-a"}, {"task_id": "main-b"}]})
    before = project.read_bytes()
    assert invoke(args)["ok"]
    assert json.loads((root / "main-b/meta.json").read_text()) == second
    assert invoke({**args, "payload": {"mainTaskId": "main-b"}})["ok"]
    for child, main in (("analysis-a", "main-a"), ("dev-b", "main-b")):
        assert json.loads((root / child / "meta.json").read_text())["main_task_id"] == main
        assert json.loads((root / main / "meta.json").read_text())["room_id"] == f"!{main}:test"
    assert not rooms and project.read_bytes() == before


@pytest.mark.parametrize("scenario", ["race", "interrupted", "cancelled", "healthy"])
def test_main_report_matches_the_winning_completion(plan, tmp_path, monkeypatch, scenario):
    from copy import deepcopy
    from mcp.artifact import sync

    args, _ = plan
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    main = {"task_kind": "main", "task_id": "main-a", "status": "in_progress",
            "reply_route": args["payload"]["replyRoute"],
            "tasks": [{"task_id": "build", "status": "completed"}]}
    child = {"task_id": "build", "main_task_id": "main-a", "status": "completed"}
    writes, notices, commits = [], [], []

    def complete(name):
        return invoke({**args, "workspaceDir": str(tmp_path / name), "action": "complete_task",
                       "payload": {"taskId": "main-a", "report": name}})

    def pull(arguments, key):
        path = Path(arguments["workspaceDir"]) / "shared/tasks" / key / "meta.json"
        server._write_json(path, main if key == "main-a" else child)
        if key == "build":
            path.with_name("result.md").write_text("Output")
        return True

    def read(arguments, key):
        snapshot = deepcopy(main), str(len(commits)), None
        if not commits and Path(arguments["workspaceDir"]).name == "first":
            if scenario == "race":
                assert complete("winner")["ok"]
            if scenario == "cancelled":
                main["status"] = "cancelled"
                commits.append("cancelled")
        return snapshot

    def commit(key, body, etag, team):
        if etag != str(len(commits)):
            return {"conflict": True}
        main.update(deepcopy(body))
        commits.append(body["status"])
        return {"ok": True}

    def push(arguments, key, **kwargs):
        path = Path(arguments["workspaceDir"]) / "shared/tasks" / key / "result.md"
        writes.append(path.read_text().strip())
        return scenario != "interrupted" or len(writes) > 1

    monkeypatch.setattr(server, "_pull_task", pull)
    monkeypatch.setattr(server, "_message", lambda a: notices.append(a["message"].strip().splitlines()[-1])
                        or {"ok": True, "messageId": "$receipt"})
    monkeypatch.setattr(sync, "_remote_meta_consistent_read", read)
    monkeypatch.setattr(sync, "_commit_task_meta", commit)
    monkeypatch.setattr(sync, "_push_task_files", push)
    result = complete("first")
    assert result["ok"] == (scenario == "healthy")
    if scenario == "cancelled":
        assert not writes and not notices
        return
    if scenario == "interrupted":
        assert main["status"] == "submitted" and not notices
        assert not complete("different")["ok"]
        assert complete("first")["ok"]
    expected = "winner" if scenario == "race" else "first"
    assert main["status"] == "completed" and main["summary"] == expected
    assert notices == [expected]
    assert writes == [expected] * (2 if scenario == "interrupted" else 1)


def test_full_main_task_acceptance_and_closure_without_project(plan, monkeypatch):
    args, _ = plan
    monkeypatch.setattr(
        server, "_message", lambda a: {"ok": True, "messageId": "$final"}
    )
    assert invoke(args)["ok"]
    root = Path(args["workspaceDir"]) / "shared/tasks"
    for task_id in ("analysis-a", "dev-a"):
        directory = root / task_id
        if task_id == "dev-a":
            assert directory.exists()  # Dispatched only after acceptance.
        ack = invoke(
            {
                **args,
                "role": "worker",
                "action": "ack_task",
                "payload": {"taskId": task_id},
            }
        )
        assert ack["ok"], ack
        (directory / "result.md").write_text("Actual checked result")
        submitted = invoke(
            {
                **args,
                "role": "worker",
                "action": "submit_task",
                "payload": {
                    "taskId": task_id,
                    "status": "SUCCESS",
                    "summary": "Contract verified.",
                    "deliverables": [f"shared/tasks/{task_id}/result.md"],
                },
            }
        )
        assert submitted["ok"], submitted
        accepted = invoke(
            {
                **args,
                "action": "accept_task_result",
                "payload": {
                    "mainTaskId": "main-a",
                    "taskId": task_id,
                    "submissionId": submitted["task"]["submission_id"],
                    "resultStatus": "SUCCESS",
                    "accepted": True,
                },
            }
        )
        assert accepted["ok"] and accepted["accepted"], accepted
    assert accepted["mainTaskReady"] and accepted["nextAction"]["taskId"] == "main-a"
    final = invoke(
        {
            **args,
            "action": "complete_task",
            "payload": {
                "taskId": "main-a",
                "report": "Both execution subtasks accepted.",
            },
        }
    )
    assert final["ok"] and final["task"]["status"] == "completed", final
    assert not (Path(args["workspaceDir"]) / "shared/projects").exists()
    assert invoke(
        {
            **args,
            "action": "complete_task",
            "payload": {
                "taskId": "main-a",
                "report": "Both execution subtasks accepted.",
            },
        }
    )["ok"]
    assert not invoke(
        {
            **args,
            "action": "complete_task",
            "payload": {"taskId": "main-a", "report": "Changed after completion"},
        }
    )["ok"]


def test_main_plan_commit_merges_only_one_node_and_preserves_other_decisions(
    plan, monkeypatch
):
    args, _ = plan
    assert invoke(args)["ok"]
    from mcp.lifecycle.plans import _sync_main_plan
    from mcp.artifact import sync

    path = Path(args["workspaceDir"]) / "shared/tasks/main-a/meta.json"
    local = json.loads(path.read_text())
    remote = json.loads(path.read_text())
    remote["status"] = "in_progress"
    local["tasks"][0]["status"] = "completed"
    remote["tasks"][1]["status"] = "completed"
    path.write_text(json.dumps(local))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setattr(
        sync, "_remote_meta_consistent_read", lambda *a: (remote, "v2", None)
    )
    from unittest.mock import create_autospec

    push = create_autospec(sync._push_task_files, return_value=True)
    monkeypatch.setattr(sync, "_push_task_files", push)
    committed = []
    monkeypatch.setattr(
        sync, "_commit_task_meta", lambda *a, **k: committed.append(a) or {"ok": True}
    )
    assert _sync_main_plan(
        args, "main-a", task_update=("analysis-a", {"status": "completed"})
    )
    assert all(n["status"] == "completed" for n in committed[0][1]["tasks"])
    assert committed[0][2] == "v2"
    remote["status"] = "cancelled"
    assert not _sync_main_plan(
        args, "main-a", task_update=("analysis-a", {"status": "completed"})
    )


@pytest.mark.parametrize("failure", ["child", "persistent", "parent", "none"])
def test_assignment_retry_requires_a_durable_child_before_skipping(plan, monkeypatch, tmp_path, failure):
    args, _ = plan
    remote, notifications, failures = {}, [], []

    def path(arguments, key):
        return Path(arguments["workspaceDir"]) / "shared/tasks" / key / "meta.json"

    def pull(arguments, key):
        if key in remote:
            server._write_json(path(arguments, key), remote[key])
        return True

    def sync(arguments, key, **kwargs):
        row = json.loads(path(arguments, key).read_text())
        target = "parent" if key == "main-a" else "child"
        if row["status"] == "assigned" and (
            (failure == target and not failures) or (failure == "persistent" and target == "child")
        ):
            failures.append(key)
            return False
        remote[key] = row
        return True

    def send(arguments, **kwargs):
        notifications.append(kwargs["txn"])
        return {"sent": True, "eventId": "$assignment"}

    monkeypatch.setattr(server, "_pull_task", pull)
    monkeypatch.setattr(server, "_sync_task", sync)
    monkeypatch.setattr(server, "_send_delegate_notification", send)
    remote["main-a"] = json.loads(path(args, "main-a").read_text())
    first = invoke(args)
    assert first["ok"] == (failure == "none")
    if failure != "none":
        assert first["retryable"]
        assert remote["main-a"]["tasks"][0]["status"] == "planned"
    for attempt in range(3):
        cold = {**args, "workspaceDir": str(tmp_path / f"retry-{attempt}")}
        retry = invoke(cold)
        assert retry["ok"] == (failure != "persistent")
    assert set(notifications) == {remote["analysis-a"]["notifyTxn"]}
    if failure == "persistent":
        assert remote["analysis-a"]["status"] == "prepared"
        assert len(failures) == 4
        return
    assert len(notifications) == (2 if failure == "child" else 1)
    assert remote["main-a"]["tasks"][0]["status"] == remote["analysis-a"]["status"] == "assigned"
    ack = invoke({**args, "role": "worker", "action": "ack_task", "payload": {"taskId": "analysis-a"}})
    assert ack["ok"], ack


def test_assignment_retry_repairs_only_missing_parent_plan_projection(plan):
    args, _ = plan
    assert invoke(args)["ok"]
    path = Path(args["workspaceDir"]) / "shared/tasks/main-a/meta.json"
    main = json.loads(path.read_text())
    main["tasks"][0]["status"] = "planned"
    path.write_text(json.dumps(main))
    result = invoke(args)
    assert result["ok"], result
    assert json.loads(path.read_text())["tasks"][0]["status"] == "assigned"


def test_dispatch_uses_task_kind_not_parent_presence(plan):
    args, _ = plan
    assert invoke(args)["ok"]
    path = Path(args["workspaceDir"]) / "shared/tasks/main-a/meta.json"
    main = json.loads(path.read_text())
    main["tasks"][0].update(task_kind="main", status="planned")
    path.write_text(json.dumps(main))
    result = invoke(
        {**args, "action": "advance_task", "payload": {"mainTaskId": "main-a"}}
    )
    assert not result["ok"] and "coordinating main" in result["error"]


def test_main_completion_uses_shared_submit_then_accept_lifecycle(plan, monkeypatch):
    args, _ = plan
    assert invoke(args)["ok"]
    from mcp.lifecycle.plans import _sync_main_plan
    from mcp.artifact import sync
    from unittest.mock import create_autospec

    path = Path(args["workspaceDir"]) / "shared/tasks/main-a/meta.json"
    remote = json.loads(path.read_text())
    for node in remote["tasks"]:
        node["status"] = "completed"
    remote["status"] = "in_progress"  # Workers have ACKed before acceptance.
    local = {
        **remote,
        "status": "completed",
        "summary": "Final report",
        "result_path": "shared/tasks/main-a/result.md",
        "result_status": "SUCCESS",
        "deliverables": ["shared/tasks/main-a/result.md"],
        "completed_at": "2026-11-16T00:00:00Z",
    }
    path.write_text(json.dumps(local))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    versions = ["v1"]
    monkeypatch.setattr(
        sync,
        "_remote_meta_consistent_read",
        lambda *a: (json.loads(json.dumps(remote)), versions[-1], None),
    )
    monkeypatch.setattr(
        sync,
        "_push_task_files",
        create_autospec(sync._push_task_files, return_value=True),
    )
    states = []

    def commit(task_id, body, etag, team):
        assert etag == versions[-1]
        assert (remote["status"], body["status"]) in {
            ("in_progress", "submitted"),
            ("submitted", "completed"),
        }
        states.append(body["status"])
        remote.update(body)
        versions.append("v" + str(len(versions) + 1))
        return {"ok": True}

    monkeypatch.setattr(sync, "_commit_task_meta", commit)
    assert _sync_main_plan(args, "main-a", completion=local)
    assert states == ["submitted", "completed"]


@pytest.mark.parametrize("change", [
    {"status": "revision"},
    {"status": "cancelled"},
    {"main_task_id": "another-main"},
    {"submission_id": "replacement"},
    {"result_path": "shared/tasks/build/result.md"},
    None,
    {"progress": "updated"},
], ids=["rework", "cancel", "reparent", "resubmit", "report-path", "missing", "progress"])
def test_completion_rechecks_the_child_that_supplies_the_artifact(plan, monkeypatch, change):
    args, _ = plan
    root = Path(args["workspaceDir"]) / "shared/tasks"
    main = root / "main-a/meta.json"
    child = root / "build/meta.json"
    server._write_json(main, {
        "task_id": "main-a", "task_kind": "main", "status": "in_progress",
        "tasks": [{"task_id": "build", "status": "completed"}],
        "reply_route": args["payload"]["replyRoute"],
    })
    accepted = {"task_id": "build", "main_task_id": "main-a", "status": "completed",
                "submission_id": "accepted"}
    server._write_json(child, accepted)
    child.with_name("result.md").write_text("Accepted output")
    before = main.read_bytes()
    reads, sent, commits = [], [], []

    def pull(arguments, task_id):
        if task_id == "build":
            reads.append(task_id)
            if len(reads) == 2:
                if change is None:
                    child.unlink()
                else:
                    server._write_json(child, {**accepted, **change})
        return True

    monkeypatch.setattr(server, "_pull_task", pull)
    monkeypatch.setattr(server, "_message", lambda a: sent.append(a) or {"ok": True, "messageId": "$final"})
    monkeypatch.setattr(server, "_sync_task", lambda a, key: commits.append(key) or True)
    result = invoke({**args, "action": "complete_task", "payload": {"taskId": "main-a", "report": "Ready"}})
    assert len(reads) == 2
    if change and "progress" in change:
        assert result["ok"] and len(sent) == 1
    else:
        assert not result["ok"] and "accepted" in result["error"]
        assert main.read_bytes() == before
        assert not main.with_name("result.md").exists()
        assert not commits and not sent
