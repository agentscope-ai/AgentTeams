"""Publish saved replies through the synchronous, unencrypted MatrixClient."""
import asyncio
import hashlib
import json
import logging
from urllib.error import HTTPError
from urllib.parse import quote, urlencode

from task_recovery import RecoveryConflict, RecoveryUnavailable
from worker_matrix_delivery import publish_saved

log = logging.getLogger(__name__)


class UnsupportedMatrixEncryption(RecoveryConflict):
    """The server confirmed this raw transport cannot decode the room."""


def intake_quarantine_entry(room, event, reason):
    """Fingerprint input without retaining message content in the quarantine marker."""
    event_id = event.get("event_id")
    if (not isinstance(event_id, str) or not event_id.startswith("$") or len(event_id) < 2
            or not isinstance(room, str) or not room.startswith("!") or len(room) < 2):
        raise RecoveryConflict("Cannot identify unsupported Matrix input")
    source = {k: event.get(k) for k in ("sender", "type", "content", "origin_server_ts")}
    digest = hashlib.sha256(json.dumps(source, ensure_ascii=False, sort_keys=True,
        separators=(",", ":")).encode()).hexdigest()
    return {"room_id": room, "event_id": event_id, "reason": reason, "digest": digest}


def require_unencrypted_room(client, room_id):
    """Raw clients may act only when the homeserver confirms encryption state is absent."""
    path = "/_matrix/client/v3/rooms/" + quote(room_id, safe="") + "/state/m.room.encryption/"
    try:
        client.request("GET", path, None)
    except HTTPError as error:
        if error.code == 404 and json.load(error).get("errcode") == "M_NOT_FOUND":
            return
        raise
    raise UnsupportedMatrixEncryption("Raw Matrix transport cannot handle an encrypted room")


def raw_room_history(client, matrix, account, room, source, admit):
    """Read earlier authorized room messages for a new native session without dispatching them."""
    from worker_matrix_state import matrix_event_key

    path = "/_matrix/client/v3/rooms/" + quote(room, safe="") + "/context/" + quote(source, safe="") + "?limit=20"
    page = client.request("GET", path)
    anchor = page.get("event") or {}
    if anchor.get("event_id") != source or anchor.get("room_id", room) != room or not isinstance(page.get("events_before"), list):
        raise RecoveryConflict("Cannot establish Matrix room context at the source event")
    history = []
    for event in reversed(page["events_before"]):
        content = event.get("content") or {}
        event_id, sender, text = event.get("event_id"), event.get("sender"), content.get("body")
        if (not event_id or not sender or event.get("room_id", room) != room or event.get("type") != "m.room.message"
                or (event.get("unsigned") or {}).get("redacted_because") or content.get("msgtype") != "m.text"
                or not isinstance(text, str)):
            continue
        parent = (content.get("m.relates_to") or {}).get("m.in_reply_to", {}).get("event_id") if sender == account else event_id
        prior = matrix.input(matrix_event_key(room, parent)) if parent else None
        if not prior or prior.get("intent") != "message" or prior.get("room_id") != room or prior.get("event_id") != parent:
            continue
        prior_input = prior.get("input") or {}
        prior_content = prior_input.get("content")
        # Compacted history has only durable receipt evidence, not the
        # original source required to re-evaluate admission for this session.
        if (prior.get("content_digest") or not isinstance(prior_content, dict)
                or not isinstance(prior_content.get("body"), str)):
            continue
        if sender == account:
            cp = (prior.get("execution") or {}).get("checkpoint") or {}
            if (cp.get("delivery") != "delivered" or cp.get("reply_event") != event_id
                    or (cp.get("result") or {}).get("sha256") != hashlib.sha256(text.encode()).hexdigest()):
                continue
        elif prior_input.get("sender") != sender or prior_content != content:
            continue
        if admit(room, {**prior_input, "event_id": parent, "room_id": room}):
            history.append({"sender": sender, "event_id": event_id, "text": text})
    return history


def publish_raw_saved(client, room_id, text, checkpoint, expected_sender, bind, *, content=None, legacy_transaction_id=None):
    """bind(next_checkpoint) must confirm the device write on the active execution."""
    room = "/_matrix/client/v3/rooms/" + quote(room_id, safe="")

    async def whoami():
        response = client.request("GET", "/_matrix/client/v3/account/whoami", None)
        if response.get("user_id") != expected_sender:
            raise RecoveryConflict("Matrix credential belongs to another user")
        return response["user_id"], response.get("device_id")

    async def persist(cp):
        bind(cp)

    async def find(txn, body, sender):
        token = None
        seen = set()
        legacy = {txn}
        if legacy_transaction_id:
            legacy.add(legacy_transaction_id(txn))
        while token not in seen:
            seen.add(token)
            query = {"dir": "b", "limit": 100, "filter": json.dumps({"senders": [sender]})}
            if token:
                query["from"] = token
            page = client.request("GET", room + "/messages?" + urlencode(query), None)
            if not isinstance(page.get("chunk"), list):
                raise RecoveryUnavailable("Matrix reply history is unreadable")
            for event in page["chunk"]:
                if (event.get("room_id", room_id) != room_id or event.get("sender") != sender
                        or event.get("type") != "m.room.message"):
                    continue
                data = event.get("content") or {}
                if data.get("msgtype") != "m.text" or data.get("body") != body:
                    continue
                marker = data.get("org.agentteams.reply_txn")
                if marker == txn or (not checkpoint.get("reply_attempt") and marker is None
                        and (event.get("unsigned") or {}).get("transaction_id") in legacy):
                    return event.get("event_id")
            token = page.get("end")
            if not token:
                break
        return None

    async def send(txn):
        require_unencrypted_room(client, room_id)
        data = {**(content or {}), "msgtype": "m.text", "body": text, "org.agentteams.reply_txn": txn}
        return client.send_content(room_id, data, txn)

    return asyncio.run(publish_saved(checkpoint, text, whoami, persist, find, send))


class RawWorkerSync:
    """Commit unencrypted native sync and history pages before dispatching shared work."""

    def __init__(self, matrix, client, sender, classify, observe_rooms, *, event_types=("m.room.message",),
                 observe_live=None, leader_intake=None):
        self.matrix = matrix
        self.event_types = event_types
        self.client = client
        self.sender = sender
        self.classify = classify
        self.observe_rooms = observe_rooms
        self.observe_live = observe_live
        self.leader_intake = leader_intake
        self.ready = False
        self.checked_rooms = set()
        self.encrypted_rooms = set()

    def require_room(self, room):
        """Share a room policy lookup for this sync, its history pages and pending inputs."""
        if room in self.encrypted_rooms:
            raise UnsupportedMatrixEncryption("Raw Matrix transport cannot handle an encrypted room")
        if room not in self.checked_rooms:
            try:
                require_unencrypted_room(self.client, room)
            except UnsupportedMatrixEncryption:
                self.encrypted_rooms.add(room)
                raise
            self.checked_rooms.add(room)

    def inputs(self, room, events, until=None, *, quarantine=None):
        from leader_room_input import is_automatic_delegation_return
        from runtime_control import GROUP_CONTROL_EVENT
        from worker_matrix_state import matrix_event_key

        inputs = []
        for event in events:
            if event.get("room_id", room) != room:
                raise RecoveryConflict("Matrix returned an event for a different room")
            kind = event.get("type")
            if kind == "m.room.encrypted":
                if quarantine is None:
                    raise UnsupportedMatrixEncryption("Raw Matrix consumer cannot decode encrypted input")
                quarantine.append(intake_quarantine_entry(room, event, "unsupported_encrypted_event"))
                continue
            if (kind != GROUP_CONTROL_EVENT and kind not in self.event_types) or not event.get("event_id"):
                continue
            event_id, content = event["event_id"], event.get("content")
            if not isinstance(content, dict) or not isinstance(event.get("sender"), str) or not event["sender"].startswith("@"):
                if quarantine is None:
                    raise RecoveryConflict("Malformed Matrix input")
                quarantine.append(intake_quarantine_entry(room, event, "malformed_message"))
                continue
            if (kind == "m.room.message" and content.get("org.agentteams.progress_only") is True
                    and not {"org.agentteams.coordination", "com.agentteams.control",
                             "com.agentteams.answer", "m.new_content"}.intersection(content)):
                if event_id == until:
                    break
                continue
            try:
                self.require_room(room)
            except UnsupportedMatrixEncryption:
                if quarantine is None:
                    raise
                quarantine.append(intake_quarantine_entry(room, event, "unsupported_encrypted_event"))
                continue
            if kind == GROUP_CONTROL_EVENT:
                item = self.matrix.prepare_group_input(room, self.sender, event)
                if item:
                    inputs.append(item)
                if event_id == until:
                    break
                continue
            previous = self.matrix.input(matrix_event_key(room, event_id))
            if not previous and is_automatic_delegation_return(room, event, self.sender):
                if event_id == until:
                    break
                continue
            decision = (previous["intent"], None) if previous else self.classify(room, event)
            if decision:
                leader_intake = len(decision) == 3 and decision[2] is True
            else:
                leader_intake = bool(self.leader_intake and self.leader_intake(room, event))
                if leader_intake:
                    decision = "message", None
            if decision:
                intent, task_id = decision[:2]
                source = {k: event[k] for k in ("sender", "type", "content")}
                source["origin_server_ts"] = event.get("origin_server_ts", 0)
                options = {"leader_intake": True} if leader_intake else {}
                inputs.append(self.matrix.prepare_input(room, event_id, source, intent, task_id=task_id, **options))
            if event_id == until:
                break
        return inputs

    def poll(self, timeout_ms=1000):
        from worker_matrix_history import backfill_round

        self.checked_rooms.clear()
        self.encrypted_rooms.clear()
        snapshot = self.matrix.load()
        account = self.client.request("GET", "/_matrix/client/v3/account/whoami")
        if account.get("user_id") != self.sender or not account.get("device_id"):
            raise RecoveryConflict("Raw Matrix consumer requires the Worker's account and device")
        consumer = self.matrix.consumer(snapshot, account=self.sender, device=account["device_id"], format="matrix-raw/sync-v3")
        if not self.ready and consumer["token"]:
            # Invites ignored by an older consumer are absent from incremental
            # sync. Discover them without replacing the durable device cursor
            # or dispatching the discovery response's historical timeline.
            discovery = self.client.request("GET", "/_matrix/client/v3/sync?" + urlencode({
                "timeout": 0, "filter": json.dumps({"room": {"timeline": {"limit": 0}}})}))
            self.observe_rooms({"rooms": {"invite": discovery.get("rooms", {}).get("invite", {})}})
        query = {"timeout": timeout_ms if self.ready else 0}
        if consumer["token"]:
            query["since"] = consumer["token"]
        if not self.ready:
            query["full_state"] = "true"
        payload = self.client.request("GET", "/_matrix/client/v3/sync?" + urlencode(query),
                                      timeout=max(10, timeout_ms // 1000 + 10))
        rooms = self.observe_rooms(payload)
        timelines = []
        quarantine = [] if snapshot.get("intake_quarantine") == 1 else None
        for room, joined in payload.get("rooms", {}).get("join", {}).items():
            if room in rooms:
                timeline = joined.get("timeline", {})
                before = len(quarantine or ())
                inputs = self.inputs(room, timeline.get("events", []), quarantine=quarantine)
                if not inputs and len(quarantine or ()) > before:
                    continue  # Preserve existing coverage; unsupported rows are never history anchors.
                timelines.append({"room_id": room, "inputs": inputs,
                    "limited": timeline.get("limited", False), "prev_batch": timeline.get("prev_batch")})
        if quarantine:
            accepted = {(item["room_id"], item["event_id"]) for timeline in timelines for item in timeline["inputs"]}
            evidence = {}
            for row in quarantine:
                key = row["room_id"], row["event_id"]
                if key not in accepted:
                    evidence.setdefault(key, row)
            quarantine = list(evidence.values())
        snapshot = self.matrix.sync(snapshot, consumer, payload["next_batch"], timelines,
                                    **({"quarantine": quarantine} if quarantine else {}))
        for record in quarantine or ():
            log.warning("Matrix input quarantined in %s: %s", record["room_id"], record["reason"])
        if self.observe_live is not None:
            self.observe_live(consumer["token"], payload)

        async def fetch(room, token, limit):
            if room not in rooms:
                raise RecoveryConflict("Cannot recover history outside current room membership")
            query = urlencode({"dir": "b", "from": token, "limit": limit})
            page = await asyncio.to_thread(self.client.request, "GET",
                "/_matrix/client/v3/rooms/" + quote(room, safe="") + "/messages?" + query, timeout=8)
            if page.get("start") != token or not isinstance(page.get("chunk"), list):
                raise RecoveryConflict("Matrix history response has the wrong boundary")
            return page["chunk"], page.get("end")

        async def prepare(room, events, until):
            return self.inputs(room, events, until)

        if any(room.get("gaps") for room in snapshot["state"]["rooms"].values()):
            failures = asyncio.run(backfill_round(self.matrix, fetch, prepare))
            snapshot = self.matrix.load()
        else:
            failures = {}
        self.ready = True
        return snapshot, failures
