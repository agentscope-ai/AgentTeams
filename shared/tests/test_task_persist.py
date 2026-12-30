import sys
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import task_persist as persist


class PersistTests(unittest.TestCase):
    def setUp(self):
        self.checks = Mock(member="leader")
        self.checks.parent.poll.return_value = None
        self.checks.readiness.return_value = {"status": "ready"}
        self.checks.is_busy.return_value = False
        self.loop = persist.PersistLoop(self.checks)
        self.row = {"id": "main", "persist": {"mode": "follow_up", "generation": "1"},
                    "steps": [["child", "assigned"]], "ready": False}
        self.worker = {"role": "team_leader", "phase": "Running", "state": "Running"}

    def test_schedule_and_busy_guard(self):
        self.checks.controller.side_effect = [{"tasks": [self.row]}, self.worker]
        self.checks.is_busy.return_value = True
        self.checks.parent.poll.side_effect = [None, 0]
        with patch.object(persist.time, "sleep") as sleep, patch.object(persist.time, "monotonic", return_value=1):
            self.loop.run()
        sleep.assert_called_once_with(5)
        self.assertEqual(self.checks.controller.call_count, 2)

    def test_no_model_or_probe_during_idle(self):
        self.checks.controller.return_value = {"tasks": []}
        self.loop.tick()
        self.checks.readiness.assert_not_called()
        self.checks.controller.assert_called_once_with("tasks/persist/active")

    def test_follow_up_detects_new_results(self):
        self.loop.inspect(self.row)
        first = self.checks.controller.call_args.args[1]
        self.assertEqual(first["state"], "tracking")
        self.row["steps"][0][1] = "submitted"
        self.loop.inspect(self.row)
        self.assertNotEqual(first["fingerprint"], self.checks.controller.call_args.args[1]["fingerprint"])

    def test_deferred_wake_keeps_one_candidate_across_approval_probes(self):
        self.loop.inspect(self.row)
        watch = self.row["persist"]
        watch.update(self.checks.controller.call_args.args[1])
        watch["lastWake"] = "1970-01-01T00:00:00Z"
        with patch.object(persist.time, "time", return_value=300):
            self.loop.inspect(self.row)
        due = self.checks.controller.call_args.args[1]
        # Controller saves details but retains the old fingerprint until the
        # approval window ends. Elapsed probes are not failed model turns.
        watch.update(details=due["details"], nextProbe="1970-01-01T00:06:00Z")
        for now in (360, 660, 960):
            with patch.object(persist.time, "time", return_value=now):
                self.loop.inspect(self.row)
            self.assertEqual(self.checks.controller.call_args.args[1], due)
        self.row["steps"][0][1] = "completed"
        self.loop.inspect(self.row)
        updated = self.checks.controller.call_args.args[1]
        self.assertEqual(updated["details"]["sequence"], 0)
        self.assertNotEqual(updated["fingerprint"], due["fingerprint"])

    def test_invalid_step_and_conflict_do_not_starve_other_watches(self):
        rows = [{**self.row, "steps": [[]]}, {**self.row, "id": "conflict"}, self.row]
        self.checks.controller.side_effect = [{"tasks": rows}, self.worker, OSError("409"), {}]
        with patch.object(persist, "event") as event:
            self.loop.tick()
        self.assertEqual(event.call_count, 2)
        self.assertEqual(self.checks.controller.call_args.args[0], "tasks/main/persist")

    def test_stopped_or_missing_generation_cannot_wake(self):
        for watch in ({"mode": "off", "generation": "g"}, {"generation": ""},
                      {"state": "expired", "generation": "g"}, {"state": "budget_reached", "generation": "g"}):
            self.loop.inspect({**self.row, "persist": watch})
        self.checks.controller.assert_not_called()

    def test_usage_probe_must_still_reach_controller_for_recovery(self):
        self.row["persist"]["state"] = "usage_unavailable"
        self.loop.inspect(self.row)
        self.checks.controller.assert_called_once()
        self.assertEqual(self.checks.controller.call_args.args[1]["mode"], "observe")

    def test_concurrent_observers_reuse_the_same_compare_and_swap(self):
        self.row["persist"].update(mode="custom", fingerprint="original")
        self.loop.inspect(self.row)
        persist.PersistLoop(self.checks).inspect(self.row)
        first, second = self.checks.controller.call_args_list
        self.assertEqual(first, second)
        self.assertEqual(first.args[1]["previous"], "original")
        self.assertEqual(first.args[1]["generation"], "1")
        self.assertEqual(first.args[1]["mode"], "observe")

    def test_running_steps_update_progress_without_extra_model_wakes(self):
        watch = self.row["persist"]
        self.row["steps"][0][1] = "in_progress"
        self.loop.inspect(self.row)
        first = self.checks.controller.call_args.args[1]
        watch.update(first)
        watch["lastWake"] = watch["checkedAt"] = "1970-01-01T00:00:00Z"
        with patch.object(persist.time, "time", return_value=120) as clock:
            self.loop.inspect(self.row)
            self.assertEqual(first["fingerprint"], self.checks.controller.call_args.args[1]["fingerprint"])
            clock.return_value = 180
            self.loop.inspect(self.row)
            later = self.checks.controller.call_args.args[1]
            self.assertNotEqual(first["fingerprint"], later["fingerprint"])
            watch.update(later)
            watch["lastWake"] = watch["checkedAt"] = "1970-01-01T00:03:00Z"
            self.row["steps"][0][1] = "blocked"
            self.loop.inspect(self.row)
            self.assertNotEqual(later["fingerprint"], self.checks.controller.call_args.args[1]["fingerprint"])

    def test_stall_hint_clears_after_progress(self):
        self.loop.inspect(self.row)
        watch = self.row["persist"]
        for tick in (1, 2):
            watch.update(self.checks.controller.call_args.args[1])
            watch["lastWake"] = "1970-01-01T00:00:00Z"
            with patch.object(persist.time, "time", return_value=tick * 300):
                self.loop.inspect(self.row)
            details = self.checks.controller.call_args.args[1]["details"]
            self.assertEqual(details.get("stalled", False), tick == 2)
        self.row["steps"][0][1] = "completed"
        self.loop.inspect(self.row)
        self.assertNotIn("stalled", self.checks.controller.call_args.args[1]["details"])

    def test_stuck_plan_uses_same_wake_cadence_and_binds_status_snapshot(self):
        import hashlib
        import json

        self.row["steps"] = [["a", "completed", "s1"], ["b", "planned", ""]]
        watch = self.row["persist"]
        self.loop.inspect(self.row)
        for tick in (1, 2):
            report = self.checks.controller.call_args.args[1]
            watch.update(report)
            watch["lastWake"] = "1970-01-01T00:00:00Z"
            with patch.object(persist.time, "time", return_value=tick * 300):
                self.loop.inspect(self.row)
            report = self.checks.controller.call_args.args[1]
            digest = hashlib.sha256(json.dumps([self.row["steps"], False]).encode()).hexdigest()
            self.assertEqual(report["fingerprint"], hashlib.sha256(f"{digest}:{tick}".encode()).hexdigest())
        self.assertTrue(report["details"]["stalled"])
        snapshot = json.dumps([["a", "completed"], ["b", "planned"]]).encode()
        self.assertEqual(report["details"]["statusDigest"], hashlib.sha256(snapshot).hexdigest())
        watch.update(report)
        self.row["steps"][0][2] = "s2"
        self.loop.inspect(self.row)
        fresh = self.checks.controller.call_args.args[1]
        self.assertNotIn("stalled", fresh["details"])
        self.assertNotIn("statusDigest", fresh["details"])

    def test_no_change_backoff_and_progress_reset(self):
        watch = self.row["persist"]
        self.loop.inspect(self.row)
        watch.update(self.checks.controller.call_args.args[1])
        watch["lastWake"] = watch["checkedAt"] = "1970-01-01T00:00:00Z"
        with patch.object(persist.time, "time", return_value=59):
            self.loop.inspect(self.row)
            self.checks.controller.assert_called_once()
        with patch.object(persist.time, "time", return_value=60):
            self.loop.inspect(self.row)
            self.assertEqual(self.checks.controller.call_args.args[1]["details"]["sequence"], 1)
        self.row["steps"][0][1] = "completed"
        self.loop.inspect(self.row)
        progress = self.checks.controller.call_args.args[1]["details"]
        self.assertEqual((progress["done"], progress["total"], progress["sequence"]), (1, 1, 0))
