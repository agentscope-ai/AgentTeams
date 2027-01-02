"""All views must preserve the role vocabulary and the public argument types."""
import runpy
import unittest
from pathlib import Path

common = Path(__file__).resolve().parents[2] / "plugins/teamharness/mcp/common"
cli = runpy.run_path(str(common / "task_cli.py"))
views = runpy.run_path(str(common / "task_groups.py"))


class TaskViewsTest(unittest.TestCase):
    def test_partition_and_parameters(self):
        original = cli["schema"]("leader")["inputSchema"]["properties"]
        tools = views["functions"](cli)
        self.assertEqual(len(tools), 8)
        actions = []
        for tool in tools:
            fn = tool["function"]
            name = fn["name"]
            choices, _ = views["GROUPS"][name]
            actions.extend(choices)
            props = fn["parameters"]["properties"]
            self.assertTrue(set(fn["parameters"]["required"]) <= set(props))
            if len(choices) == 1:
                self.assertNotIn("action", props)
            else:
                self.assertEqual(props["action"]["enum"], list(choices))
            for field, item in props.items():
                if field == "action":
                    continue  # Each group has its own action enum and function description.
                expected = original[field]
                if field == "taskId":
                    expected = dict(expected, description=views["TARGETS"][name])
                elif field == "team" and field in fn["parameters"]["required"]:
                    expected = dict(expected, description="Registered team that owns the execution.")
                # Preserve nested help as well as the wire format, including DAG node fields.
                self.assertEqual(item, expected, (name, field))
            self.assertTrue(fn["description"].strip())
            for action in choices:
                required, optional, repeated = cli["_ACTIONS"][action]
                self.assertTrue(set((*required, *optional, *repeated)) <= set(props))
                args = {} if len(choices) == 1 else {"action": action}
                self.assertEqual(views["canonical"](name, args), {"action": action})
        self.assertCountEqual(actions, cli["role_actions"]("leader"))
        self.assertEqual(original, cli["schema"]("leader")["inputSchema"]["properties"])

    def test_native_receipt_bindings_remain_optional(self):
        schemas = {f["function"]["name"]: f["function"]["parameters"] for f in views["functions"](cli)}
        self.assertNotIn("submissionId", schemas["task_review"]["required"])
        self.assertNotIn("taskId", schemas["task_files"]["required"])
        self.assertTrue({"team", "main", "generation", "reason"} <= set(schemas["task_recovery"]["required"]))
