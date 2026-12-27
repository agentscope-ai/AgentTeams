import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_activity as activity
from task_recovery import Recovery, RecoveryConflict
from worker_matrix_state import WorkerMatrix


class WorkerActivityTest(unittest.TestCase):
    def test_tool_progress_updates_only_live_turns(self):
        from runtime_observability import event
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {
            "AGENTTEAMS_PROCESS_ID": "worker-1", "AGENTTEAMS_LOG_RUNTIME": "codex"
        }), patch.object(activity, "ROOT", Path(tmp)), patch("runtime_observability.write_record"), patch("runtime_observability.log_dir", return_value=Path(tmp)):
            event("tool.begin")
            self.assertIsNone(activity.snapshot())
            activity.record("a", True)
            os.utime(activity._directory(), (1, 1))
            before = activity.snapshot()
            event("message.received")
            self.assertEqual(activity.snapshot(), before)
            event("tool.end")
            after = activity.snapshot()
            self.assertGreater(after["lastActiveAt"], before["lastActiveAt"])
            self.assertEqual(after["runningTaskCount"], 1)
            event("tool.begin")
            self.assertEqual(activity.snapshot(), after)
            activity.record("a", False)
            os.utime(activity._directory(), (1, 1))
            idle = activity.snapshot()
            event("tool.end")
            self.assertEqual(activity.snapshot(), idle)

    def test_task_and_chat_share_one_busy_count(self):
        for runtime in ("codex", "qoder"):
            with self.subTest(runtime=runtime):
                self.check_task_and_chat_count(runtime)

    def check_task_and_chat_count(self, runtime):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {
            "AGENTTEAMS_PROCESS_ID": "worker-1", "AGENTTEAMS_LOG_RUNTIME": runtime
        }), patch.object(activity, "ROOT", Path(tmp)):
            execution = {"instance_id": "i", "process_id": "worker-1", "generation": 1}
            task = {"team_id": "team", "etag": "v1", "task": {"task_id": "a", "execution": execution}}
            snapshot = {"instance_id": "i", "tasks": [task]}
            message = {"runtime": runtime, "instance_id": "i", "etag": "v1", "execution": execution}

            def request(method, path, *args):
                if method == "GET":
                    return snapshot
                return task if path.startswith("tasks/") else message

            recovery = Recovery(request=request)
            matrix = WorkerMatrix(runtime, recovery=recovery)
            matrix._message_update("a", message, "claim")
            recovery.claim(snapshot, task)
            self.assertEqual(activity.snapshot()["runningTaskCount"], 2)
            matrix._message_update("a", message, "release")
            self.assertEqual(activity.snapshot()["runningTaskCount"], 1)
            with self.assertRaises(RecoveryConflict):
                recovery.checkpoint("a", "team", {"delivery": "delivered"}, expected_digest="stale")
            self.assertEqual(activity.snapshot()["agentStatus"], "running")
            recovery.checkpoint("a", "team", {"delivery": "delivered"})
            self.assertEqual(activity.snapshot()["agentStatus"], "idle")

    def test_overlapping_turns_and_duplicate_completion(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {
            "AGENTTEAMS_PROCESS_ID": "worker-1", "AGENTTEAMS_LOG_RUNTIME": "hermes"
        }), patch.object(activity, "ROOT", Path(tmp)):
            self.assertIsNone(activity.snapshot())
            activity.record("room-a", True)
            activity.record("room-b", True)
            self.assertEqual(activity.snapshot()["runningTaskCount"], 2)
            activity.record("room-b", False)
            self.assertEqual(activity.snapshot()["agentStatus"], "running")
            self.assertEqual(activity.snapshot()["runningTaskCount"], 1)
            activity.record("room-a", False)
            last = activity.snapshot()
            self.assertEqual(last["agentStatus"], "idle")
            self.assertEqual(last["runningTaskCount"], 0)
            self.assertIn("lastActiveAt", last)
            activity.record("room-a", False)
            self.assertEqual(activity.snapshot(), last)
            os.environ["AGENTTEAMS_PROCESS_ID"] = "worker-2"
            self.assertIsNone(activity.snapshot())
