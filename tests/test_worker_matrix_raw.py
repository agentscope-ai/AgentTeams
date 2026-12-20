"""Raw Matrix device binding shared by Codex and DeepSeek adapters."""
import hashlib
import io
import sys
from pathlib import Path
from unittest.mock import Mock
from urllib.parse import parse_qs, urlsplit
from urllib.error import HTTPError

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from task_recovery import RecoveryConflict
from worker_matrix_raw import publish_raw_saved, require_unencrypted_room


def checkpoint(attempt, text="saved", txn="stable"):
    cp = {"delivery": "pending", "reply_txn": txn, "version": 1,
          "result": {"key": "report", "size": len(text.encode()), "sha256": hashlib.sha256(text.encode()).hexdigest()}}
    if attempt:
        cp["reply_attempt"] = attempt
    return cp


def test_persist_device_before_native_send_and_preserve_relation():
    client = Mock()
    client.request.side_effect = [{"user_id": "@a:hs", "device_id": "A"},
        HTTPError("https://hs", 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))]
    sent = []
    bind = Mock(side_effect=lambda cp: sent.append(cp["reply_attempt"]))
    content = {"org.agentteams.progress_only": True, "m.relates_to": {"m.in_reply_to": {"event_id": "$src"}}}
    def send(room, body, txn):
        assert sent == [{"state": "sending", "user_id": "@a:hs", "device_id": "A"}]
        assert (room, txn) == ("!room:hs", "stable")
        assert body == {**content, "msgtype": "m.text", "body": "saved", "org.agentteams.reply_txn": txn}
        return "$saved"
    client.send_content.side_effect = send
    assert publish_raw_saved(client, "!room:hs", "saved", checkpoint({"state": "ready"}), "@a:hs", bind, content=content) == "$saved"
    bind.assert_called_once()


@pytest.mark.parametrize("proof", ["marker", "legacy", "absent", "encrypted"])
def test_changed_device_only_confirms_verified_native_event(proof):
    room, user = "!room:hs", "@a:hs"
    scope = None if proof == "legacy" else {"state": "sending", "user_id": user, "device_id": "A"}
    cp = checkpoint(scope)
    base = {"sender": user, "type": "m.room.message", "event_id": "$original",
            "room_id": room, "content": {"msgtype": "m.text", "body": "saved", "org.agentteams.reply_txn": "stable"}}
    decoys = [{**base, "sender": "@other:hs"}, {**base, "room_id": "!other:hs"},
              {**base, "content": {**base["content"], "body": "other"}}, {**base, "type": "m.room.encrypted"}]
    events = {"marker": [base], "legacy": [{**base, "content": {"msgtype": "m.text", "body": "saved"},
               "unsigned": {"transaction_id": "dsh-transformed"}}], "absent": [], "encrypted": [{**base, "type": "m.room.encrypted"}]}[proof]
    client = Mock()
    def request(method, path, body=None):
        assert method == "GET" and body is None
        if path.endswith("/whoami"):
            return {"user_id": user, "device_id": "B"}
        query = parse_qs(urlsplit(path).query)
        assert query["dir"] == ["b"] and "%21room%3Ahs" in path
        return {"end": "next", "chunk": decoys} if "from" not in query else {"chunk": events}
    client.request.side_effect = request
    bind = Mock()
    if proof in {"absent", "encrypted"}:
        with pytest.raises(RecoveryConflict, match="verification"):
            publish_raw_saved(client, room, "saved", cp, user, bind)
    else:
        assert publish_raw_saved(client, room, "saved", cp, user, bind, legacy_transaction_id=lambda _: "dsh-transformed") == "$original"
    client.send_content.assert_not_called()
    bind.assert_not_called()


def test_encrypted_room_rejects_native_plaintext():
    client = Mock()
    client.request.side_effect = [{"user_id": "@a:hs", "device_id": "A"}, {"algorithm": "m.megolm.v1.aes-sha2"}]
    cp = checkpoint({"state": "sending", "user_id": "@a:hs", "device_id": "A"})
    with pytest.raises(RecoveryConflict, match="encrypted"):
        publish_raw_saved(client, "!room:hs", "saved", cp, "@a:hs", Mock())
    client.send_content.assert_not_called()


def test_raw_worker_consumes_only_its_device_cursor_and_preserves_initial_timeline():
    from worker_matrix_raw import RawWorkerSync
    from worker_matrix_state import WorkerMatrix

    raw = {"event_id": "$assignment", "sender": "@manager:hs", "type": "m.room.message",
           "origin_server_ts": 123, "content": {"body": "assignment"}}
    room = "!task:hs"
    state = {"state": {"rooms": {}}, "instance_id": "container"}
    matrix = Mock(spec=WorkerMatrix)
    matrix.load.return_value = matrix.sync.return_value = state
    matrix.consumer.return_value = {"account": "@w:hs", "device": "current", "runtime": "codex",
                                    "format": "matrix-raw/sync-v3", "token": "my_cursor"}
    matrix.input.return_value = None
    matrix.prepare_input.return_value = {"room_id": room, "event_id": "$assignment"}
    client = Mock()
    observed = []
    def respond(method, path, body=None, **kwargs):
        if path.endswith("/state/m.room.encryption/"):
            raise HTTPError(path, 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
        if path.endswith("/whoami"):
            return {"user_id": "@w:hs", "device_id": "current"}
        if "since" not in parse_qs(urlsplit(path).query):
            return {"next_batch": "discovery-only", "rooms": {"invite": {"!old-invite:hs": {}}}}
        assert parse_qs(urlsplit(path).query) == {"timeout": ["0"], "full_state": ["true"], "since": ["my_cursor"]}
        return {"next_batch": "new", "rooms": {"join": {room: {"timeline": {"events": [raw], "limited": True, "prev_batch": "back"}}}}}
    client.request.side_effect = respond
    classify = Mock(return_value=("task_notification", "T"))
    consumer = RawWorkerSync(matrix, client, "@w:hs", classify, lambda payload: observed.append(payload) or {room})
    assert consumer.poll() == (state, {})
    matrix.consumer.assert_called_once_with(state, account="@w:hs", device="current", format="matrix-raw/sync-v3")
    classify.assert_called_once_with(room, raw)
    expected = {k: raw[k] for k in ("sender", "type", "origin_server_ts", "content")}
    matrix.prepare_input.assert_called_once_with(room, "$assignment", expected, "task_notification", task_id="T")
    matrix.sync.assert_called_once_with(state, matrix.consumer.return_value, "new",
        [{"room_id": room, "inputs": [matrix.prepare_input.return_value], "limited": True, "prev_batch": "back"}])
    assert "!old-invite:hs" in observed[0]["rooms"]["invite"]
    assert len(observed) == 2


def test_raw_worker_retains_source_classification_and_stops_on_undecryptable_input():
    from worker_matrix_raw import RawWorkerSync

    matrix, client, classify = Mock(), Mock(), Mock()
    matrix.input.return_value = {"intent": "context"}
    client.request.side_effect = HTTPError("https://hs", 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
    consumer = RawWorkerSync(matrix, client, "@w:hs", classify, Mock())
    raw = {"event_id": "$old", "type": "m.room.message", "sender": "@user:hs", "content": {"body": "text"}}
    consumer.inputs("!room:hs", [raw], "$old")
    classify.assert_not_called()
    assert matrix.prepare_input.call_args.args[-1] == "context"
    with pytest.raises(RecoveryConflict, match="decode"):
        consumer.inputs("!room:hs", [{**raw, "type": "m.room.encrypted"}])
    with pytest.raises(RecoveryConflict, match="different room"):
        consumer.inputs("!room:hs", [{**raw, "room_id": "!other:hs"}])
    matrix.sync.assert_not_called()


def test_raw_worker_skips_progress_but_keeps_actionable_inputs_and_history_boundary():
    from worker_matrix_raw import RawWorkerSync
    from worker_matrix_state import matrix_event_key

    matrix, client = Mock(), Mock()
    matrix.input.return_value = None
    client.request.side_effect = HTTPError("https://hs", 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
    classify = Mock(side_effect=lambda _, event: None if event["event_id"] == "$progress" else ("message", None))
    consumer = RawWorkerSync(matrix, client, "@w:hs", classify, Mock())
    room = "!task:hs"
    message = {"type": "m.room.message", "sender": "@leader:hs"}
    progress = {**message, "event_id": "$progress", "content": {"org.agentteams.progress_only": True}}
    coordination = {**message, "event_id": "$coordination", "content": {
        "org.agentteams.progress_only": True, "org.agentteams.coordination": {"version": "1"}},
    }
    supplement = {**message, "event_id": "$supplement", "content": {"body": "Use the revised input"}}

    assert len(consumer.inputs(room, [progress, coordination, supplement])) == 2
    assert [call.args[0] for call in matrix.input.call_args_list] == [
        matrix_event_key(room, "$coordination"), matrix_event_key(room, "$supplement"),
    ]
    matrix.input.reset_mock()
    assert consumer.inputs(room, [progress, supplement], until="$progress") == []
    matrix.input.assert_not_called()


def test_native_room_check_is_shared_by_history_rows_but_media_checks_current_state_again():
    from worker_matrix_raw import RawWorkerSync

    client, matrix = Mock(), Mock()
    raw = {"event_id": "$one", "type": "m.room.message", "sender": "@u", "content": {"body": "A"}}
    room = "!room:hs"
    client.request.side_effect = [HTTPError("https://hs", 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}')),
                                  {"algorithm": "m.megolm.v1.aes-sha2"}]
    matrix.input.return_value = None
    sync = RawWorkerSync(matrix, client, "@w:hs", lambda *_: ("message", None), Mock())
    sync.inputs(room, [raw, {**raw, "event_id":"$two"}])
    sync.inputs(room, [raw])  # A history page or pending input in the same round.
    sync.require_room(room)
    client.request.assert_called_once()
    with pytest.raises(RecoveryConflict, match="encrypted"):
        require_unencrypted_room(client, room)
    assert client.request.call_count == 2


@pytest.mark.parametrize(("status", "code"), [(403, "M_FORBIDDEN"), (404, "M_FORBIDDEN"), (500, "M_UNKNOWN")])
def test_unreadable_encryption_policy_never_allows_raw_media(status, code):
    client = Mock()
    client.request.side_effect = HTTPError("https://hs", status, "unreadable", {},
                                         io.BytesIO(('{"errcode":"' + code + '"}').encode()))
    with pytest.raises(HTTPError):
        require_unencrypted_room(client, "!room:hs")


def test_room_context_uses_only_prior_authorized_inputs_and_confirmed_worker_replies():
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import matrix_event_key

    def event(id, sender, body, **extra):
        return {"type":"m.room.message", "event_id":id, "sender":sender, "content":{"msgtype":"m.text", "body":body, **extra}}
    room, worker = "!r:hs", "@w:hs"
    user = event("$old", "@allowed:hs", "question")
    relation = {"m.relates_to":{"m.in_reply_to":{"event_id":"$old"}}}
    reply = event("$answer", worker, "answer", **relation)
    others = [event("$unknown","@allowed:hs","new input"), event("$forged",worker,"answer",**relation),
              event("$answer",worker,"changed",**relation), {**user,"room_id":"!other"}]
    accepted = {"room_id":room,"event_id":"$old","intent":"message","input":{"sender": user["sender"],"content":user["content"]},
                "execution":{"checkpoint":{"delivery":"delivered","reply_event":"$answer","result":{"sha256":hashlib.sha256(b"answer").hexdigest()}}}}
    matrix, client = Mock(), Mock()
    matrix.input.side_effect = lambda key: accepted if key==matrix_event_key(room,"$old") else None
    client.request.return_value = {"event":{"event_id":"$now","room_id":room},"events_before":[*others,reply,user],"events_after":[user]}
    allow = lambda _, item: item["sender"] == "@allowed:hs"
    assert [row["event_id"] for row in raw_room_history(client,matrix,worker,room,"$now",allow)] == ["$old","$answer"]
    assert raw_room_history(client,matrix,worker,room,"$now",lambda *_:False) == []
    accepted["execution"]["checkpoint"]["delivery"]="pending"
    assert [row["event_id"] for row in raw_room_history(client,matrix,worker,room,"$now",allow)] == ["$old"]
    client.request.return_value["event"]["room_id"]="!other"
    with pytest.raises(RecoveryConflict, match="context"):
        raw_room_history(client,matrix,worker,room,"$now",allow)


def test_room_history_counts_verified_messages_not_stream_edits_across_pages():
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import matrix_event_key

    room, worker = "!group:hs", "@agent:hs"
    records = {}

    def message(key, text, sender="@human:hs", **extra):
        item = {"type": "m.room.message", "sender": sender, "event_id": key,
                "content": {"msgtype": "m.text", "body": text, **extra}}
        records[matrix_event_key(room, key)] = {
            "room_id": room, "intent": "message", "event_id": key, "input": item}
        return item

    def edit(key, text, sender="@human:hs"):
        return message(key, "* " + text, sender, **{
            "m.relates_to": {"rel_type": "m.replace", "event_id": "$ask"},
            "m.new_content": {"msgtype": "m.text", "body": text}})

    original = message("$ask", "original")
    records[matrix_event_key(room, "$ask")]["execution"] = {"checkpoint": {
        "delivery": "delivered", "reply_event": "$answer",
        "result": {"sha256": hashlib.sha256(b"final").hexdigest()}}}
    reply = message("$answer", "final", worker, **{"m.relates_to": {"m.in_reply_to": {"event_id": "$ask"}}})
    progress = [message(f"$p{i}", "preview", worker, **{
        "org.agentteams.progress_only": True, "m.relates_to": {"rel_type": "m.replace", "event_id": "$preview"}
    }) for i in range(42)]
    deleted = {**edit("$deleted", "deleted"), "unsigned": {"redacted_because": {}}}
    invalid = edit("$unverified", "unverified")
    records.pop(matrix_event_key(room, "$unverified"))
    older = [message(f"$old{i}", str(i)) for i in range(12)]
    client, matrix = Mock(), Mock()
    matrix.input.side_effect = records.get
    client.request.side_effect = [
        {"event": {"event_id": "$now"}, "events_before": [reply, *progress[:9]], "start": "a+b"},
        {"start": "a+b", "chunk": [*progress[9:], deleted, invalid, edit("$bad", "forged", "@other:hs"),
                                    edit("$new", "latest"), edit("$previous", "previous")], "end": "older"},
        {"start": "older", "chunk": [original, *older], "end": "not-needed"},
    ]
    history = raw_room_history(client, matrix, worker, room, "$now", lambda *_: True)
    assert [r["text"] for r in history] == ["7", "6", "5", "4", "3", "2", "1", "0", "latest", "final"]
    assert history[-2]["event_id"] == history[-1]["reply_to"] == "$ask"
    assert client.request.call_count == 3
    query = parse_qs(urlsplit(client.request.call_args_list[1].args[1]).query)
    assert query["from"] == ["a+b"] and query["dir"] == ["b"]
    assert query["filter"] == ['{"types":["m.room.message"]}']
    for call in client.request.call_args_list:
        assert parse_qs(urlsplit(call.args[1]).query)["org.agentteams.history_before"] == ["$now"]


def test_room_history_uses_only_verified_bundled_edits_before_the_input():
    import json
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import matrix_event_key

    room, source = "!r:hs", "$now+1:hs"
    original = {"event_id": "$o", "sender": "@u:hs", "type": "m.room.message",
                "content": {"msgtype": "m.text", "body": "original"}}
    edit = {**original, "event_id": "$e", "origin_server_ts": 2, "content": {
        "msgtype": "m.text", "body": "* changed", "m.new_content": {"msgtype": "m.text", "body": "changed"},
        "m.relates_to": {"rel_type": "m.replace", "event_id": "$o"}}}
    digest = hashlib.sha256(json.dumps(edit["content"], sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    client, matrix = Mock(), Mock()
    records = {
        matrix_event_key(room, "$o"): {"room_id": room, "intent": "message", "event_id": "$o", "input": original},
        matrix_event_key(room, "$e"): {"room_id": room, "intent": "message", "event_id": "$e",
            "input": {**edit, "content": None}, "retired_content_sha256": digest},
    }
    matrix.input.side_effect = records.get

    def history(replacement):
        client.request.return_value = {"event": {"event_id": source, "origin_server_ts": 3},
            "events_before": [{**original, "unsigned": {"m.relations": {"m.replace": replacement}}}]}
        return raw_room_history(client, matrix, "@worker:hs", room, source, lambda *_: True)[0]["text"]

    assert history(edit) == "changed"
    client.request.assert_called_once()
    assert parse_qs(urlsplit(client.request.call_args.args[1]).query)["org.agentteams.history_before"] == [source]
    assert history({**edit, "content": {**edit["content"], "body": "forged"}}) == "original"
    assert history({**edit, "room_id": "!other:hs"}) == "original"
    records[matrix_event_key(room, "$e")]["input"]["origin_server_ts"] = 4
    assert history({**edit, "origin_server_ts": 4}) == "original"


def test_room_history_looks_past_hundreds_of_progress_events():
    from worker_matrix_raw import raw_room_history

    room = "!r:hs"
    progress = {"type": "m.room.message", "sender": "@w:hs", "content": {
        "msgtype": "m.notice", "body": "partial", "org.agentteams.progress_only": True}}
    question = {"type": "m.room.message", "event_id": "$ask", "sender": "@u:hs",
                "content": {"msgtype": "m.text", "body": "question"}}
    events = [{**progress, "event_id": f"$p{i}"} for i in range(445)] + [question]

    def request(method, path, **kwargs):
        if "/context/" in path:
            return {"event": {"event_id": "$now"}, "events_before": events[:10], "start": "10"}
        query = parse_qs(urlsplit(path).query)
        start = int(query["from"][0])
        end = start + int(query["limit"][0])
        return {"start": str(start), "chunk": events[start:end], "end": str(end) if end < len(events) else None}

    client, matrix = Mock(), Mock()
    client.request.side_effect = request
    matrix.input.return_value = {"room_id": room, "intent": "message", "event_id": "$ask", "input": question}
    rows = raw_room_history(client, matrix, "@w:hs", room, "$now", lambda *_: True)
    assert [r["event_id"] for r in rows] == ["$ask"]
    matrix.input.assert_called_once()


def test_room_history_stops_on_repeated_cursor_and_rejects_wrong_boundary():
    from worker_matrix_raw import raw_room_history

    client = Mock()
    page = {"event": {"event_id": "$now"}, "events_before": [], "start": "a"}
    client.request.side_effect = [page, {"start": "a", "end": "a", "chunk": []}]
    assert raw_room_history(client, Mock(), "@w:hs", "!r:hs", "$now", Mock()) == []
    client.request.side_effect = [page, {"start": "other", "chunk": []}]
    with pytest.raises(RecoveryConflict):
        raw_room_history(client, Mock(), "@w:hs", "!r:hs", "$now", Mock())


@pytest.mark.parametrize("compacted_content", [None, {}])
def test_room_context_skips_compacted_input_and_its_reply_without_stalling_neighbors(compacted_content):
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import matrix_event_key

    room, worker, human = "!room:hs", "@worker:hs", "@human:hs"
    def event(event_id, sender, body, **extra):
        return {"type": "m.room.message", "event_id": event_id, "sender": sender,
                "content": {"msgtype": "m.text", "body": body, **extra}}

    older = event("$older", human, "older live")
    retired = event("$retired", human, "old retired input")
    answer = event("$reply", worker, "confirmed old reply",
                   **{"m.relates_to": {"m.in_reply_to": {"event_id": "$retired"}}})
    latest = event("$latest", human, "latest live")
    records = {}
    for item in [older, retired, latest]:
        records[matrix_event_key(room, item["event_id"])] = {
            "room_id": room, "event_id": item["event_id"], "intent": "message",
            "input": {"sender": human, "content": item["content"]},
        }
    old = records[matrix_event_key(room, "$retired")]
    old["input"]["content"] = compacted_content
    old["content_digest"] = "sha256:retired-source"
    old["execution"] = {"checkpoint": {"delivery": "delivered", "reply_event": "$reply",
                        "result": {"sha256": hashlib.sha256(b"confirmed old reply").hexdigest()}}}
    matrix, client = Mock(), Mock()
    matrix.input.side_effect = records.get
    client.request.return_value = {"event": {"event_id": "$now", "room_id": room},
                                   "events_before": [latest, answer, retired, older]}
    # Native decoders require the source dict. Compacted rows must never be
    # passed to the decoder even when their outgoing reply was confirmed.
    admit = Mock(side_effect=lambda _, item: bool(item["content"]["body"]))
    assert [row["event_id"] for row in raw_room_history(client, matrix, worker, room, "$now", admit)] == ["$older", "$latest"]
    # Check newest first so paging can stop as soon as enough messages are admitted.
    assert [call.args[1]["event_id"] for call in admit.call_args_list] == ["$latest", "$older"]


@pytest.mark.parametrize("error", [None, RecoveryConflict("durable record unavailable")])
def test_raw_live_sync_quarantines_only_deterministic_unsupported_inputs(error):
    from worker_matrix_raw import RawWorkerSync

    blocked, healthy = "!unsupported:hs", "!healthy:hs"
    state = {"intake_quarantine": 1, "state": {"rooms": {}}, "instance_id": "worker"}
    matrix, client = Mock(), Mock()
    matrix.load.return_value = matrix.sync.return_value = state
    matrix.consumer.return_value = {"token": "from"}
    matrix.input.return_value = None
    matrix.input.side_effect = error
    matrix.prepare_input.return_value = {"room_id": healthy, "event_id": "$fresh"}
    normal = {"event_id": "$fresh", "sender": "@u:hs", "type": "m.room.message", "content": {"body": "new"}}
    blocked_events = [
        {**normal, "event_id": "$encrypted", "type": "m.room.encrypted", "content": {"ciphertext": "not retained"}},
        {**normal, "event_id": "$malformed", "content": ["not retained"]},
    ]
    def respond(method, path, body=None, **kwargs):
        if path.endswith("/whoami"):
            return {"user_id": "@w:hs", "device_id": "worker-device"}
        if path.endswith("/state/m.room.encryption/"):
            raise HTTPError(path, 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
        return {"next_batch": "after", "rooms": {"join": {
            blocked: {"timeline": {"events": blocked_events}},
            healthy: {"timeline": {"events": [normal]}},
        }}}
    client.request.side_effect = respond
    receiver = RawWorkerSync(matrix, client, "@w:hs", Mock(return_value=("message", None)),
                             lambda payload: {blocked, healthy})
    receiver.ready = True
    if error:
        with pytest.raises(RecoveryConflict, match="durable record unavailable"):
            receiver.poll()
        matrix.sync.assert_not_called()
        return
    assert receiver.poll() == (state, {})
    assert matrix.sync.call_args.args[2] == "after"
    assert matrix.sync.call_args.args[3] == [
        {"room_id": healthy, "inputs": [matrix.prepare_input.return_value], "limited": False, "prev_batch": None}]
    quarantine = matrix.sync.call_args.kwargs["quarantine"]
    assert [(i["room_id"], i["event_id"], i["reason"]) for i in quarantine] == [
        (blocked, "$encrypted", "unsupported_encrypted_event"), (blocked, "$malformed", "malformed_message")]
    assert all(len(i["digest"]) == 64 and set(i) == {"room_id", "event_id", "reason", "digest"} for i in quarantine)
    assert "not retained" not in str(quarantine)


@pytest.mark.parametrize("mode", ["limited", "reconnect", "incremental", "no-token"])
def test_quarantine_keeps_the_previous_anchor_and_required_history(mode):
    from worker_matrix_raw import RawWorkerSync
    from worker_matrix_state import WorkerMatrix

    room = "!room:hs"
    recovery = Mock(process="p")
    matrix = WorkerMatrix("codex", recovery=recovery)
    start = {"process_id": "p", "runtime": "codex", "instance_id": "i"}
    state = {"rooms": {room: {"through": "$old"}}, "consumers": {}, "active_start": start}
    if mode != "reconnect":
        state["consumers"]["raw"] = {"account": "@w:hs", "device": "d", "runtime": "codex",
                                     "format": "matrix-raw/sync-v3", "token": "from"}
    snapshot = {"intake_quarantine": 1, "state": state, "instance_id": "i", "runtime": "codex"}
    matrix.load = Mock(return_value=snapshot)
    matrix.ingest = Mock(return_value=snapshot)
    event = {"type": "m.room.encrypted", "event_id": "$unsupported", "sender": "@u:hs", "content": {}}
    timeline = {"events": [event], "limited": mode in {"limited", "no-token"}}
    if mode != "no-token":
        timeline["prev_batch"] = "back"

    def request(method, path, **kwargs):
        if path.endswith("/whoami"):
            return {"user_id": "@w:hs", "device_id": "d"}
        return {"next_batch": "new", "rooms": {"join": {room: {"timeline": timeline}}}}

    receiver = RawWorkerSync(matrix, Mock(request=request), "@w:hs", Mock(), lambda _: {room})
    receiver.ready = True
    if mode == "no-token":
        with pytest.raises(RecoveryConflict, match="backfill token"):
            receiver.poll()
        matrix.ingest.assert_not_called()
        return
    receiver.poll()
    _, cursor, inputs, rooms = matrix.ingest.call_args.args
    assert cursor["token"] == "new" and not inputs
    assert matrix.ingest.call_args.kwargs["quarantine"][0]["event_id"] == "$unsupported"
    assert rooms == ({} if mode == "incremental" else {room: {"through": "$old", "gaps": ["back"]}})


def test_leader_fallback_preserves_the_original_event_and_explicit_route():
    from worker_matrix_raw import RawWorkerSync

    matrix = Mock()
    matrix.input.return_value = None
    fallback = Mock(return_value={"eligible": True})
    message = {"event_id": "$one", "type": "m.room.message", "sender": "@human:hs",
               "origin_server_ts": 1, "content": {"msgtype": "m.text", "body": "Please check."}}
    consumer = RawWorkerSync(matrix, Mock(), "@leader:hs", Mock(return_value=None),
                             Mock(), leader_intake=fallback)
    consumer.checked_rooms.add("!room:hs")

    assert len(consumer.inputs("!room:hs", [message])) == 1
    matrix.prepare_input.assert_called_once_with("!room:hs", "$one", {
        k: message[k] for k in ("type", "sender", "content", "origin_server_ts")
    }, "message", task_id=None, leader_intake=True)
    fallback.assert_called_once_with("!room:hs", message)
    assert "m.mentions" not in message["content"]

    consumer.classify.return_value = ("message", None)
    fallback.reset_mock()
    matrix.prepare_input.reset_mock()
    consumer.inputs("!room:hs", [message])
    fallback.assert_not_called()
    assert "leader_intake" not in matrix.prepare_input.call_args.kwargs


def test_native_classifier_can_persist_its_leader_work_decision():
    from worker_matrix_raw import RawWorkerSync

    matrix = Mock()
    matrix.input.return_value = None
    consumer = RawWorkerSync(matrix, Mock(), "@leader:hs", Mock(return_value=("message", None, True)), Mock())
    consumer.checked_rooms.add("!room:hs")
    event = {"event_id": "$one", "type": "m.room.message", "sender": "@human:hs",
             "content": {"msgtype": "m.text", "body": "Please check"}}
    assert len(consumer.inputs("!room:hs", [event])) == 1
    assert matrix.prepare_input.call_args.kwargs == {"task_id": None, "leader_intake": True}


def test_retired_room_turn_requires_matching_original_content_and_current_admission():
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import matrix_event_key

    room, worker = "!team:hs", "@leader:hs"
    user = {"type": "m.room.message", "event_id": "$ask", "sender": "@admin:hs", "origin_server_ts": 1,
            "content": {"msgtype": "m.text", "body": "有新issue吗 <&>"}}
    reply = {"type": "m.room.message", "event_id": "$reply", "sender": worker,
             "content": {"msgtype": "m.text", "body": "安排 #185 吗？",
                         "m.relates_to": {"m.in_reply_to": {"event_id": "$ask"}}}}
    # The Controller hashes Go json.Marshal(content) before dropping the body.
    digest = hashlib.sha256(r'{"body":"有新issue吗 \u003c\u0026\u003e","msgtype":"m.text"}'.encode()).hexdigest()
    prior = {"intent": "message", "room_id": room, "event_id": "$ask", "retired_content_sha256": digest,
             "input": {"sender": user["sender"], "type": user["type"], "content": None, "origin_server_ts": 1},
             "execution": {"checkpoint": {"delivery": "delivered", "reply_event": "$reply",
                 "result": {"sha256": hashlib.sha256(reply["content"]["body"].encode()).hexdigest()}}}}
    client, matrix = Mock(), Mock()
    matrix.input.side_effect = {matrix_event_key(room, "$ask"): prior}.get
    page = {"event": {"event_id": "$next", "room_id": room}, "events_before": [reply, user]}
    client.request.return_value = page

    def history(allow=True):
        return raw_room_history(client, matrix, worker, room, "$next", lambda _, event: allow and event == {
            **user, "room_id": room})

    assert [r["text"] for r in history()] == ["有新issue吗 <&>", "安排 #185 吗？"]
    assert prior["input"]["content"] is None
    assert history(False) == []
    for change in ({"sender": "@other:hs"}, {"room_id": "!other:hs"}, {"unsigned": {"redacted_because": {}}},
                   {"origin_server_ts": 2}, {"content": {**user["content"], "body": "替换过的内容"}}):
        page["events_before"] = [reply, {**user, **change}]
        assert history() == []
    page["events_before"] = [reply]
    assert history() == []

    # Progress events can push the request outside /context while its reply is still visible.
    path = "/_matrix/client/v3/rooms/%21team%3Ahs/event/%24ask"
    client.request.side_effect = [page, user]
    assert [r["event_id"] for r in history()] == ["$ask", "$reply"]
    client.request.assert_called_with("GET", path)
    # The same verified original found by ID and later by pagination is still one turn.
    client.request.side_effect = [{**page, "start": "prev"}, user,
                                  {"start": "prev", "chunk": [user]}]
    assert [r["event_id"] for r in history()] == ["$ask", "$reply"]
    client.request.side_effect = [page, user]
    assert history(False) == []
    for change in ({"event_id": "$other"}, {"room_id": "!other:hs"}, {"sender": "@other:hs"},
                   {"unsigned": {"redacted_because": {}}}, {"content": {**user["content"], "body": "edited"}}):
        client.request.side_effect = [page, {**user, **change}]
        assert history() == []
    for code in (403, 404):
        client.request.side_effect = [page, HTTPError(path, code, "", {}, None)]
        assert history() == []
    page["events_before"] = [{**reply, "event_id": "$unconfirmed"}]
    client.request.side_effect = [page]
    assert history() == []


def test_batch_does_not_fetch_progress_or_rows_behind_anchor():
    from worker_matrix_raw import RawWorkerSync
    from worker_matrix_state import matrix_event_key

    matrix = Mock(batch_enabled=True)
    client = Mock()
    client.request.side_effect = HTTPError("https://hs", 404, "missing", {}, io.BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
    consumer = RawWorkerSync(matrix, client, "@w:hs", Mock(return_value=None), Mock())
    msg = {"type": "m.room.message", "sender": "@u:hs"}
    progress = {"org.agentteams.progress_only": True}
    rows = [{**msg, "event_id": "$step", "content": progress},
            {**msg, "event_id": "$ctrl", "content": {**progress, "com.agentteams.control": {}}},
            {**msg, "event_id": "$stop", "content": progress},
            {**msg, "event_id": "$older", "content": {"body": "old"}}]
    keys = []
    matrix.read_batch.side_effect = lambda batch: keys.extend(batch) or dict.fromkeys(keys)
    consumer.inputs("!r:hs", rows, until="$stop")
    assert keys == [matrix_event_key("!r:hs", "$ctrl")]


def test_room_history_batches_inputs_without_looking_past_ten_messages():
    from worker_matrix_raw import raw_room_history
    from worker_matrix_state import WorkerMatrix, matrix_event_key

    room = "!team:hs"
    events = [{"event_id": f"${i}", "sender": "@a:hs", "type": "m.room.message",
               "content": {"msgtype": "m.text", "body": str(i)}} for i in range(13)]
    records = {matrix_event_key(room, e["event_id"]): {
        "intent": "message", "room_id": room, "event_id": e["event_id"], "input": e} for e in events}
    events.insert(0, {**events[0], "event_id": "$progress",
                      "content": {**events[0]["content"], "org.agentteams.progress_only": True}})
    client = Mock()
    client.request.return_value = {"event": {"event_id": "$now"}, "events_before": events, "start": "older"}
    recovery = Mock()
    def read(method, path):
        keys = parse_qs(urlsplit(path).query)["key"]
        return {k: records[k] for k in keys}
    recovery.request.side_effect = read
    matrix = WorkerMatrix("codex", recovery=recovery)
    matrix.batch_enabled = True
    history = raw_room_history(client, matrix, "@worker:hs", room, "$now", lambda *_: True)
    assert [row["text"] for row in history] == [str(i) for i in reversed(range(10))]
    assert recovery.request.call_count == client.request.call_count == 1


@pytest.mark.parametrize("mode, expected", [
    ("fast", [8, 8, 8, 8, 8]),
    ("slow", [8, 7.4, 4.8, 2.2]),
    ("late", [8, 7.4, 4.8, 2.2]),
    ("retry", [8, 1.85]),
    ("fallback", [8, 0.1]),
    ("no_retry", [8]),
])
def test_raw_history_input_reads_share_round_budget(monkeypatch, tmp_path, mode, expected):
    import json
    from types import SimpleNamespace
    import task_recovery
    import worker_matrix_history as history
    from worker_matrix_raw import RawWorkerSync
    from worker_matrix_state import WorkerMatrix

    now = 0
    timeouts = []

    def advance(seconds):
        nonlocal now
        now += seconds

    def respond(request, timeout):
        timeouts.append(timeout)
        if "/events/" in request.full_url:
            if mode == "fallback" and not request.full_url.endswith("/live"):
                advance(timeout)
                raise TimeoutError
            return io.BytesIO(b"null")
        keys = parse_qs(urlsplit(request.full_url).query)["key"]
        if mode == "retry" and len(timeouts) == 1:
            advance(7.9)
            raise TimeoutError
        if mode in {"fallback", "no_retry"}:
            advance(9.9)
            if mode == "no_retry":
                raise TimeoutError
            raise HTTPError(request.full_url, 404, "no batch endpoint", {}, io.BytesIO())
        delay = 0.2 if mode == "fast" else 2.6
        if delay > timeout and mode != "late":
            advance(timeout)
            raise TimeoutError
        advance(delay)
        return io.BytesIO(json.dumps(dict.fromkeys(keys)).encode())

    monkeypatch.setattr(history, "time", SimpleNamespace(monotonic=lambda: now))
    monkeypatch.setattr(task_recovery, "time", SimpleNamespace(sleep=advance))
    monkeypatch.setattr("urllib.request.urlopen", respond)
    token = tmp_path / "token"
    token.write_text("test")
    monkeypatch.setenv("AGENTTEAMS_AUTH_TOKEN_FILE", str(token))
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.invalid")
    monkeypatch.setenv("AGENTTEAMS_PROCESS_ID", "p")
    matrix = WorkerMatrix("codex", recovery=task_recovery.Recovery())
    matrix.batch_enabled = True
    rooms = {"one": {"gaps": ["g"], "backfill": {"g": {"from_token": "g", "until": ""}}}}
    start = {"instance_id": "i", "runtime": "codex", "process_id": "p"}
    snapshot = {"instance_id": "i", "runtime": "codex", "etag": "e",
                "state": {"active_start": start, "rooms": rooms, "consumers": {}, "pending": ["live"]}}
    matrix.load = Mock(return_value=snapshot)
    matrix.sync = Mock(return_value=snapshot)
    matrix.backfill = Mock(return_value=snapshot)
    events = [{"type": "m.room.message", "event_id": f"${i}", "sender": "@a:hs",
               "content": {"msgtype": "m.text", "body": "hi"}} for i in range(50)]
    client = Mock()
    client.request.side_effect = [{"user_id": "@w:hs", "device_id": "d"},
                                  {"next_batch": "new"}, {"start": "g", "chunk": events}]
    runner = RawWorkerSync(matrix, client, "@w:hs", lambda *_: ("message", None), lambda _: set(rooms))
    runner.require_room = lambda _: None
    latest, errors = runner.poll()
    assert timeouts == pytest.approx(expected)
    assert latest["state"]["pending"] == ["live"]
    if mode == "fast":
        assert not errors
        assert len(matrix.backfill.call_args.args[1]["inputs"]) == 50
    else:
        assert isinstance(errors["one"], TimeoutError)
        matrix.backfill.assert_not_called()
    matrix.input("live")
    assert timeouts[-1] == 15


def test_raw_history_request_uses_remaining_round_time(monkeypatch):
    from types import SimpleNamespace
    import worker_matrix_history as history
    from worker_matrix_raw import RawWorkerSync

    now = 0
    monkeypatch.setattr(history, "time", SimpleNamespace(monotonic=lambda: now))
    rooms = {r: {"gaps": [r], "backfill": {r: {"from_token": r, "until": ""}}} for r in ("one", "two")}
    start = {"instance_id": "i", "runtime": "codex", "process_id": "p"}
    snapshot = {"instance_id": "i", "runtime": "codex", "state": {"active_start": start, "rooms": rooms}}
    matrix = Mock(runtime="codex", recovery=SimpleNamespace(process="p"), history_round_offset=0)
    matrix.load.return_value = matrix.sync.return_value = matrix.backfill.return_value = snapshot
    matrix.consumer.return_value = {"token": ""}
    timeouts = []

    def request(method, path, **kwargs):
        nonlocal now
        if path.endswith("/whoami"):
            return {"user_id": "@w:hs", "device_id": "current"}
        if "/sync?" in path:
            return {"next_batch": "new"}
        token = parse_qs(urlsplit(path).query)["from"][0]
        timeouts.append(kwargs["timeout"])
        if token == "two":
            raise TimeoutError
        now += 6
        return {"start": token, "chunk": []}

    consumer = RawWorkerSync(matrix, Mock(request=request), "@w:hs", Mock(), lambda payload: set(rooms))
    _, failures = consumer.poll()
    assert timeouts == [8, 4]
    assert set(failures) == {"two"} and consumer.ready
    assert matrix.backfill.call_count == 1
    assert matrix.backfill.call_args.args[1]["room_id"] == "one"
    assert rooms["two"]["backfill"]["two"] == {"from_token": "two", "until": ""}


@pytest.mark.parametrize("ending", ["deadline", "success", "replacement", "unavailable"])
def test_raw_history_uses_one_fresh_dispatch_snapshot_after_timeout(monkeypatch, ending):
    from types import SimpleNamespace
    import worker_matrix_history as history
    from task_recovery import RecoveryUnavailable
    from worker_matrix_raw import RawWorkerSync

    now = 0
    monkeypatch.setattr(history, "time", SimpleNamespace(monotonic=lambda: now))
    rooms = {r: {"gaps": [r], "backfill": {r: {"from_token": r, "until": ""}}} for r in ("one", "two")}
    start = {"instance_id": "i", "runtime": "codex", "process_id": "p"}
    snapshot = {"instance_id": "i", "runtime": "codex", "state": {"active_start": start, "rooms": rooms}}
    matrix = Mock(runtime="codex", recovery=SimpleNamespace(process="p"), history_round_offset=0)
    matrix.sync.return_value = matrix.backfill.return_value = snapshot
    matrix.consumer.return_value = {"token": ""}
    refreshes = []

    def load():
        nonlocal now
        if now < 7:
            return snapshot
        refreshes.append(now)
        now += 3
        if ending == "unavailable":
            raise RecoveryUnavailable("read failed")
        current = dict(start, process_id="other") if ending == "replacement" else start
        return {**snapshot, "state": {"active_start": current, "rooms": rooms, "pending": ["live"]}}

    matrix.load.side_effect = load

    def request(method, path, **kwargs):
        nonlocal now
        if path.endswith("/whoami"):
            return {"user_id": "@w:hs", "device_id": "current"}
        if "/sync?" in path:
            return {"next_batch": "new"}
        token = parse_qs(urlsplit(path).query)["from"][0]
        if token == "two" and ending != "success":
            now += kwargs["timeout"]
            raise TimeoutError
        now += 6 if token == "one" else 1
        return {"start": token, "chunk": []}

    consumer = RawWorkerSync(matrix, Mock(request=request), "@w:hs", Mock(), lambda payload: set(rooms))
    if ending in {"replacement", "unavailable"}:
        with pytest.raises(RecoveryConflict if ending == "replacement" else RecoveryUnavailable):
            consumer.poll()
        assert not consumer.ready
        return
    fresh, failures = consumer.poll()
    assert fresh["state"]["pending"] == ["live"]
    if ending == "success":
        assert not failures and matrix.backfill.call_count == 2 and refreshes == [7]
    else:
        assert isinstance(failures["two"], TimeoutError)
        assert matrix.backfill.call_count == 1
        assert refreshes == [10] and now == 13
