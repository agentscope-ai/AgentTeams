"""Event-level poison isolation keeps the shared Matrix cursor advancing.

SPEC-W3-POISON-EVENT-ISOLATION section 6 test plan:
- deterministic identity conflict isolates its event on the first failure
  and the rest of the batch proceeds (cursor advances past the poison event);
- transient conflicts poison after TRANSIENT_POISON_THRESHOLD consecutive
  failures and reset after a successful preparation;
- isolated events are idempotently excluded from later batches;
- the ledger is bounded (FIFO) and durable across restarts.
"""
import asyncio
import sys
import types
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import pytest

from task_recovery import RecoveryConflict
from worker_matrix_state import (MatrixSkipLedger, POISON_LEDGER_LIMIT,
                                 TRANSIENT_POISON_THRESHOLD, matrix_event_key)

try:
    import nio  # noqa: F401
except ImportError:
    # No nio in the environment (offline development gate): provide the
    # bare class names the module under test subclasses or references.
    _stub = types.ModuleType("nio")
    for _name in ("Event", "MegolmEvent", "RoomEncryptedAudio", "RoomEncryptedFile",
                  "RoomEncryptedImage", "RoomEncryptedVideo", "RoomContextResponse",
                  "RoomMessageAudio", "RoomMessageFile", "RoomMessageImage",
                  "RoomMessageNotice", "RoomMessageText", "RoomMessageVideo",
                  "RoomMessagesResponse", "SyncResponse"):
        setattr(_stub, _name, type(_name, (), {}))
    sys.modules["nio"] = _stub
    nio = _stub

import qwenpaw_matrix_sync


class FakeMatrix:
    """WorkerMatrix double: the poison event raises the deterministic conflict."""

    def __init__(self):
        self.transient_failures = 0
        self.sync_calls = []

    def input(self, key):
        return None

    def prepare_input(self, room, event_id, source, intent, *, task_id=None):
        if event_id == "$poison":
            raise RecoveryConflict("Task input has no unambiguous Worker/team/room identity")
        if event_id == "$flaky" and self.transient_failures > 0:
            self.transient_failures -= 1
            raise RecoveryConflict("Matrix history request failed: ErrorResponse")
        return {"room_id": room, "event_id": event_id, "intent": intent, "input": source}

    def load(self):
        return _snapshot()

    def consumer(self, snapshot, *, account, device="", format=""):
        return {"runtime": "qwenpaw", "account": account, "device": device,
                "format": format, "token": "97710"}

    def sync(self, snapshot, consumer, next_batch, timelines):
        self.sync_calls.append((consumer["token"], next_batch, len(timelines)))
        return snapshot


def _event(event_id, sender="@x:test"):
    return SimpleNamespace(event_id=event_id, sender=sender, server_timestamp=1,
                           source={"type": "m.room.message", "content": {"body": "input " + event_id}})


def _snapshot():
    return {"state": {"active_start": {"instance_id": "instance-1", "process_id": "process-1", "runtime": "qwenpaw"},
                      "pending": [],
                      "consumers": {"04bab21c": {"runtime": "qwenpaw", "account": "@w:test",
                                                 "device": "D", "format": "matrix-nio/sync-v3",
                                                 "token": "97710"}},
                      "rooms": {"!r:test": {"through": ""}}},
            "runtime": "qwenpaw", "instance_id": "instance-1", "etag": "etag-1"}


def _make_sync(ledger_path, matrix):
    sync = qwenpaw_matrix_sync.ManagedNioSync.__new__(qwenpaw_matrix_sync.ManagedNioSync)
    sync.channel = SimpleNamespace(access_control_enabled=False, access_token="token",
                                   sync_timeout_ms=0, _e2ee_maintenance=AsyncMock(),
                                   _mark_channel_ready=Mock())
    sync.client = SimpleNamespace(user_id="@w:test", device_id="D", rooms={"!r:test": object()})
    sync.matrix = matrix
    sync.lock = asyncio.Lock()
    sync.messages = None
    sync.ready = True
    sync.tasks_scanned = True
    sync.waiting = {}
    sync.assignments = None
    sync.skip_ledger = MatrixSkipLedger(str(ledger_path))

    def handler(event):
        async def call(room, event, *, prepare=None, **_kwargs):
            task_id = "T-DEAD" if event.event_id in {"$poison", "$flaky"} else "T-OK"
            return await prepare(room, event, "task_notification", task_id=task_id)
        return call
    sync.handler = handler
    return sync


def test_poll_commits_next_batch_past_poison_event(tmp_path):
    async def run():
        matrix = FakeMatrix()
        sync = _make_sync(tmp_path / "ledger.json", matrix)
        room = "!r:test"

        class _Response(nio.SyncResponse):
            def __init__(self):
                self.next_batch = "258799"
                self.rooms = SimpleNamespace(join={room: SimpleNamespace(timeline=SimpleNamespace(
                    events=[_event("$ok1"), _event("$poison"), _event("$ok2")],
                    limited=False, prev_batch=""))}, invite={})

        sync.client.sync = AsyncMock(return_value=_Response())
        assert await sync.poll() is True
        assert matrix.sync_calls == [("97710", "258799", 1)]
        assert sync.skip_ledger.isolated(matrix_event_key(room, "$poison"))
    asyncio.run(run())


def test_deterministic_poison_isolates_on_first_failure_and_batch_proceeds(tmp_path):
    async def run():
        matrix = FakeMatrix()
        sync = _make_sync(tmp_path / "ledger.json", matrix)
        room = "!r:test"
        result = await sync.inputs(room, [_event("$ok1"), _event("$poison"), _event("$ok2")])
        assert [item["event_id"] for item in result] == ["$ok1", "$ok2"]
        key = matrix_event_key(room, "$poison")
        entry = sync.skip_ledger.entries[key]
        assert entry["poisoned_ts"] and entry["consecutive_failures"] == 1
        assert entry["room_id"] == room and entry["event_id"] == "$poison"
        assert await sync.inputs(room, [_event("$poison")]) == []
    asyncio.run(run())


def test_transient_conflict_poisons_after_threshold_consecutive_failures(tmp_path):
    async def run():
        matrix = FakeMatrix()
        sync = _make_sync(tmp_path / "ledger.json", matrix)
        room = "!r:test"
        flaky = _event("$flaky")
        key = matrix_event_key(room, "$flaky")
        for attempt in range(1, TRANSIENT_POISON_THRESHOLD):
            matrix.transient_failures = 1
            with pytest.raises(RecoveryConflict):
                await sync.inputs(room, [flaky])
            assert sync.skip_ledger.entries[key]["consecutive_failures"] == attempt
            assert not sync.skip_ledger.isolated(key)
        matrix.transient_failures = 1
        assert await sync.inputs(room, [flaky]) == []
        entry = sync.skip_ledger.entries[key]
        assert entry["poisoned_ts"] and entry["consecutive_failures"] == TRANSIENT_POISON_THRESHOLD
    asyncio.run(run())


def test_transient_success_resets_consecutive_count(tmp_path):
    async def run():
        matrix = FakeMatrix()
        sync = _make_sync(tmp_path / "ledger.json", matrix)
        room = "!r:test"
        flaky = _event("$flaky")
        key = matrix_event_key(room, "$flaky")
        for _ in range(TRANSIENT_POISON_THRESHOLD - 1):
            matrix.transient_failures = 1
            with pytest.raises(RecoveryConflict):
                await sync.inputs(room, [flaky])
        matrix.transient_failures = 0
        result = await sync.inputs(room, [flaky])
        assert [item["event_id"] for item in result] == ["$flaky"]
        assert key not in sync.skip_ledger.entries
        matrix.transient_failures = 1
        with pytest.raises(RecoveryConflict):
            await sync.inputs(room, [flaky])
        assert sync.skip_ledger.entries[key]["consecutive_failures"] == 1
    asyncio.run(run())


def test_isolated_event_is_excluded_without_reprepare(tmp_path):
    async def run():
        matrix = FakeMatrix()
        sync = _make_sync(tmp_path / "ledger.json", matrix)
        room = "!r:test"
        await sync.inputs(room, [_event("$poison")])
        matrix.prepare_input = Mock(side_effect=AssertionError("poison event must not be re-prepared"))
        assert await sync.inputs(room, [_event("$poison")]) == []
        matrix.prepare_input.assert_not_called()
    asyncio.run(run())


def test_ledger_is_bounded_fifo_at_limit(tmp_path):
    ledger = MatrixSkipLedger(str(tmp_path / "ledger.json"))
    room = "!r:test"
    for index in range(POISON_LEDGER_LIMIT + 10):
        key = matrix_event_key(room, f"$ev-{index}")
        ledger.entries[key] = {"event_id": f"$ev-{index}", "room_id": room,
                               "first_ts": f"2026-11-29T{index // 60:02d}:{index % 60:02d}:00Z",
                               "consecutive_failures": 1, "error_class": "RecoveryConflict",
                               "poisoned_ts": "2026-11-29T00:00:00Z"}
    ledger._persist()
    assert len(ledger.entries) == POISON_LEDGER_LIMIT
    assert matrix_event_key(room, "$ev-0") not in ledger.entries
    assert matrix_event_key(room, f"$ev-{POISON_LEDGER_LIMIT + 9}") in ledger.entries


def test_ledger_persists_isolated_events_across_restart(tmp_path):
    path = str(tmp_path / "ledger.json")
    first = MatrixSkipLedger(path)
    room = "!r:test"
    key = matrix_event_key(room, "$poison")
    assert first.record_failure(key, room, "$poison",
                                RecoveryConflict("Task input has no unambiguous Worker/team/room identity")) is False
    assert Path(path).read_text()
    second = MatrixSkipLedger(path)
    assert second.isolated(key)
    entry = second.entries[key]
    assert entry["event_id"] == "$poison" and entry["room_id"] == room and entry["poisoned_ts"]


def test_ledger_ignores_corrupt_file_on_load(tmp_path):
    path = tmp_path / "ledger.json"
    path.write_text("{not-json")
    ledger = MatrixSkipLedger(str(path))
    assert ledger.entries == {}
    key = matrix_event_key("!r:test", "$x")
    assert ledger.record_failure(key, "!r:test", "$x",
                                 RecoveryConflict("Task input has no unambiguous Worker/team/room identity")) is False
