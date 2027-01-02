"""The shared tool delegates to argv-only CLI calls, never another state machine."""
import importlib.util
import json
import os
import sys
from pathlib import Path
from types import SimpleNamespace
from types import ModuleType

import pytest

SOURCE=Path(__file__).resolve().parents[3]/"plugins/teamharness/mcp/common/task_cli.py"


def load(monkeypatch):
    spec=importlib.util.spec_from_file_location("task_cli_test",SOURCE)
    module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module)
    monkeypatch.setattr(module.shutil,"which",lambda name:"/usr/local/bin/agt")
    return module


def test_preparation_failure_report_preserves_original_error(monkeypatch):
    tool = load(monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.invalid")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "process")
    failed = dict(ok=False, retryable=True, error="preparation unavailable")
    monkeypatch.setitem(sys.modules, "task_canonical", SimpleNamespace(run=lambda *a, **kw: failed))
    reports = []
    def report(task, team):
        reports.append((task, team))
        raise OSError("controller disconnected")
    monkeypatch.setitem(sys.modules, "task_recovery", SimpleNamespace(Recovery=lambda: SimpleNamespace(preparation_failed=report)))
    assert tool.run(dict(action="begin", taskId="exec", team="alpha")) == dict(failed, recoveryReportPending=True)
    assert tool.run(dict(action="get", taskId="exec")) == failed
    assert reports == [("exec", "alpha")]


def test_execution_recovery_is_leader_only_and_review_requires_token(monkeypatch):
    tool = load(monkeypatch)
    for role in ("manager", "worker", "remote-member", "leader"):
        actions = tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]
        for action in ("request_blocker_review", "retry_execution"):
            assert (action in actions) == (role == "leader")
    args = dict(action="request_blocker_review", taskId="exec", main="main", team="team",
                generation="3", reason="unknown effect")
    with pytest.raises(ValueError):
        tool.command(args)
    argv, _ = tool.command(dict(args, reviewToken="current"))
    assert argv[-2:] == ["--review-token", "current"]
    assert "--instructions" not in argv
    argv, _ = tool.command(dict(args, action="retry_execution", instructions="use saved result"))
    assert argv[2:4] == ["retry-execution", "exec"] and "--review-token" not in argv


def test_persist_is_leader_only_and_cannot_report_an_observation(monkeypatch):
    tool = load(monkeypatch)
    for role in ("manager", "worker", "remote-member", "leader"):
        actions = tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]
        assert ("persist" in actions) == (role == "leader")
    argv, _ = tool.command({"action": "persist", "taskId": "main", "mode": "off"})
    assert argv[1:] == ["task", "persist", "main", "--mode", "off"]
    with pytest.raises(ValueError):
        tool.command({"action": "persist", "taskId": "main", "mode": "observe"})
    goal = "等管理员反馈。\n确认新版本后继续。"
    argv, _ = tool.command({"action": "persist", "taskId": "main", "mode": "follow_up", "goal": goal})
    assert argv[-2:] == ["--goal", goal]
    limits = {"action": "persist", "taskId": "main", "mode": "follow_up",
              "deadline": "2030-05-01T00:00:00Z", "maxTokens": 4000}
    argv, _ = tool.command(limits)
    assert argv[-4:] == ["--deadline", limits["deadline"], "--max-tokens", "4000"]
    assert "maxTokens" not in tool.schema("worker")["inputSchema"]["properties"]
    for value in (True, 0, -2, 1.2, "30"):
        with pytest.raises(ValueError):
            tool.command(dict(limits, maxTokens=value))
    with pytest.raises(ValueError):
        tool.command(dict(limits, mode="off"))


def test_leader_persist_instructions_match_tool_modes(monkeypatch):
    prompt = (SOURCE.parents[2] / "prompts/agent/leader.md").read_text()
    instructions = " ".join(prompt.split("开启持续模式", 1)[1].split("You coordinate", 1)[0].split())
    properties = load(monkeypatch).schema("leader")["inputSchema"]["properties"]
    assert "goal" in properties and "persist.goal" in instructions
    for mode in properties["mode"]["enum"]:
        assert "mode " + mode in instructions
    assert "github_pr" not in instructions


def test_create_does_not_require_model_to_copy_original_message(monkeypatch):
    tool = load(monkeypatch)
    argv, env = tool.command({"action": "create", "leader": "lead", "title": "Request",
        "_nativeSource": {"eventId": "$actual", "userId": "@human:test", "roomId": "!source:test"}})
    assert argv == ["/usr/local/bin/agt", "task", "create", "--leader", "lead", "--title", "Request"]
    assert env["AGENTTEAMS_ORIGIN_EVENT_ID"] == "$actual"


def test_wrong_action_fields_name_the_action_and_valid_public_fields(monkeypatch):
    tool = load(monkeypatch)
    with pytest.raises(ValueError) as error:
        tool.command({"action": "accept", "taskId": "t1", "submissionId": "s1", "note": "OK", "replacementSpec": "wrong phase"})
    message = str(error.value)
    assert "accept" in message and "replacementSpec" in message
    assert "submissionId" in message and "note" in message
    assert "_nativeSource" not in message


def test_private_source_field_is_never_advertised_as_a_model_argument(monkeypatch):
    tool = load(monkeypatch)
    with pytest.raises(ValueError) as error:
        tool.command({"action": "create", "leader": "lead", "title": "Request", "bogus": True})
    assert "bogus" in str(error.value)
    assert "_nativeSource" not in str(error.value)


def test_cli_validation_and_unconfirmed_execution_have_distinct_effects(monkeypatch):
    tool = load(monkeypatch)
    assert tool.run({"action": "submit", "taskId": "t1"})["effect"] == "none"
    def timeout(*args, **kwargs):
        raise tool.subprocess.TimeoutExpired(args[0], 120)
    monkeypatch.setattr(tool.subprocess, "run", timeout)
    assert tool.run({"action": "submit", "taskId": "t1", "summary": "done"})["effect"] == "unknown"


@pytest.mark.parametrize("action", ["get", "files_list", "files_read", "files_get"])
@pytest.mark.parametrize("failure", ["http", "timeout", "invalid_receipt"])
def test_read_failures_leave_the_task_turn_usable(monkeypatch, action, failure):
    tool = load(monkeypatch)
    arguments = {"action": action, "taskId": "t1"}
    if action in {"files_read", "files_get"}:
        arguments["name"] = "output.txt"

    def run(argv, **kwargs):
        if failure == "timeout":
            raise tool.subprocess.TimeoutExpired(argv, 120)
        if failure == "invalid_receipt":
            return tool.subprocess.CompletedProcess(argv, 0, "[]", "")
        return tool.subprocess.CompletedProcess(argv, 1, "", "Error: HTTP 404: task artifact not found")

    monkeypatch.setattr(tool.subprocess, "run", run)
    result = tool.run(arguments)
    assert result["ok"] is False
    assert result["effect"] == ("unknown" if action == "files_get" else "none")
    assert result["retryable"] is (failure == "timeout")


def test_create_carries_a_framework_selected_input_reference(monkeypatch):
    tool = load(monkeypatch)
    argv, env = tool.command({"action": "create", "leader": "lead", "title": "Second request", "inputId": "input-2",
        "_nativeSource": {"eventId": "$second", "userId": "@human:test", "roomId": "!source:test"}})
    assert argv[-2:] == ["--input-id", "input-2"]
    assert env["AGENTTEAMS_INPUT_ID"] == "input-2"
    assert env["AGENTTEAMS_ORIGIN_EVENT_ID"] == "$second"
    assert "inputId" in tool.schema("manager")["inputSchema"]["properties"]
    assert "inputId" not in tool.schema("worker")["inputSchema"]["properties"]


def test_rejection_can_request_explicit_replacement_without_shell(monkeypatch):
    tool = load(monkeypatch)
    argv, _ = tool.command({"action":"reject", "taskId":"t1", "submissionId":"s1", "note":"QA failed", "replacementSpec":"Fix cents; literal $(text)"})
    assert argv == ["/usr/local/bin/agt", "task", "reject", "t1", "--submission", "s1", "--note", "QA failed", "--replacement-spec", "Fix cents; literal $(text)"]
    with pytest.raises(ValueError):
        tool.command({"action":"accept", "taskId":"t1", "submissionId":"s1", "note":"OK", "replacementSpec":"Fix"})


def test_cancellation_uses_the_public_cli_and_preserves_its_receipt(monkeypatch):
    tool = load(monkeypatch)
    receipt = {"task": {"id": "main", "status": "cancelled"},
               "cancellation": {"id": "cancel-one", "reason": "Stop; literal $(text)"},
               "projection": "pending"}
    def execute(argv, **kwargs):
        assert argv == ["/usr/local/bin/agt", "task", "cancel", "main", "--reason", "Stop; literal $(text)", "--team", "alpha"]
        assert "shell" not in kwargs
        return SimpleNamespace(returncode=0, stdout=json.dumps(receipt), stderr="")
    monkeypatch.setattr(tool.subprocess, "run", execute)
    assert tool.run({"action": "cancel", "taskId": "main", "reason": "Stop; literal $(text)", "team": "alpha"}) == receipt
    for role in ("manager", "leader"):
        assert "cancel" in tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]
    for role in ("worker", "remote-member"):
        assert "cancel" not in tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]


@pytest.mark.parametrize("arguments", [
    {"action": "cancel", "taskId": "main"},
    {"action": "cancel", "taskId": "main", "reason": " "},
    {"action": "cancel", "taskId": "../main", "reason": "Stop"},
])
def test_invalid_cancellation_does_not_start_a_cli_process(monkeypatch, arguments):
    tool = load(monkeypatch)
    monkeypatch.setattr(tool.subprocess, "run", lambda *args, **kwargs: pytest.fail("invalid cancellation executed"))
    assert tool.run(arguments)["ok"] is False


def test_create_uses_native_source_in_private_process_environment(monkeypatch):
    tool=load(monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_ORIGIN_EVENT_ID","other-conversation")
    result={"sourceEventId":"$actual","task":{"id":"main"}}
    def execute(argv,**kwargs):
        assert argv==["/usr/local/bin/agt","task","create","--leader","lead","--title","Request","--spec","literal $(touch forbidden); `text`"]
        assert kwargs["env"]["AGENTTEAMS_ORIGIN_EVENT_ID"]=="$actual"
        assert kwargs["env"]["AGENTTEAMS_REQUESTER_ROOM_ID"]=="!source:test"
        assert "shell" not in kwargs
        return SimpleNamespace(returncode=0,stdout=json.dumps(result),stderr="")
    monkeypatch.setattr(tool.subprocess,"run",execute)
    assert tool.run({"action":"create","leader":"lead","title":"Request","spec":"literal $(touch forbidden); `text`",
                     "_nativeSource":{"eventId":"$actual","userId":"@human:test","roomId":"!source:test"}})==result
    assert os.environ["AGENTTEAMS_ORIGIN_EVENT_ID"]=="other-conversation"


def test_lifecycle_and_file_operations_preserve_cli_semantics(monkeypatch):
    tool=load(monkeypatch)
    argv,_=tool.command({"action":"plan","taskId":"main","nodes":[{"id":"A","assignedTo":"w","spec":"Work","dependsOn":[]}]})
    assert argv[:4]==["/usr/local/bin/agt","task","plan","main"]
    assert json.loads(argv[-1])=={"nodes":[{"id":"A","assignedTo":"w","spec":"Work","dependsOn":[]}]}
    argv,_=tool.command({"action":"accept","taskId":"a","submissionId":"s1","note":"Evidence"})
    assert argv[2:]==["accept","a","--submission","s1","--note","Evidence"]
    argv,_=tool.command({"action":"submit","taskId":"a","summary":"Done","files":["app.py","tests.log"]})
    assert argv[-4:]==["--file","app.py","--file","tests.log"]
    argv,_=tool.command({"action":"files_read","taskId":"a","artifactId":"opaque","version":"v1","offset":4,"limit":16})
    assert argv[2:5]==["files","read","a"] and "--artifact" in argv


def test_submit_accepts_optional_model_handoff_without_routing_fields(monkeypatch):
    tool = load(monkeypatch)
    argv, _ = tool.command({"action": "submit", "taskId": "a", "summary": "Implemented",
                            "handoff": "Please independently verify the offline interaction."})
    assert argv[argv.index("--handoff") + 1] == "Please independently verify the offline interaction."
    assert "handoff" in tool.schema("worker")["inputSchema"]["properties"]


@pytest.mark.parametrize("arguments",[
    {"action":"raw_shell","command":"rm -rf /"},
    {"action":"get","taskId":"../other"},
    {"action":"get","taskId":"a","controllerURL":"http://other"},
    {"action":"complete","taskId":"a","report":"Done","roomId":"!foreign:test"},
    {"action":"create","leader":"lead","title":"Request","spec":"Work"},
    {"action":"accept","taskId":"a","submissionId":"s1","note":" "},
    {"action":"files_get","taskId":"a","artifactId":"opaque","output":"/outside"},
    {"action":"files_read","taskId":"a"},
    {"action":{"malformed":True}}, [],
])
def test_invalid_input_fails_before_process_execution(monkeypatch,arguments):
    tool=load(monkeypatch)
    monkeypatch.setattr(tool.subprocess,"run",lambda *args,**kwargs:pytest.fail("invalid input started a process"))
    assert tool.run(arguments)["ok"] is False


@pytest.mark.parametrize("failure", ["legacy", "lost", "timeout", "success"])
def test_optional_intermediate_is_isolated_and_never_retried(monkeypatch, tmp_path, failure):
    tool = load(monkeypatch)
    monkeypatch.syspath_prepend(str(SOURCE.parent))
    import task_canonical
    monkeypatch.setenv("TEAMHARNESS_SHARED_DIR", str(tmp_path))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test")
    monkeypatch.setattr(task_canonical, "_file_limit", lambda timeout: 1000)
    draft = tmp_path / "tasks/a/workspace/draft"
    draft.parent.mkdir(parents=True)
    draft.write_text("draft")
    args = dict(action="files_put", taskId="a", source="draft", name="draft", kind="intermediate", optional=True)
    assert "--optional" not in tool.command(args)[0]
    with pytest.raises(ValueError):
        tool.command(dict(args, kind="output"))
    calls, uploads = [], []

    def rpc(payload):
        assert payload["optionalIntermediate"] is True
        calls.append(payload["mode"])
        if failure == "legacy" or (failure == "lost" and payload["mode"] == "finish"):
            raise OSError("no acknowledgement")
        if payload["mode"] == "begin":
            return {"mode": "execute", "operationId": "a"}
        return {"mode": "verified" if payload["mode"] == "finish" else "unknown"}

    def upload(argv, **kwargs):
        uploads.append(argv)
        assert kwargs["timeout"] == 10
        if failure == "timeout":
            raise tool.subprocess.TimeoutExpired(argv, kwargs["timeout"])
        return SimpleNamespace(returncode=0, stdout='{"version":"v","artifactId":"a"}')

    monkeypatch.setattr(task_canonical, "request", rpc)
    monkeypatch.setattr(tool.subprocess, "run", upload)
    result = tool.run(args)
    assert len(uploads) == (0 if failure == "legacy" else 1)
    assert calls.count("begin") == 1
    if failure == "success":
        assert result == {"version": "v", "artifactId": "a"}
    else:
        assert result["retryable"] is False and result["optional"] is True
        assert result["ok"] is False and "Continue" in result["message"]


def test_file_publication_resolves_only_prepared_outputs(monkeypatch,tmp_path):
    tool=load(monkeypatch);monkeypatch.setenv("TEAMHARNESS_SHARED_DIR",str(tmp_path))
    outputs=tmp_path/"tasks/a/workspace";outputs.mkdir(parents=True)
    (outputs/"app.py").write_text("print('ok')")
    (outputs/"escape").symlink_to(tmp_path.parent)
    argv,_=tool.command({"action":"files_put","taskId":"a","source":"app.py","name":"app.py"})
    assert argv[argv.index("--source")+1]==str(outputs/"app.py")
    for source in ("../meta.json", "/etc/passwd", "escape/private"):
        assert tool.run({"action":"files_put","taskId":"a","source":source})["ok"] is False



@pytest.mark.parametrize("explicit_name", [None, "edited.png"])
def test_file_publication_uses_the_source_name_when_omitted(monkeypatch, tmp_path, explicit_name):
    tool = load(monkeypatch)
    monkeypatch.setenv("TEAMHARNESS_SHARED_DIR", str(tmp_path))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test")
    source = tmp_path / "tasks/a/workspace/scratch/screenshot.png"
    source.parent.mkdir(parents=True)
    source.write_bytes(b"image data")
    arguments = {"action": "files_put", "taskId": "a", "source": "scratch/screenshot.png", "kind": "intermediate"}
    if explicit_name is not None:
        arguments["name"] = explicit_name
    receipt = {"artifactId": "a1", "version": "1"}

    def canonical_run(bound_arguments, call, *, validate):
        assert bound_arguments["name"] == (explicit_name or "screenshot.png")
        validate(bound_arguments)
        return call(bound_arguments)

    def execute(argv, **kwargs):
        assert argv[argv.index("--name") + 1] == (explicit_name or "screenshot.png")
        assert argv[argv.index("--source") + 1] == str(source)
        return SimpleNamespace(returncode=0, stdout=json.dumps(receipt), stderr="")

    monkeypatch.setitem(sys.modules, "task_canonical", SimpleNamespace(run=canonical_run))
    monkeypatch.setattr(tool.subprocess, "run", execute)
    assert tool.run(arguments) == receipt
    assert arguments.get("name") == explicit_name


def test_cli_errors_and_invalid_receipts_are_not_success(monkeypatch):
    tool=load(monkeypatch)
    monkeypatch.setattr(tool.subprocess,"run",lambda *args,**kwargs:SimpleNamespace(returncode=1,stderr="HTTP 409 stale candidate",stdout=""))
    assert tool.run({"action":"get","taskId":"a"})["error"]=="task_operation_failed"
    monkeypatch.setattr(tool.subprocess,"run",lambda *args,**kwargs:SimpleNamespace(returncode=0,stderr="",stdout="prefix\n{}"))
    assert tool.run({"action":"get","taskId":"a"})["ok"] is False


def test_current_trace_is_copied_into_only_this_cli_process(monkeypatch):
    tool=load(monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_OTEL_ENABLED","true")
    monkeypatch.setenv("AT_OTEL_TRACEPARENT","previous-process")
    root=ModuleType("opentelemetry");root.__path__=[]
    propagation=ModuleType("opentelemetry.propagate")
    propagation.inject=lambda carrier:carrier.update({"traceparent":"current-tool","baggage":"agentteams.task.id=a","unrelated":"ignored"})
    monkeypatch.setitem(sys.modules,"opentelemetry",root)
    monkeypatch.setitem(sys.modules,"opentelemetry.propagate",propagation)
    def execute(argv,**kwargs):
        assert kwargs["env"]["AT_OTEL_TRACEPARENT"]=="current-tool"
        assert kwargs["env"]["AT_OTEL_BAGGAGE"]=="agentteams.task.id=a"
        assert "AT_OTEL_UNRELATED" not in kwargs["env"]
        return SimpleNamespace(returncode=0,stdout='{"task":{"id":"a"}}',stderr="")
    monkeypatch.setattr(tool.subprocess,"run",execute)
    assert tool.run({"action":"get","taskId":"a"})["task"]["id"]=="a"
    assert os.environ["AT_OTEL_TRACEPARENT"]=="previous-process"


def test_file_identity_can_include_consistency_check_name(monkeypatch):
    tool = load(monkeypatch)
    argv, _ = tool.command({"action": "files_read", "taskId": "a", "name": "app.py", "artifactId": "opaque", "version": "v1"})
    assert argv == ["/usr/local/bin/agt", "task", "files", "read", "a", "--name", "app.py", "--artifact", "opaque", "--version", "v1"]


def test_intake_schemas_allow_create_while_execution_still_requires_task_identity(monkeypatch):
    tool = load(monkeypatch)
    assert set(tool.schema("worker")["inputSchema"]["required"]) == {"action", "taskId"}
    for role in ["manager", "leader"]:
        assert tool.schema(role)["inputSchema"]["required"] == ["action"]
        assert "create" in tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]


@pytest.mark.parametrize("message, retryable", [
    ("Error: HTTP 503: storage unavailable\nUsage: agt task accept", True),
    ("HTTP 429: rate limited", True),
    ('Error: Post "http://controller/api/v1/tasks/a/accept": EOF', True),
    ("Error: HTTP 400: input contains HTTP 503", False),
    ("Error: HTTP 409: stale candidate", False),
    ("unknown argument: 503", False),
])
def test_retryable_status_is_transport_scoped(monkeypatch, message, retryable):
    tool = load(monkeypatch)
    monkeypatch.setattr(tool.subprocess, "run", lambda *args, **kwargs:
                        SimpleNamespace(returncode=1, stderr=message, stdout=""))
    result = tool.run({"action": "get", "taskId": "a"})
    assert result["ok"] is False
    assert result["retryable"] is retryable


def test_only_process_timeout_is_retryable_without_cli_status(monkeypatch):
    tool = load(monkeypatch)
    for error, expected in [(tool.subprocess.TimeoutExpired("agt", 120), True),
                            (FileNotFoundError("agt missing"), False)]:
        def fail(*args, **kwargs):
            raise error
        monkeypatch.setattr(tool.subprocess, "run", fail)
        assert tool.run({"action": "get", "taskId": "a"})["retryable"] is expected


def test_create_binds_related_corrections_in_a_private_process_environment(monkeypatch):
    tool = load(monkeypatch)
    source = {"eventId": "$original", "userId": "@a:test", "roomId": "!room:test", "relatedSources": ["$change"]}
    arguments = {"action": "create", "leader": "lead", "title": "Report", "inputId": "input-1", "relatedInputIds": ["input-2"], "_nativeSource": source}
    argv, env = tool.command(arguments)
    assert argv[-2:] == ["--related-input-id", "input-2"]
    assert json.loads(env["AGENTTEAMS_RELATED_INPUTS"]) == {"input-2": "$change"}
    assert "relatedInputIds" not in tool.schema("worker")["inputSchema"]["properties"]
    arguments["relatedInputIds"] = ["input-2", "input-3"]
    with pytest.raises(ValueError):
        tool.command(arguments)


def test_rejection_sends_correction_graph_as_one_json_argument(monkeypatch):
    tool = load(monkeypatch)
    nodes = [{"id": "fix", "assignedTo": "developer", "spec": "Fix $(literal)", "dependsOn": []},
             {"id": "review", "assignedTo": "reviewer", "spec": "Recheck", "dependsOn": ["fix"], "requireHumanApproval": True}]
    argv, _ = tool.command({"action": "reject", "taskId": "t1", "submissionId": "s1", "note": "Failed review",
                           "replacementSpec": "Correct then independently recheck", "replacementNodes": nodes})
    assert json.loads(argv[argv.index("--replacement-nodes") + 1]) == nodes
    properties = tool.schema("leader")["inputSchema"]["properties"]
    for field in ("nodes", "replacementNodes"):
        assert properties[field]["items"]["properties"]["requireHumanApproval"]["type"] == "boolean"


def test_unknown_plan_node_fields_are_rejected_before_native_ledger(monkeypatch):
    tool = load(monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test")
    monkeypatch.setattr(tool.subprocess, "run", lambda *args, **kwargs: pytest.fail("invalid plan reached CLI"))
    node = {"id": "first", "assignedTo": "dev", "spec": "Work", "dependsOn": [], "version": 1}
    result = tool.run({"action": "plan", "taskId": "main", "nodes": [node]})
    assert result["effect"] == "none" and result["error"] == "invalid_task_arguments"
    assert "nodes[0]" in result["message"] and "version" in result["message"]


def test_invalid_correction_dependencies_are_rejected_before_native_ledger(monkeypatch):
    tool = load(monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test")
    monkeypatch.setattr(tool.subprocess, "run", lambda *args, **kwargs: pytest.fail("invalid graph reached CLI"))
    args = {"action": "reject", "taskId": "t1", "submissionId": "s1", "note": "Failed review", "replacementSpec": "Fix",
            "replacementNodes": [{"id": "fix", "assignedTo": "dev", "spec": "Fix", "dependsOn": ["original-analysis"]}]}
    result = tool.run(args)
    assert result["effect"] == "none" and result["error"] == "invalid_task_arguments"
    assert "local correction IDs" in result["message"]


def test_native_run_correlation_is_private_to_each_cli_invocation(monkeypatch):
    tool = load(monkeypatch)
    calls = []
    def execute(argv, **kwargs):
        calls.append(kwargs["env"].get("AGENTTEAMS_RUN_ID"))
        return SimpleNamespace(returncode=0, stdout='{"ok":true}', stderr='')
    monkeypatch.setattr(tool.subprocess, "run", execute)
    monkeypatch.delenv("AGENTTEAMS_RUN_ID", raising=False)
    args = {"action": "accept", "taskId": "exec", "submissionId": "s1", "note": "符合要求"}
    assert tool.run({**args, "_nativeRunId": "qwenpaw:message:!room:local:$review"}).get("ok")
    assert tool.run(args).get("ok")
    assert calls == ["qwenpaw:message:!room:local:$review", None]
    assert "_nativeRunId" not in tool.schema("leader")["inputSchema"]["properties"]

def test_invalid_selection_returns_exact_ids_and_filenames_for_correction(monkeypatch):
    tool = load(monkeypatch)
    files = [{"name": "page.html", "artifactId": "html-accepted"}, {"name": "report.md", "artifactId": "report-accepted"}]
    monkeypatch.setattr(tool, "_run", lambda _: {"task": {"id": "main", "acceptedResults": [{"candidate": {"artifacts": files}}]}})
    args = {"action": "complete", "taskId": "main", "report": "Tested.", "artifacts": ["html-accepted", "report-typo"]}
    with pytest.raises(ValueError) as caught:
        tool._validate_mutation(args)
    assert '"report-accepted": "report.md"' in str(caught.value)
    tool._validate_mutation({**args, "artifacts": ["html-accepted", "report-accepted"]})


def test_amend_contract_uses_task_system_notification_without_extra_mentions(monkeypatch):
    tool = load(monkeypatch)
    description = tool.TASK_SCHEMA["description"]
    assert "task system persists and delivers the supplement" in description
    assert "Do not send a separate @ notification" in description
    assert "then @ its assigned Worker" not in description


def test_empty_final_selection_survives_cli_transport(monkeypatch):
    tool = load(monkeypatch)
    arguments = {"action": "complete", "taskId": "main", "report": "PR contains the code"}
    inherited, _ = tool.command(arguments)
    selected, _ = tool.command({**arguments, "artifacts": []})
    assert "--no-artifacts" not in inherited
    assert selected == [*inherited, "--no-artifacts"]


def test_force_finish_is_a_leader_only_report_operation(monkeypatch):
    tool = load(monkeypatch)
    for role in ("manager", "leader", "worker", "remote-member"):
        actions = tool.schema(role)["inputSchema"]["properties"]["action"]["enum"]
        assert ("force_finish" in actions) == (role == "leader")
    argv, _ = tool.command({"action": "force_finish", "taskId": "main", "report": "Results", "reason": "Missing QA", "artifacts": ["file"]})
    assert argv == ["/usr/local/bin/agt", "task", "complete", "main", "--report", "Results", "--force-finish-reason", "Missing QA", "--artifact", "file"]
    with pytest.raises(ValueError):
        tool.command({"action": "force_finish", "taskId": "main", "report": "Results", "reason": " "})


def test_leader_can_recover_only_an_exact_failed_review(monkeypatch):
    tool = load(monkeypatch)
    for role in ("leader", "manager", "worker", "remote-member"):
        properties = tool.schema(role)["inputSchema"]["properties"]
        assert ("recover_review" in properties["action"]["enum"]) == (role == "leader")
        assert ("eventId" in properties) == (role == "leader")
        assert "approve" not in properties["action"]["enum"]
    args = {"action": "recover_review", "taskId": "step", "submissionId": "candidate", "eventId": "failed"}
    argv, _ = tool.command(args)
    assert argv == ["/usr/local/bin/agt", "task", "recover-review", "step", "--submission", "candidate", "--event", "failed"]
    with pytest.raises(ValueError):
        tool.command({**args, "eventId": ""})


def test_blocked_resolution_is_explicit_and_exclusive(monkeypatch):
    tool = load(monkeypatch)
    assert {"resolvedBy", "resumeInput"} <= set(tool.schema("leader")["inputSchema"]["properties"])
    assert "resolvedBy" not in tool.schema("worker")["inputSchema"]["properties"]
    amend = {"action": "amend", "taskId": "old", "note": "scope changed"}
    argv, _ = tool.command({**amend, "resolvedBy": "new"})
    assert argv[-2:] == ["--resolved-by", "new"]
    argv, _ = tool.command({**amend, "remove": True})
    assert "--remove" in argv
    with pytest.raises(ValueError):
        tool.command({**amend, "resolvedBy": "new", "remove": True})
    reject = {"action": "reject", "taskId": "old", "note": "missing", "submissionId": "candidate", "resumeInput": "input.pdf"}
    argv, _ = tool.command(reject)
    assert argv[-2:] == ["--resume-input", "input.pdf"]
    with pytest.raises(ValueError):
        tool.command({**reject, "replacementSpec": "retry"})


def test_main_amend_accepted_inputs(monkeypatch):
    tool = load(monkeypatch)
    props = tool.schema("leader")["inputSchema"]["properties"]
    assert "acceptedInputIds" in props["replacementNodes"]["items"]["properties"]
    assert "acceptedInputIds" not in props["nodes"]["items"]["properties"]
    node = {"id": "check", "assignedTo": "qa", "spec": "Check", "dependsOn": []}
    args = {"action": "amend", "taskId": "main", "spec": "Review", "note": "QA", "replacementNodes": [node]}
    for refs in ([], ["exec-a"]):
        node["acceptedInputIds"] = refs
        argv, _ = tool.command(args)
        assert json.loads(argv[argv.index("--replacement-nodes") + 1]) == [node]
    for refs in (None, ["exec-a", "exec-a"], ["../foreign"]):
        node["acceptedInputIds"] = refs
        with pytest.raises(ValueError, match="acceptedInputIds"):
            tool.command(args)


def test_main_task_title_amend(monkeypatch):
    module = load(monkeypatch)
    args = dict(action="amend", taskId="main", title="Issue #1", note="Verified issue")
    argv, _ = module.command(args)
    assert argv[1:] == ["task", "amend", "main", "--title", "Issue #1", "--note", "Verified issue"]
    for extra in ({"remove": True}, {"spec": "change"}, {"replacementNodes": []}):
        with pytest.raises(ValueError):
            module.command({**args, **extra})


@pytest.mark.parametrize("status", ["revision", "blocked"])
def test_resolution_receipt_requires_matching_recheck(monkeypatch, status):
    monkeypatch.syspath_prepend(str(SOURCE.parent))
    import task_canonical
    args = dict(action="amend", taskId="initial", resolvedBy="recheck", note="verified")
    result = dict(effect="committed", task=dict(id="initial", status=status, spec="original"),
                  amendment=dict(id="change", resolvedBy="recheck"))
    assert task_canonical.confirmed(args, result)
    assert not task_canonical.confirmed(dict(args, resolvedBy="different"), result)
    assert not task_canonical.confirmed(args, dict(result, effect="pending"))
    assert not task_canonical.confirmed(args, dict(result, amendment=dict(resolvedBy="recheck")))
    assert not task_canonical.confirmed(args, dict(result, task=dict(id="initial", status="active")))


def test_model_guidance_identifies_owners_without_changing_parameters(monkeypatch):
    tool = load(monkeypatch)
    for field in ("nodes", "replacementNodes"):
        node = tool.schema("leader")["inputSchema"]["properties"][field]["items"]
        assert "Registered Worker" in node["properties"]["assignedTo"]["description"]
    for role in ("worker", "remote-member"):
        text = tool.schema(role)["inputSchema"]["properties"]["taskId"]["description"]
        assert "inputs[].taskId" in text and "artifactId or name" in text
    assert tool.command({"action":"files_read", "taskId":"up", "name":"数据.txt"})[0]


def test_reviewed_pr_wait_command(monkeypatch):
    tool = load(monkeypatch)
    args = dict(action="persist", mode="wait_for_pr_change", taskId="main",
                generation="g", delivery="d", prReport="zh")
    argv, _ = tool.command(args)
    assert argv[-6:] == ["--generation", "g", "--pr-report", "zh", "--delivery", "d"]
    for invalid in (dict(prReport="bad"), dict(delivery=""), dict(mode="follow_up"), dict(goal="change")):
        with pytest.raises(ValueError):
            tool.command(dict(args, **invalid))


def test_plan_and_review_explain_distinct_message_fields(monkeypatch):
    tool = load(monkeypatch)
    leader = tool.schema("leader")["inputSchema"]["properties"]
    assert "Plan fields: action, taskId, nodes, team, overview, workbenches." in leader["action"]["description"]
    assert leader["note"]["description"].startswith("Only for amend, rework, accept, reject.")
    assert tool.schema("leader")["inputSchema"]["properties"] == leader
    assert "note" not in tool.schema("worker")["inputSchema"]["properties"]
    assert "Only for" not in tool.TASK_SCHEMA["inputSchema"]["properties"]["note"]["description"]


def test_plan_keeps_one_public_message_and_rejects_ambiguous_note(monkeypatch):
    tool = load(monkeypatch)
    args = dict(action="plan", taskId="main", overview="Verify the release",
                nodes=[dict(id="qa", assignedTo="tester", spec="Verify")])
    with pytest.raises(ValueError, match="unsupported arguments for task plan: note"):
        tool.command(dict(args, note="Also verify it"))
    argv, _ = tool.command(args)
    assert argv.count("Verify the release") == 1
