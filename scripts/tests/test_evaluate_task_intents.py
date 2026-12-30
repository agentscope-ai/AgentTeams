import json
from collections import Counter
from pathlib import Path
import runpy
import unittest

bench = runpy.run_path(str(Path(__file__).resolve().parents[1] / "evaluate_task_intents.py"))


class TaskIntentTest(unittest.TestCase):
    def test_all_original_verbs_are_uniquely_selectable(self):
        cli = runpy.run_path(str(bench["ASSETS"] / "mcp/common/task_cli.py"))
        tool = cli["schema"]("leader")["inputSchema"]["properties"]
        self.assertNotIn("operation", tool)
        self.assertCountEqual(tool["action"]["enum"], cli["role_actions"]("leader"))
        self.assertEqual(len(tool["action"]["enum"]), 17)
        self.assertNotIn("submit", tool["action"]["enum"])

    def test_leader_has_balanced_natural_requests_without_answer_hints(self):
        for name in ("task_intents_heldout.json", "task_intents_transfer.json"):
            with self.subTest(suite=name):
                self.check_suite(json.loads(bench["CASES"].with_name(name).read_text()))

    def check_suite(self, cases):
        system, choices = bench["contract"](bench["ASSETS"])
        bench["validate"](cases, choices)
        self.assertEqual(Counter(c["expected"] for c in cases), Counter({k: 2 for k in choices}))
        for case in cases:
            body = bench["payload"](system, choices, case["context"], case["request"], "local", 42)
            user = body["messages"][-1]["content"]
            self.assertEqual(user, case["context"] + "\n\n" + case["request"])
            self.assertNotRegex(user, r"[a-zA-Z_@{}]|调用工具|强制结束|请选择动作")
            self.assertNotIn(case["id"], user)
            self.assertEqual(body["format"]["properties"]["action"]["enum"], choices)
            self.assertNotIn("expected", body)

    def test_new_mistake_is_visible_even_if_overall_accuracy_is_flat(self):
        def sample(key, expected, old, new):
            return dict(id=key, expected=expected, before=dict(action=old, input_tokens=15),
                        after=dict(action=new, input_tokens=8))
        report = bench["score"]([sample("one", "get", "plan", "get"),
                                 sample("two", "wait", "wait", "cancel")])
        self.assertEqual(report["regressions"], ["two"])
        self.assertEqual(report["improvements"], ["one"])
        self.assertEqual(report["after"]["sensitive_mistakes"], ["two"])
        self.assertEqual(report["after"]["confusions"], {"wait -> cancel": 1})

    def test_single_revision_has_no_fictitious_pair(self):
        sample = dict(id="one", expected="wait", before=dict(action="wait", input_tokens=20))
        result = bench["score"]([sample], ("before",))
        self.assertEqual(set(result), {"before"})
        self.assertEqual(result["before"]["correct"], 1)

    def test_invalid_suite_does_not_produce_a_score(self):
        cases = json.loads(bench["CASES"].read_text())
        _, actions = bench["contract"](bench["ASSETS"])
        with self.assertRaises(ValueError):
            bench["validate"](cases + cases[:1], actions)
        with self.assertRaises(ValueError):
            bench["validate"]([c for c in cases if c["expected"] != "wait"], actions)
