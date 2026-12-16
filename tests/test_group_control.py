from pathlib import Path
import sys
from unittest.mock import Mock, patch

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))

from runtime_control import group_control_target
from group_matrix import GroupRun
from worker_matrix_state import WorkerMatrix, dispatch_input, matrix_event_key


def test_pending_supplement_can_retry_failed_run_closure(tmp_path):
    start = {"instance_id": "worker", "process_id": "process", "runtime": "codex"}
    recovery = Mock(process=start["process_id"])
    matrix = WorkerMatrix("codex", recovery=recovery)
    matrix.start = Mock(return_value={"instance_id": start["instance_id"]})
    original = {"room_id": "!room:test", "controllers": ["@human:test"], "owner": start, "ended": False}
    completed = {**original, "ended": True}
    recovery.request.side_effect = [OSError("storage unavailable"), original, completed, completed]
    run_id = "b" * 32
    with patch("tempfile.gettempdir", return_value=str(tmp_path)):
        with pytest.raises(OSError, match="storage unavailable"):
            matrix.group_run(run_id, "end")
        assert matrix.group_run(run_id) == completed
        assert matrix.group_run(run_id) == completed
    assert [call.args[0] for call in recovery.request.call_args_list] == ["POST", "GET", "POST", "GET"]
    assert not list(tmp_path.iterdir())


def test_idle_matrix_sync_queues_the_original_supplement_after_worker_restart():
    from io import BytesIO
    from urllib.error import HTTPError

    room, sender, agent, run_id = "!room:test", "@human:test", "@worker:test", "a" * 32
    key = matrix_event_key(room, "$late")
    start = {"process_id": "worker-after-restart", "runtime": "codex", "instance_id": "instance"}
    snapshot = {"state": {"active_start": start, "group_controls": [key]}}
    record = {"room_id": room, "event_id": "$late", "intent": "control", "input": {"type": "com.agentteams.group_control",
              "sender": sender, "content": {"version": 1, "action": "steer", "body": "supplement",
              "targets": [{"agent_id": agent, "run_id": run_id}]}}}
    config = {"member": {"matrixUserId": agent}}
    matrix = WorkerMatrix("codex", recovery=Mock())
    matrix.load = Mock(return_value=snapshot)
    matrix.input = Mock(return_value=record)
    matrix.group_run = Mock(return_value={"room_id": room, "controllers": [sender], "owner": start, "ended": False})
    def transport(method, path, body=None):
        assert method == "GET", "Queueing does not send a Matrix read receipt"
        if path.endswith("/whoami"):
            return {"user_id": agent}
        if path.endswith("/state/m.room.encryption/"):
            raise HTTPError(path, 404, "Not found", {}, BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
        if path.endswith("/joined_members"):
            return {"joined": {agent: {}, sender: {}}}
        raise AssertionError(path)

    def settle(_key, action, **fields):
        assert _key == key
        assert action == "queue_ended" and fields == {"run_id": run_id}
        if not failures:
            failures.append("write failed")
            raise OSError("write failed")
        record.update(intent="message", promoted_for=agent)
        return {"status": "queued"}

    failures = []
    with patch("group_matrix._config", return_value=config), patch.object(GroupRun, "_matrix_request", side_effect=transport), \
            patch.object(matrix, "group_control", side_effect=settle) as update:
        matrix.recover_group_controls(snapshot)
        update.assert_not_called()
        matrix.group_run.return_value["owner"] = {**start, "process_id": "stopped-worker"}
        matrix.recover_group_controls(snapshot)
        matrix.recover_group_controls(snapshot)
        matrix.recover_group_controls(snapshot)
    assert update.call_count == 2
    source = dispatch_input(record)
    assert source["event_id"] == "$late" and source["room_id"] == room
    assert source["input"] == {"sender": sender, "type": "m.room.message",
                               "content": {"msgtype": "m.text", "body": "supplement",
                                           "m.mentions": {"user_ids": [agent]}}}
    assert record["input"]["type"] == "com.agentteams.group_control"


def test_group_supplement_targets_only_the_current_agent_and_run():
    raw = {"type": "com.agentteams.group_control", "event_id": "$request", "sender": "@human:test",
           "content": {"version": 1, "action": "steer", "body": "use the updated input",
                       "targets": [{"agent_id": "@first:test", "run_id": "first"},
                                   {"agent_id": "@second:test", "run_id": "second"}]}}
    assert group_control_target(raw, "@first:test") == {
        "action": "steer", "run_id": "first", "body": "use the updated input",
    }
    assert group_control_target(raw, "@second:test")["run_id"] == "second"
    assert group_control_target(raw, "@other:test") is None
    raw["content"]["action"] = "stop"
    assert group_control_target(raw, "@first:test") is None


def test_closed_run_leaves_late_controls_to_the_persistent_inbox():
    ledger, request = Mock(), Mock(return_value={"event_id": "$complete"})
    run = GroupRun("codex", {"room": "!room:test", "run_id": "a" * 32,
                            "message_run": "$start", "controllers": ["@human:test"],
                            "recover_controls": True}, ledger=ledger, request=request)
    with patch.object(run, "poll") as poll:
        run.close("completed")
        poll.assert_not_called()
    ledger.group_run.assert_called_once_with("a" * 32, "end")
    assert request.call_args.args[-1]["com.agentteams.execution"]["status"] == "completed"


def test_terminal_group_receipt_can_be_delivered_by_a_later_turn():
    room, sender, agent = "!room:test", "@human:test", "@first:test"
    request = Mock(return_value={"event_id": "$ack"})
    ledger = Mock()
    ledger.pending.return_value = [{"room_id": room, "event_id": "$input",
        "execution": {"status": "accepted"},
        "input": {"sender": sender, "type": "com.agentteams.group_control", "content": {
            "version": 1, "action": "steer", "body": "updated input",
            "targets": [{"agent_id": agent, "run_id": "last-turn"}],
        }}}]
    run = GroupRun("codex", {"room": room, "agent": agent, "run_id": "current-turn"}, request=request, ledger=ledger)
    run.recover_receipts({})
    method, path, body = request.call_args.args
    assert method == "PUT" and "/send/com.agentteams.group_control_ack/" in path
    assert body["run_id"] == "last-turn" and body["request_event_id"] == "$input"
    assert ledger.group_control.call_args.args[-1] == "ack"


def test_no_native_claim_if_requester_left_room():
    room, sender, agent = "!room:test", "@human:test", "@first:test"
    request = Mock(return_value={"joined": {agent: {}}})
    ledger = Mock()
    run = GroupRun("codex", {"room": room, "agent": agent, "run_id": "turn", "sender": sender},
                   request=request, ledger=ledger)
    raw = {"event_id": "$stop", "sender": sender, "type": "com.agentteams.group_control", "content": {
        "version": 1, "action": "stop", "targets": [{"agent_id": agent, "run_id": "turn"}],
    }}
    with patch("group_matrix._config", return_value={"team": {"teamRoomId": room}, "member": {"matrixUserId": agent}}):
        assert run.claim(raw) is None
    ledger.accept.assert_not_called()
    ledger.group_control.assert_not_called()


def test_advertised_run_can_be_controlled_in_a_joined_room_outside_the_team_room():
    from io import BytesIO
    from urllib.error import HTTPError

    room, sender, agent = "!collaboration:test", "@human:test", "@first:test"
    config = {"team": {"teamRoomId": "!team:test"}, "member": {"matrixUserId": agent}}
    ledger = Mock()
    ledger.load.return_value = {"group_control_version": 1}
    ledger.pending.return_value = []
    ledger.input.return_value = None
    ledger.group_control.return_value = {"apply": True}

    def request(method, path, body=None):
        if path.endswith("/whoami"):
            return {"user_id": agent}
        if path.endswith("/state/m.room.encryption/"):
            raise HTTPError(path, 404, "Not found", {}, BytesIO(b'{"errcode":"M_NOT_FOUND"}'))
        if path.endswith("/joined_members"):
            return {"joined": {agent: {}, sender: {}}}
        if "/sync?" in path:
            return {"next_batch": "cursor"}
        if method == "PUT":
            return {"event_id": "$status"}
        raise AssertionError(path)

    with patch("group_matrix.enabled", return_value=True), patch("group_matrix._config", return_value=config), \
            patch("group_matrix.WorkerMatrix", return_value=ledger):
        run = GroupRun.start("codex", room, sender, "$turn", request=request)
        assert run is not None
        control = run.claim({"event_id": "$request", "sender": sender, "type": "com.agentteams.group_control",
                             "content": {"version": 1, "action": "stop", "targets": [
                                 {"agent_id": agent, "run_id": run.scope["run_id"]}]}})
        assert control["action"] == "stop"
        assert ledger.accept.call_args.args[:2] == (room, "$request")


def test_task_control_requires_a_current_task_and_its_authorized_operator():
    room, leader, worker = "!task:test", "@leader:test", "@worker:test"
    identity = {"team_id": "team", "task_id": "exec-one", "generation": 2}
    config = {"team": {"name": "team", "leaderName": "leader", "members": [
        {"name": "leader", "role": "team_leader", "matrixUserId": leader},
    ]}, "member": {"matrixUserId": worker}}
    ledger = Mock()
    ledger.recovery.tools_current.side_effect = [
        {"room_id": "!previous:test", "status": "in_progress"},
        {"room_id": room, "status": "in_progress"},
    ]
    ledger.input.return_value = None
    ledger.group_control.return_value = {"apply": True}
    run = GroupRun("codex", {"room": room, "agent": worker, "run_id": "current", "task": identity,
                   "controllers": [leader]}, ledger=ledger,
                   request=Mock(return_value={"joined": {leader: {}, worker: {}, "@bystander:test": {}}}))
    raw = {"event_id": "$stop", "sender": leader, "type": "com.agentteams.group_control", "content": {
        "version": 1, "action": "stop", "targets": [{"agent_id": worker, "run_id": "current"}],
    }}
    with patch("group_matrix._config", return_value=config):
        assert run.claim({**raw, "sender": "@bystander:test"}) is None
        assert run.claim(raw) is None
        ledger.accept.assert_not_called()
        assert run.claim(raw)["action"] == "stop"
    ledger.recovery.tools_current.assert_called_with(identity, verification=True)


def test_group_attachment_retains_its_media_when_the_turn_ends():
    agent = "@worker:test"
    source = {"type": "com.agentteams.group_control", "event_id": "$upload", "sender": "@admin:test",
              "content": {"version": 1, "action": "steer", "msgtype": "m.image",
                          "targets": [{"agent_id": agent, "run_id": "active"}], "body": "diagram.png",
                          "url": "mxc://matrix.test/diagram", "info": {"mimetype": "image/png"}}}
    assert group_control_target(source, agent) == {"action": "steer", "run_id": "active",
        "body": "diagram.png", "filename": "diagram.png", "kind": "image",
        "mxc_url": "mxc://matrix.test/diagram", "mimetype": "image/png"}
    promoted = dispatch_input({"input": source, "promoted_for": agent})
    assert promoted["input"]["type"] == "m.room.message"
    assert promoted["input"]["content"]["msgtype"] == "m.image"
    assert promoted["input"]["content"]["url"] == "mxc://matrix.test/diagram"
    source["content"]["url"] = "https://example.test/diagram"
    assert group_control_target(source, agent) is None


def test_recover_receipts_scans_only_indexed_controls():
    ledger = Mock()
    ledger.pending.return_value = []
    group = GroupRun("codex", {"room": "!room:test"}, ledger=ledger)
    state = {"pending": ["earlier", "control"], "group_controls": ["control"]}
    group.recover_receipts({"state": state, "group_control_recovery": True})
    assert ledger.pending.call_args.args[0]["state"]["pending"] == ["control"]
    assert state["pending"] == ["earlier", "control"]


@pytest.mark.parametrize("action", ["steer", "stop"])
def test_restarted_worker_settles_interrupted_claim_without_replaying(action):
    agent, room, run = "@worker:test", "!room:test", "a"*32
    start = {"process_id": "old", "runtime": "codex", "instance_id": "instance"}
    record = {"intent": "control", "room_id": room, "event_id": "$request",
              "execution": {"owner": start, "status": "started"},
              "input": {"type": "com.agentteams.group_control", "sender": "@human:test",
                        "content": {"version": 1, "action": action, "body": "supplement",
                                    "targets": [{"agent_id": agent, "run_id": run}]}}}
    ledger = Mock(runtime="codex")
    ledger.group_control.return_value = {"status": "rejected", "reason": "worker_restarted"}
    with patch("group_matrix._config", return_value={"member": {"matrixUserId": agent}}), \
            patch.object(GroupRun, "_matrix_request", return_value={"user_id": agent}), \
            patch("worker_matrix_raw.require_unencrypted_room"), patch.object(GroupRun, "_send") as send:
        GroupRun.recover_pending(ledger, start, record)
        ledger.group_control.assert_not_called()
        assert GroupRun.recover_pending(ledger, {**start, "process_id": "new"}, record)
        assert [c.args[1] for c in ledger.group_control.call_args_list] == ["finish", "ack"]
        assert send.call_args.args[2]["reason"] == "worker_restarted"
        assert send.call_args.args[2]["status"] == "rejected"


@pytest.mark.parametrize("status,version", [("accepted", True), ("rejected", True), ("accepted", False)])
def test_only_confirmed_task_steer_carries_identity_to_supported_controller(status, version):
    ledger = Mock()
    ledger.group_control.return_value = {"status": status, "acked": True}
    task = {"task_id": "exec-y", "team_id": "team", "spec": "private task content"}
    run = GroupRun("codex", {"room": "!r", "task": task, "task_supplements": version}, ledger=ledger)
    run.settle({"key": "event"}, status)
    fields = {"task_id": "exec-y", "team_id": "team"} if version and status == "accepted" else {}
    ledger.group_control.assert_called_once_with("event", "finish", status=status, reason="", **fields)
