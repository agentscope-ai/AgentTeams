"""Matrix delivery and durable admission for a single native turn."""

import hashlib
import json
import logging
import os
from pathlib import Path
from threading import Lock
import time
from urllib.error import HTTPError
from urllib.parse import quote, urlencode
from urllib.request import Request, urlopen
import uuid

from runtime_control import GROUP_CONTROL_ACK, GROUP_CONTROL_EVENT, group_control_allowed, group_control_target, task_control_users
from task_recovery import enabled
from worker_matrix_state import WorkerMatrix, matrix_event_key

logger = logging.getLogger(__name__)
_errors = (OSError, ValueError, KeyError, TypeError)


def _queueable(target, saved):
    return target["action"] == "steer" and (not saved or
        (saved.get("status") == "rejected" and not saved.get("acked")
         and saved.get("reason") == "run_ending"))


def _config():
    import yaml
    return yaml.safe_load(Path(os.environ["TEAMHARNESS_RUNTIME_CONFIG"]).read_text())


class GroupRun:
    def __init__(self, runtime, scope, *, request=None, ledger=None):
        self.scope = scope
        self.ledger = ledger if ledger is not None else WorkerMatrix(runtime)
        self.request = request if request is not None else self._matrix_request
        self.room_path = "/_matrix/client/v3/rooms/" + quote(scope["room"], safe="")
        self.results = {}
        self.result_lock = Lock()
        self.next_poll = 0.0

    @staticmethod
    def _matrix_request(method, path, body=None):
        config = _config()
        matrix = config.get("matrix") or {}
        transport = matrix.get("transport") or {}
        binding = (config.get("credentials") or {}).get("matrixTokenEnv") or "AGENTTEAMS_WORKER_MATRIX_TOKEN"
        token = os.getenv(binding) or matrix.get("accessToken")
        if not token or not transport.get("homeserver"):
            raise ValueError("Worker Matrix credentials unavailable")
        request = Request(transport["homeserver"].rstrip("/") + path,
            data=None if body is None else json.dumps(body, ensure_ascii=False).encode(),
            method=method, headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        with urlopen(request, timeout=5) as response:
            return json.load(response)

    @classmethod
    def start(cls, runtime, room, sender, message_run, *, request=None, task=None, steer_media=False):
        if not enabled() or not room or not message_run:
            return None
        try:
            config = _config()
            team = config.get("team") or {}
            own = (config.get("member") or {}).get("matrixUserId")
            if not own:
                return None
            run = cls(runtime, {"room": room, "sender": sender, "message_run": message_run,
                               "agent": own, "run_id": uuid.uuid4().hex, "task": task,
                               "steer_media": steer_media}, request=request)
            snapshot = run.ledger.load()
            if snapshot.get("group_control_version") != 1:
                return None
            if snapshot.get("group_control_recovery"):
                run.scope["recover_controls"] = True
            if snapshot.get("task_supplements"):
                run.scope["task_supplements"] = True
            if run.request("GET", "/_matrix/client/v3/account/whoami").get("user_id") != own:
                return None
            try:
                run.request("GET", run.room_path + "/state/m.room.encryption/")
            except HTTPError as error:
                if error.code != 404 or json.load(error).get("errcode") != "M_NOT_FOUND":
                    return None
            else:
                return None
            joined = run.request("GET", run.room_path + "/joined_members").get("joined", {})
            if own not in joined:
                return None
            users = task_control_users(config) if task else {sender, (team.get("admin") or {}).get("matrixUserId")}
            run.scope["controllers"] = sorted(user for user in users if run.authorized(config, user, joined))
            if task and not run.current_task():
                return None
            if not run.scope["controllers"]:
                return None
            run.recover_receipts(snapshot)
            run.scope["cursor"] = run.request("GET", "/_matrix/client/v3/sync?" + urlencode({
                "timeout": 0, "filter": json.dumps({"room": {"rooms": [room], "timeline": {"limit": 0}}}),
            }))["next_batch"]
            if run.scope.get("recover_controls"):
                run.ledger.group_run(run.scope["run_id"], "start", room_id=room, controllers=run.scope["controllers"])
            run.status("running")
            return run
        except _errors:
            logger.debug("Group execution capability unavailable", exc_info=True)
            return None

    def authorized(self, config, sender, joined):
        if self.scope.get("task"):
            return (self.scope["task"]["team_id"] == (config.get("team") or {}).get("name")
                    and sender in joined and sender != self.scope["agent"] and sender in task_control_users(config))
        return group_control_allowed(config, self.scope["sender"], sender, joined)

    def current_task(self):
        task = self.ledger.recovery.tools_current(self.scope["task"], verification=True)
        return task.get("room_id") == self.scope["room"] and task.get("status") == "in_progress"

    def _send(self, kind, transaction, content):
        txn = hashlib.sha256(transaction.encode()).hexdigest()
        event = self.request("PUT", f"{self.room_path}/send/{kind}/{txn}", content).get("event_id", "")
        if not event.startswith("$"):
            raise ValueError("Matrix did not return a group control event ID")

    def status(self, status):
        self._send("m.room.message", f"group:{self.scope['run_id']}:{status}", {
            "msgtype": "m.notice", "body": status, "org.agentteams.progress_only": True,
            "com.agentteams.execution": {
                "run_id": self.scope["run_id"], "message_run_id": self.scope["message_run"], "status": status,
                "capabilities": ["group_steer", "group_stop"] + (["group_steer_media"] if self.scope.get("steer_media") else []),
                "controllers": self.scope["controllers"],
            },
        })

    def _ack(self, control, saved):
        if self.scope.get("recover_controls") and _queueable(control, saved):
            return False  # The persistent inbox will queue it after run closure.
        if not saved.get("acked") and saved.get("status") in {"accepted", "stopped", "rejected"}:
            self._send(GROUP_CONTROL_ACK, f"group-ack:{control['key']}", {
                "version": 1, "request_event_id": control["event_id"], "run_id": control["run_id"],
                "status": saved["status"], "reason": saved.get("reason", ""),
            })
            self.ledger.group_control(control["key"], "ack")
            return True
        return False

    def recover_receipts(self, snapshot):
        try:
            if snapshot.get("group_control_recovery"):
                state = snapshot["state"]
                snapshot = {**snapshot, "state": {**state, "pending": state.get("group_controls", [])}}
            for record in self.ledger.pending(snapshot):
                saved = record.get("execution") or {}
                source = record["input"]
                if record["room_id"] != self.scope["room"] or source["type"] != GROUP_CONTROL_EVENT or not saved:
                    continue
                target = group_control_target({**source, "event_id": record["event_id"]}, self.scope["agent"])
                if target:
                    self._ack({**target, "key": matrix_event_key(record["room_id"], record["event_id"]),
                               "event_id": record["event_id"]}, saved)
        except _errors:
            logger.debug("Group control receipt recovery deferred", exc_info=True)

    @classmethod
    def recover_pending(cls, ledger, start, record, *, direct=False):
        source, saved = record["input"], record.get("execution") or {}
        interrupted = saved.get("status") == "started"
        if record["intent"] != "control" or (direct and record.get("native_commit")):
            return
        if interrupted and (direct or not saved.get("owner") or saved["owner"] == start):
            return
        if not direct and source["type"] != GROUP_CONTROL_EVENT:
            return
        try:
            from worker_matrix_raw import require_unencrypted_room

            config = _config()
            agent = (config.get("member") or {}).get("matrixUserId")
            if direct:
                target = source["content"].get("com.agentteams.control") or {}
                if (source["type"] != "m.room.message" or target.get("action") != "steer" or target.get("agent_id") != agent
                        or not str(target.get("run_id", "")).startswith("$")):
                    return
            else:
                target = group_control_target({**source, "event_id": record["event_id"]}, agent)
            if not target:
                return
            room = record["room_id"]
            key = matrix_event_key(room, record["event_id"])
            if saved.get("acked"):
                ledger.group_control(key, "ack")  # Retry index cleanup without sending another receipt.
                return True
            queue = _queueable(target, saved)
            if not saved or queue:
                known = ledger.group_run(target["run_id"])
                if (not known or known["room_id"] != room or source["sender"] not in known["controllers"]
                        or (not known["ended"] and known["owner"] == start)):
                    return
            group = cls(ledger.runtime, {"room": room, "recover_controls": True}, ledger=ledger)
            if group.request("GET", "/_matrix/client/v3/account/whoami").get("user_id") != agent:
                return
            require_unencrypted_room(group, room)
            if not saved or queue:
                joined = group.request("GET", group.room_path + "/joined_members").get("joined", {})
                if agent not in joined or source["sender"] not in joined:
                    return
                action = "queue_ended" if queue else "reject_ended"
                saved = ledger.group_control(key, action, run_id=target["run_id"])
            if interrupted:
                # No durable outcome survived. Never replay a possibly applied
                # action against a replacement turn.
                saved = ledger.group_control(key, "finish", status="rejected", reason="worker_restarted")
            if saved.get("status") == "queued":
                return True
            return group._ack({**target, "key": key, "event_id": record["event_id"]}, saved)
        except _errors:
            logger.debug("Pending group control settlement deferred", exc_info=True)

    def settle(self, control, status, reason=""):
        with self.result_lock:
            self.results[control["key"]] = (control, status, reason)
        self.flush()

    def flush(self):
        with self.result_lock:
            for key, (control, status, reason) in list(self.results.items()):
                try:
                    task = self.scope.get("task")
                    fields = {}
                    if task and status == "accepted" and self.scope.get("task_supplements"):
                        fields = {"task_id": task["task_id"], "team_id": task["team_id"]}
                    saved = self.ledger.group_control(key, "finish", status=status, reason=reason, **fields)
                    self._ack(control, saved)
                    self.results.pop(key, None)
                except _errors:
                    logger.warning("Group control receipt delivery deferred")

    def claim(self, raw):
        target = group_control_target(raw, self.scope["agent"])
        if not target or target["run_id"] != self.scope["run_id"]:
            return None
        if target.get("mxc_url") and not self.scope.get("steer_media"):
            return None
        source = {name: raw[name] for name in ("sender", "type", "content")}
        source["origin_server_ts"] = raw.get("origin_server_ts", 0)
        room = self.scope["room"]
        key = matrix_event_key(room, raw["event_id"])
        joined = self.request("GET", self.room_path + "/joined_members").get("joined", {})
        config = _config()
        if (self.scope["agent"] not in joined
                or self.scope["agent"] != (config.get("member") or {}).get("matrixUserId")
                or raw["sender"] not in self.scope.get("controllers", ())
                or not self.authorized(config, raw["sender"], joined)
                or self.scope.get("task") and not self.current_task()):
            return None
        if self.ledger.input(key) is None:
            self.ledger.accept(room, raw["event_id"], source, "control")
        control = {**target, "key": key, "event_id": raw["event_id"], "sender": raw["sender"]}
        result = self.ledger.group_control(key, "claim")
        if not result["apply"]:
            self._ack(control, result)
            return None
        return control

    def poll(self, *, force=False):
        """Read the room in Matrix order from the pre-announcement sync position."""
        now = time.monotonic()
        if not force and now < self.next_poll:
            return []
        self.next_poll = now + 0.5
        self.flush()
        controls = []
        try:
            query = urlencode({"from": self.scope["cursor"], "dir": "f", "limit": 20,
                               "filter": json.dumps({"types": [GROUP_CONTROL_EVENT]})})
            page = self.request("GET", self.room_path + "/messages?" + query)
            for event in page["chunk"]:
                if control := self.claim(event):
                    controls.append(control)
            if page.get("end"):
                self.scope["cursor"] = page["end"]
        except _errors:
            logger.debug("Group control poll deferred", exc_info=True)
        return controls

    def close(self, status):
        self.flush()
        if self.scope.get("recover_controls"):
            try:
                self.ledger.group_run(self.scope["run_id"], "end")
            except _errors:
                logger.warning("Durable group run closure failed", exc_info=True)
        try:
            self.status(status)
        except _errors:
            logger.warning("Group execution status delivery failed")
        if not self.scope.get("recover_controls"):
            for control in self.poll(force=True):
                self.settle(control, "rejected", "run_ended")
