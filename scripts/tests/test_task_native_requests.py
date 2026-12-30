import json
from pathlib import Path
import runpy
import sys
import unittest
from unittest.mock import patch

scripts = Path(__file__).resolve().parents[1]
with patch.object(sys, "path", [str(scripts), *sys.path]):
    bench = runpy.run_path(str(scripts / "evaluate_task_native.py"))
assets = scripts.parent / "plugins/teamharness"


class NativeRequestTest(unittest.TestCase):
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
