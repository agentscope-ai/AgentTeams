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
    def test_groups_partition_controls_but_do_not_change_commands(self):
        cli = runpy.run_path(str(assets / "mcp/common/task_cli.py"))
        groups = cli["_LEADER_GROUPS"]
        self.assertEqual(len(groups), 8)
        names = [name for group in groups.values() for name in group]
        self.assertCountEqual(names, cli["role_actions"]("leader"))
        self.assertEqual(len(names), len(set(names)))
        for role in ("worker", "manager", "remote-member"):
            props = cli["schema"](role)["inputSchema"]["properties"]
            self.assertCountEqual(props["action"]["enum"], cli["role_actions"](role))

    def test_usage_tracks_the_cli_and_only_advertises_role_fields(self):
        cli = runpy.run_path(str(assets / "mcp/common/task_cli.py"))
        props = cli["schema"]("leader")["inputSchema"]["properties"]
        for action in cli["role_actions"]("leader"):
            usage = cli["_action_usage"](action)
            self.assertIn(usage, props["action"]["description"])
            required, optional, repeated = cli["_ACTIONS"][action]
            for field in (*required, *optional, *repeated):
                self.assertIn(field, props)
                self.assertIn(field, usage)
            self.assertEqual("taskId" in usage, action != "create")
            self.assertNotIn("_native", usage)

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
