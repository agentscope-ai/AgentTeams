from pathlib import Path
import sys
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))

from runtime_control import group_control_target
from group_matrix import GroupRun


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
