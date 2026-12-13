"""Shared intake policy for a Leader considering an unmentioned Matrix message."""
import os
import re
from urllib.error import HTTPError
from urllib.parse import quote, urlencode

from task_coordination import controller_json


TRIAGE_INSTRUCTIONS = (
    "You are the team Leader responding to an unmentioned human message in this room. "
    "Reply briefly to greetings to the room, check-ins, and messages clearly waiting for an answer, "
    "including complaints that nobody has responded (for example, 怎么没人理我). "
    "Use no tools for a simple acknowledgement. For a closing remark, standalone thanks that end "
    "an exchange, unrelated chatter between humans, or a bare test label, use no tools and return exactly NO_REPLY. "
    "Answer questions directly. For authorized work, reuse the matching Task or call task create "
    "before execution, even if the human only confirms your proposal. In a Task room continue that Task. "
    "Never assign work by chat message. If registration fails, report the blocker without claiming dispatch. "
    "For an answer, acknowledgement, or confirmation of completed work, put PUBLIC_REPLY on its own first line, then put "
    "only the answer on the following lines. This first line is a private delivery marker and is removed before sending. "
    "Ask for clarification only when the message clearly requests team action and you cannot resolve it from context."
)


def managed_leader_room_input(room, event, own):
    # Use the mounted native identity only for admission.
    if os.getenv("AGENTTEAMS_AGENT_ROLE") not in {"leader", "team_leader"}:
        return None
    from group_matrix import GroupRun, _config

    team = _config().get("team") or {}
    agents = {member["matrixUserId"] for member in team.get("members") or []
              if member.get("role") != "human" and member.get("matrixUserId")}
    return leader_room_input(room, event, own, agents, lambda method, path, **_: GroupRun._matrix_request(method, path))


def is_automatic_delegation_return(room, event, own, *, request=None):
    content = event.get("content") or {}
    mentions, relation, body = (content.get(key) for key in ("m.mentions", "m.relates_to", "body"))
    if (os.getenv("AGENTTEAMS_AGENT_ROLE") not in {"leader", "team_leader"}
            or content.get("com.agentteams.auto_source_mention") is not True
            or not isinstance(mentions, dict) or mentions.get("user_ids") != [own]
            or not isinstance(relation, dict) or not isinstance(body, str)
            or own.split(":", 1)[0] in body):
        return False
    sender = event.get("sender")
    if not sender or sender == own:
        return False
    reply = relation.get("m.in_reply_to")
    source = reply.get("event_id") if isinstance(reply, dict) else None
    if not isinstance(source, str) or not source.startswith("$"):
        return False
    if request is None:
        from group_matrix import GroupRun
        request = GroupRun._matrix_request
    try:
        parent = request("GET", f"/_matrix/client/v3/rooms/{quote(room, safe='')}/event/{quote(source, safe='')}")
    except HTTPError as error:
        if error.code in {403, 404}:
            return False
        raise
    original = parent.get("content") or {}
    targets = original.get("m.mentions")
    users = targets.get("user_ids") if isinstance(targets, dict) else None
    return (parent.get("event_id") == source and parent.get("sender") == own
            and original.get("com.agentteams.leader_delegation") is True
            and isinstance(users, list) and sender in users)


def is_leader_intake(record):
    return (record.get("work") or {}).get("leader_intake") is True


def quiet_leader_result(text):
    lines = text.strip().splitlines()
    return not lines or re.fullmatch(r"NO[ _-]*REPLY[.!。]?", lines[-1].strip(), re.IGNORECASE) is not None


def leader_result(text, *, allow_unmarked=False):
    text = text.strip()
    if quiet_leader_result(text):
        return "NO_REPLY"
    header, _, answer = text.partition("\n")
    if header.strip() == "PUBLIC_REPLY":
        return answer.strip() or "NO_REPLY"
    return text if allow_unmarked else "NO_REPLY"


def triage_prompt(room, event, text):
    return (f"{TRIAGE_INSTRUCTIONS} Current Matrix room {room}, source event {event}.\n\n{text}")


def leader_room_input(room, event, own, agents, matrix_request, *, fetch=controller_json):
    """Return the Controller decision without modifying the originating event."""
    sender = event.get("sender")
    content = event.get("content") or {}
    body = content.get("body")
    if (event.get("type") != "m.room.message" or content.get("msgtype") != "m.text"
            or not isinstance(sender, str) or not sender.startswith("@") or sender == own or sender in agents
            or not isinstance(body, str) or not body.strip() or body.lstrip().startswith("/")
            or quiet_leader_result(body)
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
