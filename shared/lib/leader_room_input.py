"""Shared intake policy for a Leader considering an unmentioned Matrix message."""
from urllib.error import HTTPError
from urllib.parse import quote, urlencode

from task_coordination import controller_json


TRIAGE_INSTRUCTIONS = (
    "This is an unmentioned human message in a room you lead. Determine whether the sender expects "
    "team action before calling tools. If it is ordinary conversation, an acknowledgement, or a message "
    "that needs no action from you or your team, return exactly NO_REPLY without using tools or sending "
    "any message. Otherwise handle clear requests yourself when appropriate, or use TeamHarness to "
    "send one separate instruction mentioning the registered Worker who should act, linked to the "
    "original event. In an existing Task, use its context and continue existing work when possible. "
    "Do not repeat a successful delegation as a chat acknowledgement. Ask a short question only "
    "when the sender is clearly asking for action and the request cannot be resolved from context."
)


def leader_room_input(room, event, own, agents, matrix_request, *, fetch=controller_json):
    """Return the Controller decision without modifying the originating event."""
    sender = event.get("sender")
    content = event.get("content") or {}
    body = content.get("body")
    if (event.get("type") != "m.room.message" or content.get("msgtype") != "m.text"
            or not isinstance(sender, str) or not sender.startswith("@") or sender == own or sender in agents
            or not isinstance(body, str) or not body.strip() or body.lstrip().startswith("/")
            or "redacted_because" in (event.get("unsigned") or {})
            or {"org.agentteams.coordination", "org.agentteams.progress_only", "com.agentteams.control",
                "com.agentteams.answer", "m.teamharness.trigger", "m.new_content"}.intersection(content)):
        return None

    mentions = content.get("m.mentions", {})
    relation = content.get("m.relates_to", {})
    if (not isinstance(mentions, dict) or mentions.get("user_ids") or mentions.get("room")
            or not isinstance(relation, dict) or relation.get("rel_type") == "m.replace"):
        return None

    try:
        context = fetch("runtime/leader-room-input?" + urlencode({"roomId": room, "sender": sender}))
        if context.get("eligible") is not True:
            return None
        if "m.in_reply_to" in relation:
            reply = relation["m.in_reply_to"]
            parent = reply.get("event_id") if isinstance(reply, dict) else None
            if not isinstance(parent, str) or not parent.startswith("$"):
                return None
            original = matrix_request(
                "GET", f"/_matrix/client/v3/rooms/{quote(room, safe='')}/event/{quote(parent, safe='')}",
                timeout=5,
            )
            target = original.get("sender")
            if original.get("event_id") != parent or (target != own and target not in agents):
                return None
        return context
    except HTTPError as error:
        if error.code in {403, 404}:
            return None
        raise
