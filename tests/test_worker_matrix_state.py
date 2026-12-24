"""Common Matrix persistence client/facade contracts, not Harness E2E."""
import io
import json
import os
from pathlib import Path
from urllib.error import HTTPError
import sys
from unittest.mock import Mock, call, patch

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from task_recovery import Recovery, RecoveryConflict, RecoveryUnavailable
from task_recovery_rpc import execute
from worker_matrix_state import WorkerMatrix, matrix_event_key


def snapshot(etag="version-one"):
    return {"instance_id": "actual-instance", "runtime": "hermes", "etag": etag,
            "state": {"active_start": {"instance_id": "actual-instance", "process_id": "actual-process", "runtime": "hermes"},
                      "pending": ["event-key"]}}


@pytest.mark.parametrize("runtime", ["codex", "qwenpaw", "hermes", "deepseek-harness",
                                     "openhuman", "claudecode", "opencode", "qoder", "openclaw"])
def test_inbox_read_is_exact_and_follows_durable_commit(runtime, tmp_path, monkeypatch):
    from group_matrix import GroupRun
    from agentteams_receipts import Receipts

    config = tmp_path / "runtime" / "runtime.yaml"
    config.parent.mkdir()
    config.write_text("member:\n  matrixUserId: '@worker:test'\n")
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    monkeypatch.setenv("AGENTTEAMS_WORKER_HOME", str(tmp_path))
    current = snapshot()
    current["state"]["active_start"]["runtime"] = runtime
    room = "!room:test"
    inputs = [
        {"room_id": room, "event_id": event, "intent": intent,
         "input": {"type": "m.room.message", "sender": sender, "content": {"msgtype": msgtype, **extra}}}
        for event, intent, sender, msgtype, extra in [
            ("$queued", "message", "@human:test", "m.text", {}),
            ("$image", "message", "@human:test", "m.image", {}),
            ("$control", "control", "@human:test", "m.text", {}),
            ("$supplement", "message", "@human:test", "m.text", {"com.agentteams.control": {}}),
            ("$progress", "message", "@human:test", "m.text", {"org.agentteams.progress_only": True}),
            ("$edit", "message", "@human:test", "m.text", {"m.relates_to": {"rel_type": "m.replace"}}),
            ("$self", "message", "@worker:test", "m.text", {}),
            ("$retired", "message", "@human:test", "m.text", {}),
        ]
    ]
    saved = {"state": {"pending": [matrix_event_key(room, i["event_id"]) for i in inputs[:-1]]}}
    request = Mock(side_effect=[RecoveryUnavailable("write failed"), saved, saved])
    ledger = WorkerMatrix(runtime, recovery=Mock(process="actual-process", request=request))
    outbox = Receipts(tmp_path)
    outbox.enqueue(room, "$supplement", "received")
    with patch.object(GroupRun, "_matrix_request") as send:
        with pytest.raises(RecoveryUnavailable):
            ledger.ingest(current, {"runtime": runtime, "account": "@worker:test"}, inputs)
        send.assert_not_called()
        ledger.ingest(current, {"runtime": runtime, "account": "@worker:test"}, inputs)
        ledger.ingest(current, {"runtime": runtime, "account": "@worker:test"}, inputs)
    assert request.call_count == 3
    assert [(call.args[2]["m.relates_to"]["event_id"], call.args[2]["status"])
            for call in send.call_args_list] == [("$queued", "read"), ("$image", "read")]
    assert not outbox.was_completed(room, "$queued")


def test_accepted_backfill_read_retries_the_same_matrix_transaction(tmp_path, monkeypatch):
    from group_matrix import GroupRun

    config = tmp_path / "runtime" / "runtime.yaml"
    config.parent.mkdir()
    config.write_text("member:\n  matrixUserId: '@worker:test'\n")
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    monkeypatch.setenv("AGENTTEAMS_WORKER_HOME", str(tmp_path))
    room = "!room:test"
    item = {"room_id": room, "event_id": "$backfill", "intent": "message",
            "input": {"type": "m.room.message", "sender": "@human:test", "content": {"msgtype": "m.file"}}}
    current = snapshot()
    saved = {"state": {"pending": [matrix_event_key(room, "$backfill")]}}
    ledger = WorkerMatrix("hermes", recovery=Mock(process="actual-process", request=Mock(return_value=saved)))
    with patch.object(GroupRun, "_matrix_request", side_effect=[OSError("temporary"), {}]) as send:
        ledger.backfill(current, {"inputs": [item]})
        ledger.ingest(current, {"runtime": "hermes", "account": "@other:test"}, [])
        assert send.call_count == 1
        ledger.ingest(current, {"runtime": "hermes", "account": "@worker:test"}, [])
    assert send.call_count == 2
    assert send.call_args_list[0] == send.call_args_list[1]


def test_start_uses_actual_instance_and_create_if_absent():
    original = snapshot("")
    request = Mock(side_effect=[original, {"etag": "created", "state": original["state"]}])
    recovery = Mock(process="actual-process", request=request)
    result = WorkerMatrix("hermes", recovery=recovery).start()
    assert result["etag"] == "created"
    assert result["instance_id"] == "actual-instance"
    assert request.call_args_list[1].kwargs == {"create": True}
    assert request.call_args_list[1].args[2]["process_id"] == "actual-process"


def test_resume_keeps_conditional_version_and_reads_pending_without_project_list():
    current = snapshot()
    current["state"]["active_start"]["instance_id"] = "previous-instance"
    request = Mock(side_effect=[current, {"etag": "started", "state": current["state"]},
                                {"etag": "ingested", "state": current["state"]}, {"event_id": "$one"}])
    recovery = Mock(process="actual-process", request=request)
    state = WorkerMatrix("hermes", recovery=recovery)
    started = state.start()
    updated = state.ingest(started, {"runtime": "hermes", "token": "native-token"}, [{"event_id": "$one"}])
    assert request.call_args_list[1].args[3] == "version-one"
    assert request.call_args_list[2].args[3] == "started"
    assert state.pending(updated) == [{"event_id": "$one"}]
    assert request.call_args.args == ("GET", "runtime/matrix/events/event-key")


def test_partial_native_sync_commits_healthy_timeline_without_advancing_cursor():
    current = snapshot()
    consumer = {"runtime": "hermes", "account": "@worker:test", "device": "worker-device",
                "format": "native", "token": "before-unresolved-event"}
    current["state"].update(consumers={"worker-device": consumer}, rooms={
        "!healthy:test": {"through": "$old", "gaps": []},
    })
    state = WorkerMatrix("hermes", recovery=Mock(process="actual-process"))
    state.ingest = Mock(return_value=current)
    state.recover_group_controls = Mock(return_value=current)
    event = {"room_id": "!healthy:test", "event_id": "$fresh", "intent": "message"}
    timeline = {"room_id": "!healthy:test", "inputs": [event], "limited": True, "prev_batch": "gap"}

    assert state.observe_sync(current, consumer, [timeline]) is current
    state.ingest.assert_called_once_with(
        current, None, [event], {"!healthy:test": {"through": "$fresh", "gaps": ["gap"]}},
    )
    state.recover_group_controls.assert_called_once_with(current)

    with pytest.raises(RecoveryConflict, match="different native cursor"):
        state.observe_sync(current, {**consumer, "token": "stale"}, [timeline])
    with pytest.raises(ValueError, match="next_batch"):
        state.sync(current, consumer, None, [timeline])
    assert state.ingest.call_count == 1


def pending_http_error(status):
    cause = HTTPError("http://controller.invalid/runtime/matrix/events/unavailable", status, "failed", {}, None)
    kind = RecoveryConflict if status in {403, 404, 409, 412} else RecoveryUnavailable
    try:
        raise kind("pending event read failed") from cause
    except kind as error:
        return error


@pytest.mark.parametrize("status", [404, 409, 503])
def test_pending_can_isolate_one_unavailable_read_without_mutating_snapshot(status):
    current = snapshot()
    current["state"]["pending"] = ["first", "unavailable", "last"]
    before = json.dumps(current)
    error = pending_http_error(status)
    request = Mock(side_effect=[{"event_id": "$first"}, error, {"event_id": "$last"}])
    matrix = WorkerMatrix("hermes", recovery=Mock(request=request))
    with pytest.raises(type(error)) as strict:
        matrix.pending(current)
    assert strict.value is error
    assert request.call_count == 2  # Strict callers retain all-or-nothing reads.

    request.reset_mock(side_effect=True)
    request.side_effect = [{"event_id": "$first"}, error, {"event_id": "$last"}]
    unavailable = Mock()
    assert matrix.pending(current, on_unavailable=unavailable) == [
        {"event_id": "$first"}, {"event_id": "$last"},
    ]
    assert request.call_args_list == [
        call("GET", "runtime/matrix/events/first"),
        call("GET", "runtime/matrix/events/unavailable"),
        call("GET", "runtime/matrix/events/last"),
    ]
    unavailable.assert_called_once_with("unavailable", error)
    assert json.dumps(current) == before


@pytest.mark.parametrize("error", [pending_http_error(401), pending_http_error(403),
                                   pending_http_error(400), RuntimeError("unexpected reader failure")])
def test_pending_isolation_does_not_hide_authorization_or_unexpected_errors(error):
    current = snapshot()
    current["state"]["pending"] = ["problem", "later"]
    request = Mock(side_effect=error)
    unavailable = Mock()
    matrix = WorkerMatrix("hermes", recovery=Mock(request=request))
    with pytest.raises(type(error)) as result:
        matrix.pending(current, on_unavailable=unavailable)
    assert result.value is error
    unavailable.assert_not_called()
    request.assert_called_once_with("GET", "runtime/matrix/events/problem")


def test_pending_isolation_does_not_hide_rendering_errors():
    current = snapshot()
    matrix = WorkerMatrix("hermes", recovery=Mock(request=Mock(return_value={"promoted_for": "someone"})))
    unavailable = Mock()
    with pytest.raises(KeyError):
        matrix.pending(current, on_unavailable=unavailable)
    unavailable.assert_not_called()


def test_repeated_start_does_not_race_with_matrix_or_tool_checkpoint_writes():
    current = snapshot()
    request = Mock(return_value=current)
    recovery = Mock(process="actual-process", request=request)
    matrix = WorkerMatrix("hermes", recovery=recovery)
    assert matrix.start() is current
    assert matrix.start() is current
    assert request.call_args_list == [call("GET", "runtime/matrix"), call("GET", "runtime/matrix")]


@pytest.mark.parametrize("change", ["actual-runtime", "process", "consumer-runtime"])
def test_foreign_native_state_is_rejected_before_mutation(change):
    current = snapshot()
    request = Mock(return_value=current)
    recovery = Mock(process="actual-process", request=request)
    matrix = WorkerMatrix("hermes", recovery=recovery)
    if change == "actual-runtime":
        current["runtime"] = "qwenpaw"
        with pytest.raises(RecoveryConflict):
            matrix.start()
        assert request.call_count == 1
    else:
        consumer = {"runtime": "hermes"}
        if change == "process":
            current["state"]["active_start"]["process_id"] = "old-process"
        else:
            consumer["runtime"] = "qwenpaw"
        with pytest.raises(RecoveryConflict):
            matrix.ingest(current, consumer, [])
        request.assert_not_called()


def test_native_rpc_exposes_the_same_common_matrix_entry():
    recovery = Mock(process="actual-process")
    recovery.request.return_value = snapshot()
    with patch("task_recovery_rpc.enabled", return_value=True), patch("task_recovery_rpc.Recovery", return_value=recovery):
        assert execute({"action": "matrix.load", "runtime": "hermes"}) == snapshot()
    recovery.request.assert_called_once_with("GET", "runtime/matrix")


def test_native_callback_does_not_need_to_fabricate_a_batch_cursor():
    current = snapshot()
    recovery = Mock(process="actual-process")
    recovery.request.return_value = {"etag": "persisted", "state": current["state"]}
    result = WorkerMatrix("hermes", recovery=recovery).ingest(current, None, [{"event_id": "$one"}])
    assert result["etag"] == "persisted"
    assert recovery.request.call_args.args[2]["consumer"] is None


@pytest.mark.parametrize("accepted", [True, False])
def test_attention_decision_does_not_create_independent_message_work(accepted):
    source = {"sender": "@human:test", "content": {"com.agentteams.answer": {
        "confirmation_id": "attention:T:one", "responses": []}}}
    matrix = WorkerMatrix("hermes", recovery=Mock())
    with patch("runtime_hitl.consume_attention", return_value=accepted), patch.object(matrix, "input", return_value=None):
        item = matrix.prepare_input("!room:test", "$answer", source, "message")
    assert item == {"room_id": "!room:test", "event_id": "$answer", "input": source, "intent": "context"}


def test_common_transport_sends_create_precondition_without_task_lease():
    with patch.dict(os.environ, {"AGENTTEAMS_PROCESS_ID": "actual-process", "AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid"}), \
            patch("task_recovery.Path.read_text", return_value="worker-token"), \
            patch("task_recovery.urllib.request.urlopen", return_value=io.BytesIO(b'{}')) as send:
        Recovery()._request("POST", "runtime/matrix", {"action": "start"}, create=True)
    request = send.call_args.args[0]
    headers = {key.lower(): value for key, value in request.header_items()}
    assert headers["if-none-match"] == "*"
    assert "if-match" not in headers
    assert json.loads(request.data)["action"] == "start"


@pytest.mark.parametrize("changed_content", [False, True])
def test_replay_of_legacy_control_with_missing_sdk_timestamp(changed_content):
    matrix = WorkerMatrix("openhuman", recovery=Mock())
    stored = {"sender": "@leader:test", "type": "org.agentteams.coordination",
              "origin_server_ts": 0, "content": {"body": "plan"}}
    source = {**stored, "origin_server_ts": 1234}
    if changed_content:
        source["content"] = {"body": "different"}
    with patch("runtime_hitl.consume_attention", return_value=None), patch.object(
        matrix, "input", return_value={"intent": "control", "input": stored}
    ):
        item = matrix.prepare_input("!room:test", "$wake", source, "control")
    assert item["input"] == (source if changed_content else stored)


def test_pending_batches_preserve_order_and_split_at_ten():
    keys = [matrix_event_key("!a:test", f"${n}") for n in range(23)]
    current = snapshot()
    current["state"]["pending"] = keys
    current["input_batch"] = True
    from urllib.parse import parse_qs, urlsplit
    calls = []

    def request(method, path):
        assert method == "GET" and path.startswith("runtime/matrix/events?")
        batch = parse_qs(urlsplit(path).query)["key"]
        calls.append(len(batch))
        return {key: {"event_id": key} for key in reversed(batch)}

    matrix = WorkerMatrix("hermes", recovery=Mock(request=request))
    assert matrix.pending(current) == [{"event_id": k} for k in keys]
    assert calls == [10, 10, 3]


def test_input_batch_preparation_reuses_miss_and_respects_older_controller():
    room, event = "!room:test", "$new"
    key = matrix_event_key(room, event)
    recovery = Mock()
    matrix = WorkerMatrix("codex", recovery=recovery)
    assert matrix.read_batch([key]) == {}
    recovery.request.assert_not_called()
    recovery.request.return_value = {key: None}
    cached = matrix.read_batch([key], enabled=True)
    matrix.prepare_input(room, event, {"type": "m.room.message", "content": {"body": "hi"}}, "message", cached=cached)
    recovery.request.assert_called_once()
    recovery.request.side_effect = pending_http_error(403)
    with pytest.raises(RecoveryConflict):
        matrix.read_batch([key], enabled=True)
    recovery.request.side_effect = pending_http_error(404)
    assert matrix.read_batch([key], enabled=True) == {}


def test_slow_read_receipts_do_not_hold_up_new_inbox_commits(tmp_path, monkeypatch):
    import threading
    from concurrent.futures import ThreadPoolExecutor
    from agentteams_receipts import Receipts
    from group_matrix import GroupRun

    config = tmp_path / "runtime.yaml"
    config.write_text("member:\n  matrixUserId: '@worker:test'\n")
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    monkeypatch.setenv("AGENTTEAMS_WORKER_HOME", str(tmp_path))
    room = "!room:test"
    outbox = Receipts(tmp_path)
    outbox.enqueue(room, "$old", "read")
    outbox.enqueue(room, "$other", "received")
    item = {"room_id": room, "event_id": "$new", "intent": "message",
            "input": {"type": "m.room.message", "sender": "@human:test", "content": {}}}
    saved = {"state": {"pending": [matrix_event_key(room, "$new")]}}
    store = Mock(process="actual-process", request=Mock(return_value=saved))
    consumer = {"runtime": "hermes", "account": "@worker:test"}
    started, release, sent = threading.Event(), threading.Event(), threading.Event()
    calls, senders = [], []

    def send(method, path, body):
        senders.append(threading.current_thread())
        calls.append(body["m.relates_to"]["event_id"])
        if calls[-1] == "$old":
            started.set()
            if not release.wait(5):
                raise TimeoutError
        else:
            sent.set()

    monkeypatch.setattr(GroupRun, "_matrix_request", staticmethod(send))
    with ThreadPoolExecutor(max_workers=1) as pool:
        first = pool.submit(WorkerMatrix("hermes", recovery=store).ingest, snapshot(), consumer, [])
        try:
            assert started.wait(2)
            assert first.result(timeout=1)["state"] == saved["state"]
            second = WorkerMatrix("hermes", recovery=store)
            assert second.ingest(snapshot(), consumer, [item])["state"] == saved["state"]
            assert calls == ["$old"]
            with outbox.connect() as db:
                assert db.execute("SELECT COUNT(*) FROM receipts WHERE status='read' AND delivered=0").fetchone() == (2,)
        finally:
            release.set()
    assert sent.wait(2)
    assert calls == ["$old", "$new"]
    assert senders[0] is senders[1]
    senders[0].join(timeout=2)
    with outbox.connect() as db:
        assert db.execute("SELECT status FROM receipts WHERE delivered=0").fetchall() == [("received",)]


def test_message_cancel_stays_a_worker_matrix_method():
    """The delivery path cancels the execution through the facade instance
    (message_execution.finish and the channel cancel paths). A de-indented
    definition silently turns it into a module-level function, so every reply
    then fails at delivery time with AttributeError (regression 685441334)."""
    assert "message_cancel" in vars(WorkerMatrix)
    assert callable(WorkerMatrix.message_cancel)
