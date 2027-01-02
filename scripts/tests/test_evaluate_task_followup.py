import hashlib
import json
from pathlib import Path
import runpy
import sys
import unittest
from unittest.mock import patch

scripts = Path(__file__).resolve().parents[1]
with patch.object(sys, "path", [str(scripts), *sys.path]):
    replay = runpy.run_path(str(scripts / "evaluate_task_followup.py"))["replay"]


class FollowupTest(unittest.TestCase):
    def test_only_replays_actual_lookups_without_oracle(self):
        calls = []
        raw = json.dumps([dict(id="x1", context="项目已登记", request="进行得怎么样？")]).encode()
        trial = dict(contracts={"before": hashlib.sha256(b"rules").hexdigest()},
                     suite=hashlib.sha256(raw).hexdigest(), model="local", seed=42,
                     cases=[dict(id="x1", expected="SECRET", before=dict(action="get")),
                            dict(id="x2", expected="get", before=dict(action="wait"))])
        with patch.dict(replay.__globals__, {"contract": lambda _: ("rules", ["get", "wait"]),
                                             "predict": calls.append}):
            rows = replay(trial, raw, None, "before", 1)
            self.assertEqual(len(rows), 1)
            self.assertNotIn("SECRET", str(calls))
            self.assertNotIn("x1", str(calls))
            self.assertEqual(calls[0]["messages"][-1]["content"], "当前记录：项目已登记")
            with self.assertRaises(ValueError):
                replay(trial, raw + b" ", None, "before", 1)
