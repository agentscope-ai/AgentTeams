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

        totals = report["after"]["comparable_totals"]
        self.assertEqual(totals["total_tokens"], 130)
        self.assertEqual(totals["by_actor"]["lead-cr"], {"input": 120, "output": 10})

        self.assertEqual(totals["by_stage"], {"handoff": {"input": 120, "output": 10}})
        self.assertEqual(report["after"]["reported_usage"], {
            "total_tokens": 650, "failed_case_tokens": 390, "tokens_per_delivery": 325,
        })

    def test_rework_starts_new_review_and_preserves_native_feedback_usage(self):
        lines = []
        for name in bench["TEXT_CASES"]:
            lines.extend([
                'actor=lead-cr stage=ready {"args":{"action":"rework"},"native_errors":[{}],"input_tokens":22,"output_tokens":4,"read_rounds":1}',
                'actor=lead-cr stage=ready {"args":{"action":"complete"},"input_tokens":10,"output_tokens":4,"request_usage":[{"input":10,"output":4,"cached":3}]}',
                ' DELIVERY status=completed recipient=default artifacts=2',
                f'TEAM case={name} success=true input=32 output=8 calls=3 turns=3 elapsed_ms=50',
            ])
        results = bench["parse"](lines + ["--- PASS: TestLocalModelTeam (2.30s)"], require_delivery=True)
        self.assertEqual(results["copy"]["turns"][0]["native_error_count"], 1)
        self.assertEqual(results["copy"]["turns"][1]["input_breakdown"]["initial"], 10)
        with self.assertRaisesRegex(ValueError, "Different team case sets"):
            bench["compare"](results, self.sample({"parallel"}))

    def test_live_reads_count_once_without_duplicating_usage(self):
        lines = []
        for name in bench["CASES"]:
            lines += ['actor=lead-cr stage=handoff {"input_tokens":22,"output_tokens":4,"live_reads":[{"function":{"name":"task_status"}}]}',
                      f'TEAM case={name} success=false input=22 output=4 calls=1 turns=2 elapsed_ms=50']
        results = bench["parse"](lines + ["--- FAIL: TestLocalModelTeam (2.30s)"])
        self.assertEqual(bench["compare"](results, results)["before"]["reported_usage"]["total_tokens"], 130)

    def test_parallel_reads_share_one_inference_round(self):
        lines = []
        for name in bench["CASES"]:
            lines += ['actor=lead-cr stage=ready {"input_tokens":22,"output_tokens":4,"live_reads":[{},{}],"read_rounds":1}',
                      f'TEAM case={name} success=true input=22 output=4 calls=3 turns=2 elapsed_ms=50']
        results = bench["parse"](lines + ["--- PASS: TestLocalModelTeam (2.30s)"])
        totals = bench["compare"](results, results)["before"]["comparable_totals"]
        self.assertEqual((totals["calls"], totals["total_tokens"]), (15, 130))

    def test_invalid_usage_is_not_a_score(self):
        with self.assertRaisesRegex(ValueError, "Inconsistent token"):
            bench["parse"](['actor=lead-cr stage=handoff {"input_tokens":99,"output_tokens":3}',
                            'TEAM case=parallel success=true input=4 output=3 calls=1 turns=1 elapsed_ms=5'])

    def test_missing_evidence_is_not_a_score(self):
        with self.assertRaises(ValueError):
            bench["parse"]([])
        failed = self.sample(set())
        result = bench["compare"](failed, failed)["before"]
        self.assertIsNone(result["comparable_totals"])
        self.assertIsNone(result["reported_usage"]["tokens_per_delivery"])

    def sample(self, passed):
        lines = []
        for name in bench["CASES"]:
            lines += ['actor=lead-cr stage=handoff {"input_tokens":120,"output_tokens":10,"args":{"action":"plan"}}',
                      f'TEAM case={name} success={str(name in passed).lower()} input=120 output=10 calls=1 turns=1 elapsed_ms=50']
        return bench["parse"](lines + ["--- FAIL: TestLocalModelTeam (2.30s)"])

    def test_same_read_is_only_repeated_in_the_same_actor_decision(self):
        status = dict(function=dict(name="task_status", arguments='{"taskId":"root"}'))
        same = dict(function=dict(name="task_status", arguments={"taskId": "root"}))
        child = dict(function=dict(name="task_status", arguments={"taskId": "child"}))
        finish = dict(function=dict(name="task_finish", arguments={"action": "complete"}))
        reads = bench["read_counts"]([
            dict(actor="lead", stage="handoff", requested_calls=[status]),
            dict(actor="lead", stage="ready", requested_calls=[status, child, same, finish]),
            dict(actor="other", stage="ready", requested_calls=[same]),
        ])
        self.assertEqual(reads, {"counts": {"get": 5}, "exact_repeats": 1})

    def test_status_lookup_keeps_verified_delivery_and_unverified_run_separate(self):
        cases = self.sample({"parallel", "dependency"})
        for case in ("parallel", "lookup"):
            cases[case]["reads"]["counts"]["get"] = 1
        report = bench["compare"](cases, cases)
        self.assertEqual(report["after"]["passed"], 2)
        self.assertEqual(report["regressions"], [])
        self.assertEqual(report["after"]["status_paths"], {
            "delivered_after_lookup": ["parallel"],
            "unverified_after_lookup": ["lookup"],
            "delivered_without_lookup": ["dependency"],
        })

    def test_final_delivery_requires_a_unique_receipt_in_each_case(self):
        marker = 'fixture.go:10: DELIVERY status=completed recipient=default artifacts=2'
        def logs(first):
            lines = []
            for i, name in enumerate(sorted(bench["CASES"])):
                lines.extend(first if i == 0 else [marker])
                lines.append(f'TEAM case={name} success=true input=0 output=0 calls=0 turns=0 elapsed_ms=0')
            return lines + ["--- PASS: TestLocalModelTeam (2.30s)"]

        self.assertEqual(len(bench["parse"](logs([marker]), require_delivery=True)), 5)
        for invalid in ([], [marker, marker], [marker.replace("default", "worker")],
                        [marker.replace("completed", "pending")], [marker.replace("=2", "=1")]):
            with self.assertRaisesRegex(ValueError, "delivery receipt"):
                bench["parse"](logs(invalid), require_delivery=True)

    def test_cost_does_not_double_count_cache_or_cumulative_thread_events(self):
        split = bench["input_breakdown"]
        raw = dict(input_tokens=300, output_tokens=8)
        steps = [dict(input=100, output=3, cached=0), dict(input=200, output=5, cached=90)]
        events = [dict(input=100, output=3, cached=0, last_input=100),
                  dict(input=300, output=8, cached=90, last_input=200)]
        for fields in (dict(request_usage=steps), dict(usage_events=events)):
            self.assertEqual(split(dict(raw, **fields), False), dict(initial=100, additional=200, cached=90, uncached=210))
            self.assertEqual(split(dict(raw, **fields), True)["additional"], 300)
        self.assertIsNone(split(raw, False)["cached"])
        self.assertIsNone(split(dict(raw, usage_events=events[1:]), False)["initial"])
        with self.assertRaisesRegex(ValueError, "Inconsistent"):
            split(dict(raw, request_usage=steps[:1]), False)

    def test_cache_is_token_weighted_and_unknown_trials_stay_unknown(self):
        trials = [{"turns": [dict(input=n, input_breakdown=dict(
            initial=n, additional=0, cached=c, uncached=n-c))]} for n, c in [(100, 0), (900, 800)]]
        aggregate = bench["aggregate_inputs"]
        self.assertEqual(aggregate(trials)["cache_hit_ratio"], 0.8)
        self.assertEqual(aggregate(trials[:1])["cache_hit_ratio"], 0)
        trials[0]["turns"][0]["input_breakdown"].update(cached=None, uncached=None)
        self.assertIsNone(aggregate(trials)["cache_hit_ratio"])
        self.assertEqual(aggregate(trials)["initial"], 1000)
