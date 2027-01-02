import json
from pathlib import Path
import runpy
import unittest
from unittest.mock import patch
from subprocess import CompletedProcess

bench = runpy.run_path(str(Path(__file__).resolve().parents[1] / "evaluate_collaboration.py"))


class EvaluationTest(unittest.TestCase):
    def row(self, **fields):
        return json.dumps(dict({"trial": "1", "case": "single", "harness": "hermes", "model": "a",
                                "input_tokens": 20, "tool_calls": 2, "elapsed_ms": 30,
                                "success": True, "quality": 1}, **fields))

    def report(self, *rows):
        return dict(cases=bench["CASES"], passed=dict.fromkeys(bench["CASES"], True),
                    encoding="o200k_base", tokens={"worker": 5}, observations=bench["observed"](rows))

    def test_comparison(self):
        old = self.report(self.row(), self.row(trial="2"))
        new = self.report(self.row(trial="2"), self.row(success=False, quality=0, tool_calls=6))
        new["passed"]["approval"] = False
        new["tokens"]["worker"] = 3
        changes = bench["compare"](new, old)
        self.assertEqual(changes["regressions"], ["approval"])
        self.assertEqual(changes["tokens"]["worker"], -2)
        means = changes["observations"][0]["means"]
        self.assertEqual((means["success"], means["quality"], means["tool_calls"]), (-0.5, -0.5, 2))

    def test_offsetting_outcomes_are_matched_by_id(self):
        old = self.report(self.row(), self.row(trial="2", success=False, quality=0))
        new = self.report(self.row(trial="2"), self.row(success=False, quality=0))
        changes = bench["compare"](new, json.loads(json.dumps(old)))
        group = changes["observations"][0]
        self.assertEqual(group["means"]["success"], 0)
        self.assertEqual(group["pass_to_fail"], ["1"])
        self.assertEqual(group["fail_to_pass"], ["2"])
        self.assertEqual(changes["regressions"], [])

    def test_same_trial_id_in_different_cases(self):
        old = self.report(self.row(), self.row(case="recovery", success=False))
        new = self.report(self.row(case="recovery"), self.row(success=False))
        groups = bench["compare"](new, old)["observations"]
        self.assertEqual({g["case"]: (g["pass_to_fail"], g["fail_to_pass"]) for g in groups},
                         {"single": (["1"], []), "recovery": ([], ["1"])})

    def test_unchanged_and_unavailable_outcomes_are_distinct(self):
        old = self.report(self.row())
        new = self.report(self.row())
        group = bench["compare"](new, old)["observations"][0]
        self.assertEqual((group["pass_to_fail"], group["fail_to_pass"]), ([], []))
        del old["observations"][0]["success_by_trial"]
        legacy = bench["compare"](new, old)["observations"][0]
        self.assertNotIn("pass_to_fail", legacy)
        self.assertNotIn("fail_to_pass", legacy)
        self.assertEqual(legacy["means"], group["means"])

    def test_malformed_outcomes(self):
        old = self.report(self.row())
        for outcomes in (None, {}, {"other": True}, {"1": "false"}, {"1": 1}):
            old["observations"][0]["success_by_trial"] = outcomes
            with self.assertRaises(ValueError):
                bench["compare"](self.report(self.row()), old)

    def test_invalid_samples(self):
        for rows in ([], [self.row(), self.row()], [self.row(quality=2)], [self.row(tool_calls=-1)],
                     [self.row(success="false")], [self.row(case="missing")]):
            with self.assertRaises(ValueError):
                bench["observed"](rows)

    def test_incomparable(self):
        for field in ("model", "trial", "harness"):
            with self.assertRaises(ValueError):
                bench["compare"](self.report(self.row(**{field: "b"})), self.report(self.row()))

    @patch("subprocess.run")
    def test_skips_and_missing_tests_fail(self, run):
        events = [dict(Action=action, Test=bench["CASES"][case])
                  for case, action in (("single", "pass"), ("parallel", "skip"))]
        run.return_value = CompletedProcess([], 0, "\n".join(map(json.dumps, events)))
        passed = bench["protocol"]()
        self.assertTrue(passed["single"])
        self.assertFalse(passed["parallel"])
        self.assertFalse(passed["recovery"])
