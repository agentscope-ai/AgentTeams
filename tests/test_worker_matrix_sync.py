"""Common batch/cursor preparation, independent of a native Matrix SDK."""
import copy
from pathlib import Path
import sys
from unittest.mock import Mock, patch

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from task_recovery import RecoveryConflict
from task_recovery_rpc import execute
from worker_matrix_state import WorkerMatrix


def fixture(runtime="hermes"):
    recovery = Mock(process="actual-process")
    matrix = WorkerMatrix(runtime, recovery=recovery)
    snapshot = {"runtime": runtime, "instance_id": "actual-instance", "etag": "read-version",
        "state": {"active_start": {"runtime": runtime, "instance_id": "actual-instance",
            "process_id": "actual-process"}, "consumers": {}, "rooms": {}, "pending": []}}
    recovery.request.return_value = {"etag": "saved", "state": snapshot["state"]}
    return matrix, snapshot, recovery


def event(identifier, room="!room:test"):
    return {"room_id": room, "event_id": identifier, "intent": "message",
        "input": {"sender": "@human:test", "type": "m.room.message",
            "origin_server_ts": 12, "content": {"msgtype": "m.text", "body": identifier}}}


@pytest.mark.parametrize("runtime", ["codex", "hermes", "qwenpaw", "deepseek-harness", "openclaw", "openhuman"])
def test_only_same_native_consumer_can_restore_a_cursor(runtime):
    matrix, snapshot, recovery = fixture(runtime)
    identity = {"account": "@worker:test", "device": "device", "format": "native/v1"}
    snapshot["state"]["consumers"] = {
        "other-runtime": {**identity, "runtime": "other", "token": "foreign-runtime"},
        "other-device": {**identity, "runtime": runtime, "device": "old", "token": "foreign-device"},
        "matching": {**identity, "runtime": runtime, "token": "same-native"}}
    assert matrix.consumer(snapshot, **identity)["token"] == "same-native"
    assert matrix.consumer(snapshot, **{**identity, "format": "native/v2"})["token"] == ""
    recovery.request.assert_not_called()


def test_batch_keeps_server_order_and_existing_gaps_before_cursor_commit():
    matrix, snapshot, recovery = fixture()
    snapshot["state"]["rooms"]["!room:test"] = {"through": "$old", "gaps": ["older-gap"]}
    consumer = {"runtime": "hermes", "account": "@worker:test", "format": "native/v1", "token": "previous"}
    snapshot["state"]["consumers"]["native"] = consumer
    inputs = [event("$z"), event("$a")]
    original = copy.deepcopy(snapshot)
    matrix.sync(snapshot, consumer, "next", [{"room_id": "!room:test", "inputs": inputs,
        "limited": True, "prev_batch": "new-gap"}])
    args = recovery.request.call_args.args
    assert args[:2] == ("POST", "runtime/matrix")
    assert args[2]["inputs"] == inputs
    assert args[2]["rooms"] == {"!room:test": {"through": "$a", "gaps": ["older-gap", "new-gap"]}}
    assert args[2]["consumer"] == {**consumer, "device": "", "token": "next", "from_token": "previous"}
    assert args[3] == "read-version"
    assert snapshot == original


def test_new_native_consumer_must_reconnect_existing_room_coverage():
    matrix, snapshot, recovery = fixture("qwenpaw")
    snapshot["state"]["rooms"]["!room:test"] = {"through": "$old"}
    consumer = matrix.consumer(snapshot, account="@worker:test", device="new", format="nio/v1")
    matrix.sync(snapshot, consumer, "next", [{"room_id": "!room:test", "inputs": [event("$new")],
        "limited": False, "prev_batch": "history"}])
    assert recovery.request.call_args.args[2]["rooms"]["!room:test"]["gaps"] == ["history"]


def test_timeline_overlap_does_not_invent_a_new_gap():
    matrix, snapshot, recovery = fixture()
    snapshot["state"]["rooms"]["!room:test"] = {"through": "$old"}
    consumer = matrix.consumer(snapshot, account="@worker:test", format="native/v1")
    matrix.sync(snapshot, consumer, "next", [{"room_id": "!room:test", "inputs": [event("$old"), event("$new")],
        "limited": True, "prev_batch": "history"}])
    assert recovery.request.call_args.args[2]["rooms"]["!room:test"]["gaps"] == []


@pytest.mark.parametrize("timeline", [
    {"room_id": "!room:test", "inputs": [], "limited": True},
    {"room_id": "!room:test", "inputs": [event("$new")], "limited": True},
    {"room_id": "!room:test", "inputs": [event("$new", "!foreign:test")]},
])
def test_incomplete_or_mis_scoped_timeline_cannot_advance_native_cursor(timeline):
    matrix, snapshot, recovery = fixture()
    consumer = matrix.consumer(snapshot, account="@worker:test", format="native/v1")
    with pytest.raises((ValueError, RecoveryConflict)):
        matrix.sync(snapshot, consumer, "next", [timeline])
    recovery.request.assert_not_called()


@pytest.mark.parametrize("previous,limited", [("", True), ("$old", True), ("$old", False)])
def test_filtered_window_keeps_pagination_without_inventing_an_input(previous, limited):
    matrix, snapshot, recovery = fixture()
    room = "!room:test"
    snapshot["state"]["rooms"][room] = {"through": previous}
    consumer = matrix.consumer(snapshot, account="@worker:test", format="native/v1")
    matrix.sync(snapshot, consumer, "next", [{"room_id": room, "inputs": [],
        "limited": limited, "prev_batch": "older"}])
    body = recovery.request.call_args.args[2]
    assert body["inputs"] == []
    assert body["rooms"] == {room: {"through": previous, "gaps": ["older"]}}
    assert body["consumer"]["token"] == "next"


def test_old_native_cursor_cannot_be_relabelled_with_a_new_etag():
    matrix, snapshot, recovery = fixture()
    consumer = {"runtime": "hermes", "account": "@worker:test", "format": "native/v1", "token": "old"}
    snapshot["state"]["consumers"]["current"] = {**consumer, "token": "newer"}
    with pytest.raises(RecoveryConflict):
        matrix.sync(snapshot, consumer, "next", [])
    recovery.request.assert_not_called()


@pytest.mark.parametrize("field,value", [("runtime", "qwenpaw"), ("process_id", "old-process"),
                                          ("instance_id", "old-instance")])
def test_native_cursor_restore_cannot_bypass_actual_start(field, value):
    matrix, snapshot, recovery = fixture()
    snapshot["state"]["active_start"][field] = value
    with pytest.raises(RecoveryConflict):
        matrix.consumer(snapshot, account="@worker:test", format="native/v1")
    recovery.request.assert_not_called()


def test_native_rpc_uses_same_common_batch_preparation():
    matrix, snapshot, recovery = fixture()
    consumer = {"runtime": "hermes", "account": "@worker:test", "format": "native/v1", "token": ""}
    with patch("task_recovery_rpc.enabled", return_value=True), patch("task_recovery_rpc.Recovery", return_value=recovery):
        execute({"action": "matrix.sync", "runtime": "hermes", "snapshot": snapshot,
            "consumer": consumer, "next_batch": "next", "timelines": []})
    assert recovery.request.call_args.args[2]["consumer"]["token"] == "next"


@pytest.mark.parametrize("rooms,character,fail_last", [
    (6, "中", False), (6, "a", False), (12, "中", False), (12, "中", True),
])
def test_native_sync_fits_controller_limit_without_early_cursor(tmp_path, monkeypatch, rooms, character, fail_last):
    import io
    import json
    from urllib.error import HTTPError
    from task_recovery import Recovery, RecoveryUnavailable

    _, snapshot, _ = fixture()
    token = tmp_path / "token"
    token.write_text("fixture")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "actual-process")
    monkeypatch.setenv("AGENTTEAMS_AUTH_TOKEN_FILE", str(token))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.invalid")
    matrix = WorkerMatrix("hermes", recovery=Recovery())
    consumer = matrix.consumer(snapshot, account="@worker:test", format="native/v1", device="d")
    windows = []
    for i in range(rooms):
        room = f"!{i}:test"
        rows = [event(f"${i}-{j}", room) for j in range(10)]
        for row in rows:
            row["input"]["content"]["body"] = character * 3000
        windows.append(dict(room_id=room, inputs=rows, limited=True, prev_batch=f"gap-{i}"))
    marker = {"room_id": "!0:test", "event_id": "$bad", "reason": "malformed_message", "digest": "a" * 64}
    requests = []

    def request(req, timeout):
        assert len(req.data) <= 1 << 20
        assert req.get_header("If-match") == ("read-version" if not requests else f"v{len(requests)}")
        body = json.loads(req.data)
        requests.append(body)
        if fail_last and body["consumer"]:
            raise HTTPError(req.full_url, 503, "unavailable", {}, io.BytesIO())
        return io.BytesIO(json.dumps({"state": snapshot["state"], "etag": f"v{len(requests)}"}).encode())

    monkeypatch.setattr("urllib.request.urlopen", request)
    if fail_last:
        with pytest.raises(RecoveryUnavailable):
            matrix.sync(snapshot, consumer, "next", windows, quarantine=[marker])
    else:
        matrix.sync(snapshot, consumer, "next", windows, quarantine=[marker])
    assert len(requests) == (2 if rooms == 12 else 1)
    assert all(not b["consumer"] and "quarantine" not in b for b in requests[:-1])
    assert requests[-1]["consumer"]["token"] == "next" and requests[-1]["quarantine"] == [marker]
    assert [r for b in requests for r in b["inputs"]] == [r for w in windows for r in w["inputs"]]
    for body in requests:
        for key, info in body["rooms"].items():
            assert info["through"] == [r["event_id"] for r in body["inputs"] if r["room_id"] == key][-1]
            assert len(info["gaps"]) == 1


def test_failed_ingest_is_never_split_after_a_transport_error():
    from task_recovery import RecoveryUnavailable

    matrix, snapshot, recovery = fixture()
    consumer = matrix.consumer(snapshot, account="@worker:test", format="native/v1")
    recovery.request.side_effect = RecoveryUnavailable("response lost")
    windows = [{"room_id": room, "inputs": [event(f"${i}", room)]}
               for i, room in enumerate(("!a:test", "!b:test"))]
    with pytest.raises(RecoveryUnavailable, match="response lost"):
        matrix.sync(snapshot, consumer, "next", windows)
    assert recovery.request.call_count == 1
