from pathlib import Path
import sys
import unittest
from unittest.mock import Mock
from urllib.error import HTTPError

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
from worker_matrix_state import WorkerMatrix, RecoveryConflict


class MatrixSyncRetry(unittest.TestCase):
    def setUp(self):
        self.client = WorkerMatrix("codex", recovery=Mock(process="p"))
        self.client.recover_group_controls = lambda saved: saved
        self.consumer = dict(runtime="codex", account="@a:h", format="native", device="d", token="before")
        self.old = self.snapshot("old")
        self.fresh = self.snapshot("new")
        self.client.load = Mock(return_value=self.fresh)
        self.error = RecoveryConflict("changed")
        self.error.__cause__ = HTTPError("https://example.invalid",409,"changed",{},None)
        self.client.ingest = Mock(side_effect=[self.error, self.fresh])

    def snapshot(self, tag):
        return dict(runtime="codex",instance_id="w",etag=tag,state=dict(rooms={},
            active_start=dict(process_id="p",instance_id="w",runtime="codex"),consumers={"d":self.consumer.copy()}))

    def test_same_cursor_retries_once(self):
        self.assertIs(self.client.sync(self.old,self.consumer,"after",[]),self.fresh)
        self.assertIs(self.client.ingest.call_args.args[0],self.fresh)
        self.assertEqual(self.client.ingest.call_count,2)

    def test_changed_cursor_does_not_write(self):
        self.fresh["state"]["consumers"]["d"]["token"] = "other"
        with self.assertRaises(RecoveryConflict):
            self.client.sync(self.old,self.consumer,"after",[])
        self.client.ingest.assert_called_once()

    def test_changed_owner_does_not_write(self):
        self.fresh["state"]["active_start"]["process_id"] = "another"
        with self.assertRaises(RecoveryConflict):
            self.client.sync(self.old,self.consumer,"after",[])
        self.client.ingest.assert_called_once()

    def test_repeated_conflict_escapes(self):
        self.client.ingest.side_effect = self.error
        with self.assertRaises(RecoveryConflict):
            self.client.sync(self.old,self.consumer,"after",[])
        self.assertEqual(self.client.ingest.call_count,2)
