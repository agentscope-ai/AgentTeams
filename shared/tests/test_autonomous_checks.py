from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import autonomous_checks as checks


class AutonomousChecksTests(unittest.TestCase):
    def test_duration_and_native_activity(self):
        self.assertEqual(checks.interval_seconds("1h30m"), 5400)
        for value in ("", "0m", "bad", "30d"):
            self.assertEqual(checks.interval_seconds(value), 0)
        with tempfile.TemporaryDirectory() as directory, patch.object(checks, "ACTIVITY", Path(directory) / "activity"):
            self.assertFalse(checks.native_busy())
            with checks.native_activity():
                self.assertTrue(checks.native_busy())
            self.assertFalse(checks.native_busy())

    def test_model_checks_only_publish_alerts_confirmed_by_scoped_facts(self):
        facts = checks.task_facts([
            {"task": {"task_id": "task-a", "session_state": "waiting_user", "title": "private"}},
            {"task_id": "task-b", "status": "completed"},
        ])
        response = '{"alerts":[{"id":"task-a","reason":"waiting_user"},{"id":"task-a","reason":"blocked"},{"id":"other","reason":"needs_verification"}]}'
        for wire, endpoint, data in [
            ("chat", "/chat/completions", {"choices": [{"message": {"content": response}}]}),
            ("responses", "/responses", {"output": [{"content": [{"type": "output_text", "text": response}]}]}),
            ("messages", "/messages", {"content": [{"type": "text", "text": response}]}),
        ]:
            with self.subTest(wire=wire), patch.object(checks, "read_json", return_value=data) as request:
                result = checks.model_alerts(("https://example.test", "secret", "gpt-6.3-astra", wire), facts)
                self.assertEqual(result, [{"id": "task-a", "reason": "waiting_user"}])
                self.assertTrue(request.call_args.args[0].full_url.endswith(endpoint))
                if wire == "chat":
                    self.assertIn(b'"max_completion_tokens"', request.call_args.args[0].data)
                    self.assertNotIn(b'"max_tokens"', request.call_args.args[0].data)
                self.assertNotIn(b"private", request.call_args.args[0].data)
                self.assertNotIn(b"task-b", request.call_args.args[0].data)

    def test_runner_respects_enable_busy_skip_and_disable(self):
        runtime = "codex"
        available = {"state": "Running", "phase": "Running", "runtime": runtime}
        disabled = {**available, "autonomousChecksEnabled": False}
        enabled = {**available, "autonomousChecksEnabled": True, "autonomousChecksEvery": "5s"}
        parent = Mock()
        parent.poll.side_effect = [None] * 6 + [0]
        runner = checks.AutonomousChecks(runtime, "dev", parent, "adapter", lambda: {"status": "ready"})
        runner.controller = Mock(side_effect=[disabled, {}, enabled, enabled, enabled, disabled, disabled])
        runner.check = Mock()
        with patch.object(checks.time, "monotonic", side_effect=[0, 5, 10, 15, 20, 25]), \
                patch.object(checks.time, "sleep"), \
                patch.object(checks.subprocess, "run", side_effect=[subprocess.CompletedProcess([], 0, b"--autonomous-check"),
                    subprocess.CompletedProcess([], 0, b"a" * 64)]):
            runner.run()
        self.assertEqual(runner.check.call_count, 2)
        with patch.object(checks, "native_busy", return_value=True), patch.object(checks, "event") as report:
            checks.AutonomousChecks.check(runner, enabled)
        report.assert_called_once_with("autonomous_checks.skipped", reason="busy")

    def test_old_adapter_never_reports_capability(self):
        runner = checks.AutonomousChecks("codex", "dev", Mock(), "old", Mock())
        runner.controller = Mock()
        with patch.object(checks.subprocess, "run", return_value=subprocess.CompletedProcess([], 0, b"--readiness")):
            runner.run()
        runner.controller.assert_not_called()


if __name__ == "__main__":
    unittest.main()
