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
