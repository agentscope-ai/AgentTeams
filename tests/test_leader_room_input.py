import sys
from pathlib import Path
from unittest.mock import Mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))

from leader_room_input import leader_room_input


def test_only_eligible_human_text_can_trigger_default_leader_routing():
    content = {"msgtype": "m.text", "body": "Please update the report"}
    event = {"type": "m.room.message", "sender": "@admin:test", "content": content}
    fetch = Mock(return_value={"eligible": True})
    matrix = Mock()

    assert leader_room_input("!team:test", event, "@lead:test", {"@worker:test"}, matrix, fetch=fetch)
    assert event["content"] == {"msgtype": "m.text", "body": "Please update the report"}
    for extra in (
        {"m.mentions": {"user_ids": ["@worker:test"]}},
        {"m.mentions": {"room": True}},
        {"org.agentteams.progress_only": True},
        {"com.agentteams.control": {}},
        {"body": "/stop"},
        {"m.relates_to": {"rel_type": "m.replace"}},
    ):
        assert not leader_room_input("!team:test", {**event, "content": {**content, **extra}},
                                     "@lead:test", {"@worker:test"}, matrix, fetch=fetch)
    assert not leader_room_input("!team:test", {**event, "sender": "@worker:test"},
                                 "@lead:test", {"@worker:test"}, matrix, fetch=fetch)
    fetch.assert_called_once()
    matrix.assert_not_called()


def test_human_reply_stays_quiet_but_reply_to_agent_can_be_considered():
    event = {"type": "m.room.message", "sender": "@admin:test", "content": {
        "msgtype": "m.text", "body": "Please check the earlier result",
        "m.relates_to": {"m.in_reply_to": {"event_id": "$parent"}},
    }}
    fetch = Mock(return_value={"eligible": True})
    for parent, expected in (("@person:test", False), ("@worker:test", True), ("@lead:test", True)):
        matrix = Mock(return_value={"event_id": "$parent", "sender": parent})
        assert bool(leader_room_input("!task:test", event, "@lead:test", {"@worker:test"},
                                      matrix, fetch=fetch)) == expected
