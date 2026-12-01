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
