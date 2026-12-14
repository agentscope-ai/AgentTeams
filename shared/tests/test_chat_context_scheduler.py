import sys
import threading
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
from chat_context_http import RoomContextControl


class RoomControlTests(unittest.TestCase):
    def setUp(self):
        self.session = "one"
        self.stats = {"used_tokens": 200, "window_tokens": 400}
        self.compacted = []
        self.done = threading.Event()
        self.control = RoomContextControl(lambda _: (self.session, self.stats), self.compact)

    def compact(self, room, session):
        self.compacted.append((room, session))
        self.done.set()

    def test_busy_cancel_requeue_and_duplicate(self):
        request = self.control.request
        with self.control.turn("a"):
            self.assertEqual(request("a", "compact")["status"], "queued")
            self.assertEqual(request("a", "cancel")["status"], "busy")
            self.assertEqual(request("b", "get")["status"], "ready")
            self.assertEqual(request("a", "compact")["status"], "queued")
            self.assertFalse(self.compacted)
        self.assertTrue(self.done.wait(2))
        request("a", "compact")
        with self.control.turn("a"):
            self.assertEqual(self.compacted, [("a", "one")])

    def test_session_replacement_never_compacts_another_session(self):
        with self.control.turn("a"):
            self.control.request("a", "compact")
            self.session = "two"
        with self.control.turn("a"):
            self.assertFalse(self.compacted)

    def test_read_only(self):
        self.stats["read_only"] = True
        self.assertEqual(self.control.request("a", "compact")["status"], "unsupported")
        self.assertFalse(self.compacted)
