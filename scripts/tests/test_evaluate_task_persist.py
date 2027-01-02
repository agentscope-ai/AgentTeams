import json
from pathlib import Path
import runpy
import sys
import unittest
from unittest.mock import patch

scripts = Path(__file__).resolve().parents[1]
with patch.object(sys, "path", [str(scripts), *sys.path]):
    diagnostic = runpy.run_path(str(scripts / "evaluate_task_persist.py"))


class ScheduledModelTest(unittest.TestCase):
    def test_real_observer_drives_serial_and_parallel_coverage_from_fresh_snapshots(self):
        live, *turns = diagnostic["checks"](scripts.parent, extended=True)
        self.assertEqual(live[3]["persistCheck"], {})
        self.assertEqual([t[1] for t in turns], list(range(2, 11)))
        targets = [t[3]["persistCheck"]["inspectReview"] for t in turns]
        self.assertEqual({ids[0] for ids in targets}, {f"branch-{i}" for i in range(7)})
        self.assertEqual([i for ids in targets[:3] for i in ids], [f"branch-{i}" for i in range(7)])
        for status, tick, fact, snapshot, text in turns:
            self.assertEqual(snapshot["persist"]["details"]["sequence"], tick)
            self.assertIn(snapshot["persist"]["goal"], text)
            self.assertIn("NO_REPLY", text)
            self.assertNotIn("branch-", text)
            self.assertNotIn("expected", snapshot)

    def test_tools_are_never_executed_and_responses_are_not_inherited(self):
        def chat(body):
            self.assertEqual([m["role"] for m in body["messages"]], ["system", "user"])
            self.assertNotIn("previous-answer", json.dumps(body))
            self.assertNotIn("tool_choice", body)
            self.assertEqual(len(body["tools"]), 8)
            calls = [
                dict(function=dict(name="task_status", arguments={"taskId": "previous-answer"})),
                dict(function=dict(name="task_finish", arguments={"taskId": "quarter", "action": "cancel",
                                                                  "reason": "previous-answer"})),
            ]
            return dict(message=dict(tool_calls=calls), prompt_eval_count=11, eval_count=7)

        trial = diagnostic["trial"]
        with patch.dict(trial.__globals__, chat=chat), patch("subprocess.Popen", side_effect=AssertionError):
            rows = list(trial(scripts.parent, "fixture", True))
        self.assertEqual(len(rows), 4)
        for row in rows:
            self.assertEqual([c["action"] for c in row["calls"]], ["get", "cancel"])
            self.assertFalse(row["calls"][1]["validRead"])
            self.assertEqual(row["input"] + row["output"], 18)
