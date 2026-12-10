import json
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


def test_delegation_links_to_the_human_event_only_in_its_own_room(monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[1] / "plugins/teamharness"))
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "team_leader")
    monkeypatch.setenv("AGENTTEAMS_WORKER_ROLE", "team_leader")
    from mcp.server import call_tool

    arguments = {"target": "room:!team:test", "message": "@worker:test Please check the report", "dryRun": True}
    same_room = call_tool("message", arguments, room_reply=("!team:test", "$request"))
    content = json.loads(same_room["content"][0]["text"])["content"]
    assert content["m.mentions"] == {"user_ids": ["@worker:test"]}
    assert content["m.relates_to"] == {"m.in_reply_to": {"event_id": "$request"}}

    for target, message in (("room:!task:test", arguments["message"]), (arguments["target"], "Plain update")):
        result = call_tool("message", {**arguments, "target": target, "message": message},
                           room_reply=("!team:test", "$request"))
        assert "m.relates_to" not in json.loads(result["content"][0]["text"])["content"]
