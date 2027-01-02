import io
import json
from pathlib import Path
import runpy
import sys
import unittest
from types import SimpleNamespace
from unittest.mock import patch

scripts = Path(__file__).resolve().parents[1]
with patch.object(sys, "path", [str(scripts), *sys.path]):
    bench = runpy.run_path(str(scripts / "evaluate_task_native.py"))
assets = scripts.parent / "plugins/teamharness"


class NativeRequestTest(unittest.TestCase):
    def test_plan_feedback_returns_only_pre_dispatch_errors(self):
        feedback = runpy.run_path(str(scripts / "task_model_turn.py"))["native_feedback"]
        command = runpy.run_path(str(assets / "mcp/common/task_cli.py"))["command"]
        turn = dict(stage="handoff", role="leader")
        args = dict(action="plan", taskId="main", overview="Verify",
                    nodes=[dict(id="qa", assignedTo="tester", spec="Verify")])
        with patch("shutil.which", return_value="agt"), patch("subprocess.run") as run:
            bad = dict(args, note="Duplicate")
            failure = feedback(assets, turn, bad, command)
            self.assertEqual(failure["effect"], "none")
            self.assertIn("unsupported arguments for task plan: note", failure["message"])
            self.assertIn("note", bad)
            self.assertIsNone(feedback(assets, turn, args, command))
            run.assert_not_called()

    def test_native_preparation_projects_real_role_facts_without_mutating_receipt(self):
        prepare = runpy.run_path(str(scripts / "task_model_turn.py"))["prepared_worker_context"]
        task = dict(id="step", mainTaskId="parent", assignmentId="dispatch", status="in_progress",
                    assignedTo="editor", kind="execution")
        receipt = dict(task=task, generation=3, inputs=[])
        result = prepare(assets, "step", receipt)
        self.assertIn("Your assignment is acknowledged", result)
        self.assertIn("/work/tasks/step/workspace", result)
        self.assertNotIn('"generation"', result)
        self.assertNotIn("outputDirectory", receipt)
        with self.assertRaises(ValueError):
            prepare(assets, "other", receipt)

    def test_prepared_order_changes_only_the_placement_of_the_role_skill(self):
        runner = runpy.run_path(str(scripts / "task_model_turn.py"))
        receipt = dict(task=dict(id="step", mainTaskId="parent", assignmentId="dispatch",
                                 status="in_progress", assignedTo="editor", kind="execution"))
        turn = dict(role="worker", taskId="step", request="Check the revised draft.",
                    stage="assignment", preparation=receipt, outputs={"draft": "v2"})
        seen = []

        def capture(payload):
            seen.append(payload)
            return dict(message={}, prompt_eval_count=1, eval_count=1)

        for order in ("context-first", "skill-first"):
            with patch.dict("os.environ", AT_MODEL_ASSETS=str(assets), AT_LOCAL_MODEL="test",
                            AT_EVAL_FUNCTIONS="single", AT_EVAL_PREPARED_ORDER=order), \
                    patch.dict(sys.modules, task_model_backend=SimpleNamespace(chat=capture)), \
                    patch.object(sys, "stdin", io.StringIO(json.dumps(turn))), \
                    patch.object(sys, "stdout", io.StringIO()):
                runner["main"]()
        before, after = seen
        context = runner["prepared_worker_context"](assets, "step", receipt)
        early, late = [p["messages"][0].pop("content") for p in seen]
        self.assertEqual(before, after)
        self.assertEqual(early.count(context), 1)
        self.assertTrue(late.endswith("\n" + context))
        self.assertEqual(early.replace("\n" + context, ""), late.removesuffix("\n" + context))
        self.assertLess(early.index(context), early.index("## Execute as Worker"))

    def test_local_read_is_scoped_to_the_file_actually_materialized(self):
        read = runpy.run_path(str(scripts / "task_model_turn.py"))["workspace_read"]
        files = {"结果.txt": "19"}
        for path in ("结果.txt", "./结果.txt", "/work/tasks/a/workspace/结果.txt"):
            self.assertEqual(read(files, "a", {"path": path}), {"content": "19"})
        for path in ("/work/tasks/b/workspace/结果.txt", "../结果.txt", "/etc/hosts", "missing"):
            self.assertIn("error", read(files, "a", {"path": path}))
        for args in ({}, {"path": 5}, {"path": "结果.txt", "other": "x"}):
            self.assertIsNone(read(files, "a", args))

    def test_workspace_read_distinguishes_local_output_from_public_catalog(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        turn = {"outputs": {"out.txt": "42"}, "taskId": "a", "snapshots": {"files_list": {"files": []}}}
        args = {"path": "out.txt"}
        call = {"id": "r1", "function": {"name": "read", "arguments": args}}
        self.assertEqual(tools["local_read"](call, turn, None, self.fail, self.fail), {"content": "42"})
        messages = []
        history = [{"call": call, "args": {"action": "read", "arguments": args}}]
        with patch.dict("os.environ", AT_EVAL_BACKEND="dashscope"):
            tools["append_reads"](messages, history, self.fail, turn)
        self.assertEqual(json.loads(messages[1]["content"]), {"content": "42"})
        self.assertEqual(messages[1]["tool_call_id"], "r1")
        self.assertEqual(turn["snapshots"]["files_list"], {"files": []})

    def test_parallel_reads_link_exact_artifacts_and_count_usage_once(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        files = {key: dict(name="out", taskId=key, version="v", truncated=False, text=key)
                 for key in ("a", "b")}
        turn = {"taskId": "parent", "artifacts": files}
        calls = [dict(id=key, function=dict(name="task", arguments=json.dumps(
            dict(action="files_read", taskId=key, artifactId=key, version="v")))) for key in files]
        initial = dict(message=dict(tool_calls=calls), prompt_eval_count=11, eval_count=2)
        validated = []

        def read(call):
            return tools["local_read"](call, turn, None, validated.append, self.fail)

        def chat(body):
            messages = body["messages"]
            self.assertEqual([m["role"] for m in messages], ["user", "assistant", "tool", "tool"])
            for call, response in zip(messages[1]["tool_calls"], messages[2:]):
                self.assertEqual(response["tool_call_id"], call["id"])
                self.assertEqual(json.loads(response["content"]), files[call["id"]])
            return dict(message={}, prompt_eval_count=19, eval_count=3)

        payload = dict(messages=[dict(role="user", content="check")])
        reply = tools["read_batch"](payload, initial, read, chat)
        self.assertEqual([r["taskId"] for r in validated], ["a", "b"])
        self.assertEqual(len(payload["messages"]), 1)
        self.assertEqual(reply["live_reads"], calls)
        self.assertEqual(reply["read_rounds"], 1)
        self.assertEqual((reply["prompt_eval_count"], reply["eval_count"]), (30, 5))
        self.assertEqual(reply["request_usage"], [
            dict(input=11, output=2, cached=None), dict(input=19, output=3, cached=None)])
        for override in (dict(action="complete"), dict(version="x"), dict(taskId="a"),
                         dict(team="other"), dict(offset=1), dict(limit=2)):
            calls[1]["function"]["arguments"] = dict(
                {"action": "files_read", "taskId": "b", "artifactId": "b"}, **override)
            self.assertIs(tools["read_batch"](payload, initial, read, self.fail), initial)

    def test_artifact_read_never_substitutes_an_ambiguous_or_partial_view(self):
        read = runpy.run_path(str(scripts / "task_model_turn.py"))["artifact_read"]
        view = dict(name="x", taskId="a", version="v", truncated=False, text="结果")
        args = dict(taskId="a", name="x")
        self.assertIsNone(read({"x": view, "y": view}, args))
        self.assertIsNone(read({"x": dict(view, truncated=True)}, args))
        self.assertIsNone(read({"x": view}, dict(args, limit=4)))
        self.assertEqual(read({"x": view}, dict(args, limit=6)), view)

    def test_verified_report_pages_use_versioned_utf8_offsets_including_eof(self):
        read = runpy.run_path(str(scripts / "task_model_turn.py"))["artifact_read"]
        view = dict(name="submission-report.md", taskId="step", text="结果", version="v",
                    nextOffset=6, truncated=False)
        args = dict(action="files_read", taskId="step", artifactId="report", limit=4)
        files = {"report": view}
        self.assertEqual(read(files, args), dict(view, text="结", nextOffset=3, truncated=True))
        self.assertIsNone(read(files, dict(args, offset=3)))
        for offset in (-1, 2, 7):
            self.assertIsNone(read(files, dict(args, offset=offset, version="v")))
        self.assertEqual(read(files, dict(args, offset=3, version="v")), dict(view, text="果"))
        self.assertEqual(read(files, dict(args, offset=6, version="v")), dict(view, text=""))
        self.assertEqual(view["text"], "结果")

    def test_multiple_calls_are_recorded_without_dispatch(self):
        calls = [{"function": {"name": name, "arguments": "{}"}}
                 for name in ("task_status", "task_review")]
        grade = bench["assess"]({"tool_calls": calls}, self.fail, "get", {})
        self.assertEqual(grade["calls"], calls)
        self.assertFalse(grade["valid"])

    def test_followup_replays_only_the_calls_and_public_results(self):
        append = runpy.run_path(str(scripts / "task_model_turn.py"))["append_reads"]
        messages = []
        reads = []
        for i, action in enumerate(("get", "files_list")):
            fn = {"name": "task", "arguments": json.dumps({"action": action, "taskId": "abc"})}
            reads.append({"call": {"index": 0, "id": str(i), "function": fn},
                          "args": json.loads(fn["arguments"]), "response": {"files": []}})
        with patch.dict("os.environ", AT_EVAL_BACKEND="dashscope"):
            append(messages, reads, lambda args, read: {"id": args["taskId"]})
        self.assertEqual([m["role"] for m in messages], ["assistant", "tool"] * 2)
        for index in range(2):
            call = messages[index * 2]["tool_calls"][0]
            self.assertEqual(call["function"], reads[index]["call"]["function"])
            self.assertNotIn("index", call)
            self.assertEqual(messages[index * 2 + 1]["tool_call_id"], str(index))
        self.assertEqual(json.loads(messages[1]["content"]), {"id": "abc"})
        self.assertEqual(json.loads(messages[3]["content"]), {"files": []})

    def test_catalog_preserves_the_complete_role_interface(self):
        cli = runpy.run_path(str(assets / "mcp/common/task_cli.py"))
        for role in ("manager", "leader", "worker", "remote-member"):
            props = cli["schema"](role)["inputSchema"]["properties"]
            self.assertCountEqual(props["action"]["enum"], cli["role_actions"](role))
            for action in cli["role_actions"](role):
                required, optional, repeated = cli["_ACTIONS"][action]
                for field in (*required, *optional, *repeated):
                    self.assertIn(field, props)
            self.assertNotIn("_nativeSource", props)

    def test_cases_cover_the_full_interface_without_answer_hints(self):
        for path in (bench["SUITE"], bench["SUITE"].with_name("task_native_blind.json")):
            with self.subTest(path=path):
                self.check_cases(json.loads(path.read_text()))

    def check_cases(self, cases):
        _, _, fn = bench["contract"](assets)
        names = fn["parameters"]["properties"]["action"]["enum"]
        self.assertCountEqual([c["expected"] for c in cases], names + ["wait"])
        self.assertEqual(len(cases), len(set(c["id"] for c in cases)))
        for c in cases:
            self.assertNotRegex(c["request"], r"[a-zA-Z_@{}]|调用工具|请选择动作")
            self.assertNotIn("action", c["record"])
            self.assertNotIn("expected", c["record"])
            self.assertIsInstance(c["match"], dict)

    def test_cross_domain_dialogues_keep_tool_names_out_of_the_conversation(self):
        for suite in ("task_native_fresh.json", "task_native_cross_model.json"):
            with self.subTest(suite=suite):
                self.check_blind_dialogues(json.loads(bench["SUITE"].with_name(suite).read_text()))

    def check_blind_dialogues(self, cases):
        _, _, fn = bench["contract"](assets)
        actions = fn["parameters"]["properties"]["action"]["enum"]
        self.assertCountEqual([c["expected"] for c in cases], actions + ["wait"])
        self.assertEqual(len(cases), len({c["id"] for c in cases}))
        for case in cases:
            # Real conversations include member names, units and file formats.
            for text in [case["request"], *(m["content"] for m in case["history"])]:
                self.assertNotRegex(text, r"调用工具|请选择动作|teamharness__|task_|taskId|action=|\b(" + "|".join(actions) + r")\b")
            self.assertFalse({"match", "expected", "action"} & case["record"].keys())

    def test_dialogue_preserves_history_and_separates_grading(self):
        cases = json.loads(bench["SUITE"].with_name("task_native_dialogues.json").read_text())
        self.check_cases(cases)
        _, system, fn = bench["contract"](assets)
        for case in cases:
            history = case["history"]
            self.assertGreaterEqual(len(history), 2)
            self.assertEqual([m["role"] for m in history], ["user", "assistant"] * (len(history) // 2))
            for m in history:
                self.assertEqual(set(m), {"role", "content"})
                self.assertNotRegex(m["content"], r"调用工具|请选择动作|taskId|action=")
            body = bench["payload"](system, fn, case["record"], case["request"], "example", 42, history)
            self.assertEqual(body["messages"][1:-1], history)
            self.assertEqual(body["messages"][-1]["content"], case["request"])
            self.assertNotIn("expected", body)
            self.assertNotIn("match", body)

    def test_unconstrained_native_request_does_not_contain_expected_result(self):
        _, system, fn = bench["contract"](assets)
        req = bench["payload"](system, fn, {"taskId": "a"}, "现在怎么样了？", "example", 42)
        self.assertNotIn("format", req)
        self.assertNotIn("tool_choice", req)
        self.assertEqual(req["messages"][-1], {"role": "user", "content": "现在怎么样了？"})
        self.assertEqual(req["tools"][0]["function"]["parameters"]["properties"]["action"]["enum"],
                         fn["parameters"]["properties"]["action"]["enum"])

    def test_dry_run_requires_real_parameters_and_never_executes(self):
        command, _, _ = bench["contract"](assets)
        def grade(args):
            message = {"tool_calls": [{"function": {"name": "task", "arguments": args}}]}
            return bench["assess"](message, command, "get", {"taskId": "alpha"})
        with patch("subprocess.run", side_effect=AssertionError):
            self.assertTrue(grade(json.dumps(dict(action="get", taskId="alpha")))["valid"])
            self.assertFalse(grade(dict(action="get", taskId="wrong"))["valid"])
            self.assertFalse(grade(dict(action="get"))["valid"])
            self.assertTrue(grade(dict(action="get", taskId="alpha", offset=6, limit=2))["valid"])
            self.assertFalse(grade(dict(action="get", taskId="alpha", offset=-1))["valid"])
            self.assertFalse(grade(dict(action="get", taskId="alpha", unexpected=1))["valid"])
            self.assertFalse(grade("invalid")["valid"])
            self.assertFalse(bench["assess"]({}, command, "get", {})["valid"])
            self.assertTrue(bench["assess"]({}, command, "wait", {})["valid"])

    def test_mcp_exposes_competing_tools_and_uses_native_input_reference(self):
        command, _, fn = bench["contract"](assets)
        tools = bench["mcp_tools"](assets, fn)
        names = {tool["function"]["name"] for tool in tools}
        self.assertTrue({"teamharness__task", "teamharness__message"} <= names)
        receipts = runpy.run_path(str(assets / "mcp/common/task_receipt.py"))
        record = dict(eventId="$message", sender="@user:local", roomId="!room:local")
        visible = bench["public_record"](receipts, record)
        self.assertNotIn("eventId", visible)
        self.assertIn("inputId", visible)
        for ref, valid in [(visible["inputId"], True), (record["eventId"], False)]:
            args = dict(action="create", leader="lead", title="展示", inputId=ref)
            message = {"tool_calls": [{"function": {"name": "teamharness__task", "arguments": args}}]}
            result = bench["assess"](message, command, "create", {}, record, receipts, "teamharness__task")
            self.assertEqual(result["valid"], valid)
            self.assertNotIn("_nativeSource", args)

    def test_equal_totals_do_not_hide_status_first_or_argument_regressions(self):
        passed = [dict(id=str(i), action="complete", expected="complete", valid=True) for i in range(4)]
        reads = dict(passed[0], action="get", valid=False)
        invalid = dict(passed[1], valid=False, mismatch=["artifacts"])
        none = dict(passed[2], action="wait", no_call=True, valid=False)
        many = dict(passed[3], action="multiple", valid=False)
        before = [*passed[:2], none, many]
        after = [reads, invalid, *passed[2:]]
        self.assertEqual(bench["decision_changes"](before, after), {
            "lost": {"status_first": ["0"], "arguments": ["1"]},
            "gained": {"no_call": ["2"], "multiple_calls": ["3"]},
        })
        self.assertEqual(bench["first_decision"](dict(reads, error="unknown tool")), "other")
        with self.assertRaises(ValueError):
            bench["decision_changes"](before, after[::-1])

    def test_leader_receives_validated_ready_evidence_without_raw_file_contents(self):
        prepare = runpy.run_path(str(scripts / "task_model_turn.py"))["prepared_leader_context"]
        node = dict(taskId="step", status="completed")
        child = dict(id="step", kind="execution", mainTaskId="parent", status="completed",
                     submissionId="dispatch", resultStatus="SUCCESS",
                     handoff=dict(actorRole="worker", actorName="editor", submissionId="dispatch"),
                     candidate=dict(id="dispatch", summary="Verified result", report="Private body",
                                    artifacts=[dict(name="out.txt", artifactId="artifact", version="v1")]))
        receipt = dict(task=dict(id="parent", kind="main", status="in_progress", nodes=[node],
                                 acceptedResults=[child]))
        before = json.dumps(receipt)
        result = prepare(assets, "parent", receipt)
        self.assertNotIn("Private body", result)
        self.assertIn("Verified result", result)
        view = json.loads(result.rsplit("\n", 1)[1])
        self.assertEqual(view["nodes"][0]["artifacts"], child["candidate"]["artifacts"])
        self.assertNotIn("acceptedResults", result)
        self.assertEqual(json.dumps(receipt), before)
        with self.assertRaises(ValueError):
            prepare(assets, "foreign", receipt)
        child["submissionId"] = "newer"
        with self.assertRaises(ValueError):
            prepare(assets, "parent", receipt)

    def test_real_validation_feedback_preserves_choice_and_accounts_for_retry(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        turn = dict(stage="ready", role="leader", taskId="main", preparation=dict(task=dict(
            acceptedResults=[dict(id="step", status="completed", mainTaskId="main", submissionId="s")])))
        wrong = dict(action="reject", taskId="step", submissionId="s", note="old release")
        right = dict(action="rework", taskId="step", submissionId="s", spec="publish the current build",
                     note="old release")

        def reply(identity, args):
            call = dict(id=identity, function=dict(name="task", arguments=json.dumps(args)))
            return dict(message=dict(tool_calls=[call]), prompt_eval_count=12, eval_count=4)

        def validate(call):
            return tools["native_feedback"](assets, turn, call["function"]["arguments"], lambda args: None)

        def chat(payload):
            failure = json.loads(payload["messages"][-1]["content"])
            self.assertEqual(failure["effect"], "none")
            self.assertIn("no prepared candidate", failure["message"])
            return reply("second", right)

        result = tools["read_batch"](dict(messages=[]), reply("first", wrong), validate, chat, prepared=True)
        self.assertEqual(result["native_errors"][0]["call"]["id"], "first")
        self.assertEqual(result["live_reads"], [])
        self.assertEqual(result["prompt_eval_count"], 24)
        self.assertEqual(result["eval_count"], 8)
        self.assertEqual(json.loads(result["message"]["tool_calls"][0]["function"]["arguments"]), right)

    def test_parallel_worker_reads_keep_local_file_and_dependency_separate(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        view = dict(taskId="source", name="units.txt", version="v", text="13", truncated=False)
        turn = dict(taskId="next", outputs={"units.txt": "26"}, artifacts={"proof": view})
        calls = [dict(id="local", function=dict(name="read", arguments=dict(path="units.txt"))),
                 dict(id="input", function=dict(name="task", arguments=dict(
                     action="files_read", taskId="source", artifactId="proof", version="v")))]
        result = dict(message=dict(tool_calls=calls), prompt_eval_count=1, eval_count=1)

        def chat(body):
            local, source = body["messages"][-2:]
            self.assertEqual(json.loads(local["content"]), {"content": "26"})
            self.assertEqual(json.loads(source["content"]), view)
            return dict(message={}, prompt_eval_count=2, eval_count=1)

        def read(call):
            return tools["local_read"](call, turn, None, lambda _: None, self.fail)

        reply = tools["read_batch"](dict(messages=[]), result, read, chat)
        self.assertEqual(reply["live_reads"], calls)
        calls[1]["function"]["arguments"]["taskId"] = "next"
        self.assertIs(tools["read_batch"](dict(messages=[]), result, read, self.fail), result)

    def test_prepared_leader_follows_read_batches_without_dropping_earlier_results(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        turn = dict(taskId="parent", snapshots={"get": {"task": {"id": "parent"}}},
                    children={k: {"get": {"task": {"id": k}}} for k in ("a", "b")})

        def read(call):
            return tools["local_read"](call, turn, None, lambda _: None, lambda args, f: f(args))

        def reply(*ids):
            calls = [dict(id="call-" + k, function=dict(name="task", arguments=dict(action="get", taskId=k)))
                     for k in ids]
            return dict(message=dict(tool_calls=calls), prompt_eval_count=4, eval_count=3)

        replies = iter([reply("parent"), reply("foreign")])
        histories = []

        def chat(body):
            histories.append([json.loads(item["content"])["task"]["id"] for item in body["messages"]
                              if item["role"] == "tool"])
            return next(replies)

        result = tools["read_batch"](dict(messages=[]), reply("a", "b"), read, chat, prepared=True)
        self.assertEqual(histories, [["a", "b"], ["a", "b", "parent"]])
        self.assertEqual((result["prompt_eval_count"], result["eval_count"]), (12, 9))
        self.assertEqual(result["read_rounds"], 2)
        self.assertEqual(len(result["live_reads"]), 3)
        self.assertEqual(result["message"]["tool_calls"][0]["id"], "call-foreign")
        self.assertIsNone(read(dict(function=dict(name="task", arguments=dict(action="cancel", taskId="a")))))

    def test_prepared_model_cannot_loop_on_same_read_indefinitely(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))

        def repeat(_):
            call = dict(id="r", function=dict(name="task", arguments=dict(action="get", taskId="main")))
            return dict(message=dict(tool_calls=[call]), prompt_eval_count=5, eval_count=1)

        result = tools["read_batch"](dict(messages=[]), repeat(None), lambda _: {}, repeat, prepared=True)
        self.assertEqual(result["read_rounds"], 3)
        self.assertEqual(result["prompt_eval_count"], 20)
        self.assertEqual(result["eval_count"], 4)

    def test_publication_defaults_match_native_bridge_without_mutating_model_call(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        cli = runpy.run_path(str(assets / "mcp/common/task_cli.py"))
        upload = dict(action="files_put", taskId="x", source="data.csv", kind="output")
        with patch.dict(cli["run"].__globals__, {"_run": lambda args: args}), patch.dict(
                "os.environ", {"AGENTTEAMS_CONTROLLER_URL": "", "TEAMHARNESS_SHARED_DIR": "/work"}):
            for args in (upload, dict(upload, name="renamed.csv"), dict(upload, source="sub/file.txt")):
                self.assertEqual(tools["task_defaults"](args), cli["run"](args))
            self.assertNotIn("name", upload)
            command, _, _ = bench["contract"](assets)
            command(tools["task_defaults"](upload))
            with self.assertRaisesRegex(ValueError, "relative"):
                command(tools["task_defaults"](dict(upload, source="../data.csv")))
            with self.assertRaisesRegex(ValueError, "name required"):
                command(tools["task_defaults"](dict(upload, name="")))

    def test_batch_budget_applies_to_total_reads_in_any_grouping(self):
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        def result(*ids):
            calls = [dict(id=x, function=dict(name="task", arguments=dict(action="get", taskId=x))) for x in ids]
            return dict(message=dict(tool_calls=calls), prompt_eval_count=5, eval_count=2)

        for batches in ([("a", "b", "c")], [("a",), ("b", "c")], [("a",), ("b",), ("c",)]):
            replies = iter([result(*batch) for batch in batches] + [result("extra")])
            def chat(body):
                return next(replies)

            r = tools["read_batch"](dict(messages=[]), next(replies), lambda call: {}, chat,
                                    prepared=True, budget=3)
            self.assertEqual([c["id"] for c in r["live_reads"]], ["a", "b", "c"])
            self.assertEqual(r["message"]["tool_calls"][0]["id"], "extra")
            self.assertEqual(r["prompt_eval_count"], 5 * (len(batches) + 1))

    def test_download_requires_correct_upstream_identity_and_verified_bytes(self):
        import hashlib
        tools = runpy.run_path(str(scripts / "task_model_turn.py"))
        version = hashlib.sha256(b"23").hexdigest()
        view = dict(name="count.txt", taskId="upstream", text="23", truncated=False, version=version)
        turn = dict(taskId="current", batchViews={"get": {}}, outputs={"count.txt": "46"}, artifacts={"file": view})
        def read(tool, **args):
            return tools["local_read"](dict(function=dict(name=tool, arguments=args)), turn, None,
                                       lambda _: None, self.fail)

        args = dict(action="files_get", taskId="upstream", artifactId="file", version=version)
        for override in (dict(taskId="current"), dict(artifactId="other"), dict(team="other"), dict(version="old")):
            self.assertIsNone(read("task", **dict(args, **override)))
        self.assertNotIn("downloads", turn)
        receipt = read("task", **args)
        self.assertNotIn("text", receipt)
        self.assertEqual(read("read", path=receipt["localPath"]), {"content": "23"})
        self.assertEqual(read("read", path="count.txt"), {"content": "46"})
        view["text"] = "changed"
        self.assertIsNone(read("task", **args))
