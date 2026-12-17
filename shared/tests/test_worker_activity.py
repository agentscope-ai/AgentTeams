import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_activity as activity


class WorkerActivityTest(unittest.TestCase):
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
