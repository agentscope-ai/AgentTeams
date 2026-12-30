import runpy
from pathlib import Path
import unittest

bench = runpy.run_path(str(Path(__file__).resolve().parents[1] / "summarize_task_team.py"))


class TeamLogTest(unittest.TestCase):
    def test_only_successful_pairs_enter_cost_comparison(self):
        before = self.sample({"dependency", "parallel"})
        after = self.sample({"lookup", "parallel"})
        report = bench["compare"](before, after)
        self.assertEqual(report["both_passed"], ["parallel"])
        self.assertEqual(report["regressions"], ["dependency"])
        self.assertEqual(report["improvements"], ["lookup"])
        self.assertEqual(report["after"]["comparable_totals"]["input"], 120)

    def test_missing_evidence_is_not_a_score(self):
        with self.assertRaises(ValueError):
            bench["parse"]([])
        failed = self.sample(set())
        self.assertIsNone(bench["compare"](failed, failed)["before"]["comparable_totals"])

    def sample(self, passed):
        lines = []
        for name in bench["CASES"]:
            lines += ['actor=lead-cr stage=handoff {"args":{"action":"plan"}}',
                      f'TEAM case={name} success={str(name in passed).lower()} input=120 output=10 calls=1 turns=1 elapsed_ms=50']
        return bench["parse"](lines + ["--- FAIL: TestLocalModelTeam (2.30s)"])
