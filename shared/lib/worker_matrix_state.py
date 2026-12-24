"""Shared Controller-backed Matrix input persistence; no native session format.

Adapters persist decoded accepted inputs before advancing their native cursor.
This ledger records pending work, not proof of inference or Task completion.
"""
import hashlib
import json
import logging
import os
from pathlib import Path
import sqlite3
import subprocess
import tempfile
import time
import urllib.error
from urllib.parse import quote, urlencode

import task_recovery
from runtime_control import GROUP_CONTROL_EVENT
import worker_activity
from task_recovery import MatrixBatchTooLarge, Recovery, RecoveryConflict, RecoveryUnavailable

log = logging.getLogger(__name__)


logger = logging.getLogger(__name__)


def matrix_event_key(room_id, event_id):
    return hashlib.sha256(json.dumps([room_id, event_id], ensure_ascii=False,
                                     separators=(",", ":")).encode()).hexdigest()


def dispatch_input(record):
    """Render a promoted control as ordinary input without changing its Matrix identity."""
    if not record or not record.get("promoted_for"):
        return record
    source = record["input"]
    content = dict(source["content"])
    if source["type"] == GROUP_CONTROL_EVENT:
        message = {"msgtype": "m.text", "body": content["body"],
                   "m.mentions": {"user_ids": [record["promoted_for"]]}}
        if content.get("msgtype") in {"m.image", "m.file"}:
            message.update({key: content[key] for key in ("msgtype", "url", "info", "filename") if key in content})
        content = message
    else:
        content.pop("com.agentteams.control", None)
    return {**record, "input": {**source, "type": "m.room.message", "content": content}}


def display_only_progress(event):
    """Skip presentation events, never controls, coordination, answers or edits."""
    content = event.get("content")
    return (event.get("type") == "m.room.message" and isinstance(content, dict)
            and content.get("org.agentteams.progress_only") is True
            and not {"org.agentteams.coordination", "com.agentteams.control",
                     "com.agentteams.answer", "m.new_content"}.intersection(content))


class WorkerMatrix:
    def __init__(self, runtime, *, recovery=None, device_delivery=False):
        self.batch_enabled = False
        self.runtime = runtime
        self.recovery = recovery or Recovery(device_delivery=device_delivery)

    def load(self):
        snapshot = self.recovery.request("GET", "runtime/matrix")
        self.batch_enabled = snapshot.get("input_batch") is True
        return snapshot

    def start(self):
        snapshot = self.load()
        if snapshot["runtime"] != self.runtime:
            raise RecoveryConflict("Actual Worker Harness differs from this native adapter")
        body = {"action": "start", "instance_id": snapshot["instance_id"], "process_id": self.recovery.process}
        active = (snapshot.get("state") or {}).get("active_start") or {}
        # Polling and tool hooks share this state; an unchanged start needs no write.
        if snapshot["etag"] and active == {"instance_id": snapshot["instance_id"],
                                           "process_id": self.recovery.process, "runtime": self.runtime}:
            return snapshot
        if snapshot["etag"]:
            saved = self.recovery.request("POST", "runtime/matrix", body, snapshot["etag"])
        else:
            saved = self.recovery.request("POST", "runtime/matrix", body, create=True)
        return {**snapshot, **saved}

    def ingest(self, snapshot, consumer, inputs, rooms=None, *, quarantine=None):
        start = snapshot["state"]["active_start"]
        if (start["process_id"] != self.recovery.process or start["runtime"] != self.runtime
                or (consumer is not None and consumer["runtime"] != self.runtime)):
            raise RecoveryConflict("Matrix input snapshot is not owned by this native start")
        saved = self.recovery.request("POST", "runtime/matrix", {
            "action": "ingest", "instance_id": start["instance_id"], "process_id": self.recovery.process,
            "consumer": consumer, "inputs": inputs, "rooms": rooms or {},
            **({"quarantine": quarantine} if quarantine else {}),
        }, snapshot["etag"])
        self.acknowledge_inbox(saved["state"], inputs, account=(consumer or {}).get("account"))
        return {**snapshot, **saved}

    def acknowledge_inbox(self, state, inputs, *, account=None):
        """Publish read receipts for accepted messages in the durable inbox."""
        runtime_config = os.getenv("TEAMHARNESS_RUNTIME_CONFIG")
        if not runtime_config:
            return
        from agentteams_receipts import Receipts
        from group_matrix import GroupRun, _config
        from yaml import YAMLError

        try:
            own = (_config().get("member") or {}).get("matrixUserId")
            if not own or (account and account != own):
                return
            workspace = os.getenv("AGENTTEAMS_WORKER_HOME") or Path(runtime_config).parent.parent
            outbox = Receipts(workspace)
            pending = set(state["pending"])
            for item in inputs:
                source = item.get("input") or {}
                content = source.get("content") or {}
                relation = content.get("m.relates_to")
                if (item.get("intent") != "message" or source.get("type") != "m.room.message"
                        or source.get("sender") == own or "com.agentteams.control" in content
                        or "com.agentteams.answer" in content or "org.agentteams.coordination" in content
                        or content.get("org.agentteams.progress_only")
                        or (isinstance(relation, dict) and relation.get("rel_type") == "m.replace")):
                    continue
                room, event_id = item["room_id"], item["event_id"]
                if matrix_event_key(room, event_id) in pending:
                    outbox.enqueue(room, event_id, "read")
            outbox.flush_inbox(GroupRun._matrix_request)
        except (OSError, ValueError, KeyError, TypeError, sqlite3.Error, YAMLError) as error:
            logger.warning("Worker inbox receipt deferred: %s", type(error).__name__)

    def accept(self, room, event_id, source, intent, *, task_id=None, leader_intake=False):
        """Retain one policy-accepted input; the caller serializes native admission.

        Source is the decoded Matrix event, never the rendered model prompt.
        Per-event callbacks have no sync-batch cursor to commit.
        """
        snapshot = self.start()
        item = self.prepare_input(room, event_id, source, intent, task_id=task_id, **({"leader_intake": True} if leader_intake else {}))
        self.ingest(snapshot, None, [item])
        return matrix_event_key(room, event_id)

    def prepare_input(self, room, event_id, source, intent, *, task_id=None, leader_intake=False, cached=None):
        """Prepare one accepted input for an atomic batch or history-page commit."""
        from runtime_hitl import consume_attention
        decision = consume_attention(room, event_id, source)
        if decision is not None:
            # The durable Task becomes recoverable after a valid decision.
            # Do not start independent Matrix work for the same answer.
            intent = "context"
        key = matrix_event_key(room, event_id)
        previous = cached[key] if cached is not None and key in cached else self.input(key)
        input_ = {"room_id": room, "event_id": event_id, "intent": intent, "input": source}
        if previous:
            # Reassignment/mention policy changes cannot reclassify an input
            # already accepted. The server still compares immutable bytes.
            # Early Hermes control records omitted the server timestamp. On
            # replay retain those exact bytes only when every other field agrees.
            if (previous["intent"] == "control" and source.get("type") == "org.agentteams.coordination"
                    and source.get("origin_server_ts") and previous["input"] == {**source, "origin_server_ts": 0}):
                input_["input"] = previous["input"]
            input_["intent"] = previous["intent"]
            if previous.get("work"):
                input_["work"] = previous["work"]
        elif task_id is not None:
            tasks = self.recovery.discover(include_waiting=True)
            matches = [entry for entry in tasks["tasks"]
                if entry["task"]["task_id"] == task_id and entry["task"].get("room_id") == room]
            if len(matches) != 1:
                raise RecoveryConflict("Task input has no unambiguous Worker/team/room identity")
            input_["work"] = {"kind": "task", "team_id": matches[0]["team_id"], "task_id": task_id}
        elif intent == "message":
            input_["work"] = {"kind": "message", **({"leader_intake": True} if leader_intake else {})}
        return input_

    def consumer(self, snapshot, *, account, format, device=""):
        """Restore only this native account/device/format's shared cursor."""
        start = snapshot["state"]["active_start"]
        if (snapshot["runtime"] != self.runtime or start["runtime"] != self.runtime
                or start["instance_id"] != snapshot["instance_id"]
                or start["process_id"] != self.recovery.process):
            raise RecoveryConflict("Matrix consumer belongs to another native start")
        identity = {"runtime": self.runtime, "account": account, "device": device, "format": format}
        for saved in snapshot["state"]["consumers"].values():
            if all(saved.get(key, "") == value for key, value in identity.items()):
                return {**identity, "token": saved["token"]}
        return {**identity, "token": ""}

    def sync(self, snapshot, consumer, next_batch, timelines, *, quarantine=None):
        """Commit decoded, policy-classified timelines before native dispatch.

        Adapters supply inputs in server order, including retained context.
        No accepted-event hash or timestamp sorting substitutes for that order.
        A new native consumer reconnects shared room coverage through backfill;
        it never imports another SDK's token or discards its initial timeline.
        """
        if not isinstance(next_batch, str) or not next_batch:
            raise ValueError("A complete native sync response needs its next_batch token")
        return self._commit_sync(snapshot, consumer, next_batch, timelines, quarantine=quarantine)

    def observe_sync(self, snapshot, consumer, timelines):
        """Retain fully decoded rooms and their history gaps while another room awaits decode."""
        return self._commit_sync(snapshot, consumer, None, timelines)

    def _commit_sync(self, snapshot, consumer, next_batch, timelines, *, quarantine=None, retry=True):
        current = self.consumer(snapshot, account=consumer["account"],
                                device=consumer.get("device", ""), format=consumer["format"])
        if consumer["runtime"] != self.runtime or consumer["token"] != current["token"]:
            raise RecoveryConflict("Sync response started from a different native cursor")
        timelines = list(timelines)
        inputs, rooms = [], {}
        for timeline in timelines:
            room = timeline["room_id"]
            batch = timeline["inputs"]
            if room in rooms or any(item["room_id"] != room for item in batch):
                raise ValueError("One ordered timeline per Matrix room is required")
            inputs.extend(batch)
            batch = [item for item in batch if item.get("input", {}).get("type") != GROUP_CONTROL_EVENT]
            previous = snapshot["state"]["rooms"].get(room, {})
            needs_bridge = timeline.get("limited") or (not current["token"] and previous.get("through"))
            if not batch and not needs_bridge:
                continue
            gaps = list(previous.get("gaps", []))
            overlap = any(item["event_id"] == previous.get("through") for item in batch)
            if needs_bridge and not overlap:
                gap = timeline.get("prev_batch")
                if not gap:
                    raise RecoveryConflict("Unconnected Matrix timeline needs a backfill token")
                if gap not in gaps:
                    gaps.append(gap)
            rooms[room] = {"through": batch[-1]["event_id"] if batch else previous.get("through", ""), "gaps": gaps}
        cursor = None if next_batch is None else {**current, "from_token": current["token"], "token": next_batch}
        try:
            saved = self.ingest(snapshot, cursor, inputs, rooms, **({"quarantine": quarantine} if quarantine else {}))
        except RecoveryConflict as exc:
            # A completed turn may retire pending work during the long poll.
            # Rebuild against current coverage only when this exact native
            # consumer still owns the same cursor. Never re-dispatch a turn.
            if (not retry or not isinstance(exc.__cause__, urllib.error.HTTPError)
                    or exc.__cause__.code not in (409, 412)):
                raise
            fresh = self.load()
            if (not fresh.get("etag") or fresh["etag"] == snapshot["etag"]
                    or fresh["state"]["active_start"] != snapshot["state"]["active_start"]):
                raise
            return self._commit_sync(fresh, consumer, next_batch, timelines, quarantine=quarantine, retry=False)
        except MatrixBatchTooLarge:
            # Only a local size rejection proves nothing was sent. Keep each
            # room's ordered window and gap together. Filtered windows and
            # quarantine markers need a device cursor on the final write.
            populated = [t for t in timelines if t["inputs"]]
            if len(populated) < 2:
                raise
            split = len(populated) // 2
            partial = self.observe_sync(snapshot, consumer, populated[:split])
            remaining = populated[split:] + [t for t in timelines if not t["inputs"]]
            return self._commit_sync(partial, consumer, next_batch, remaining, quarantine=quarantine)
        return self.recover_group_controls(saved)

    def read_batch(self, keys, *, enabled=False):
        """Prefetch one scan only. Unavailable batches retain per-event error handling."""
        if not (enabled or self.batch_enabled):
            return {}
        keys = list(dict.fromkeys(keys))
        rows = {}
        for start in range(0, len(keys), 10):
            task_recovery.recovery_read_timeout()
            batch = keys[start:start + 10]
            try:
                page = self.recovery.request("GET", "runtime/matrix/events?" + urlencode({"key": batch}, doseq=True))
            except RecoveryUnavailable:
                continue
            except RecoveryConflict as error:
                if isinstance(error.__cause__, urllib.error.HTTPError) and error.__cause__.code == 404:
                    break  # Controller was downgraded during this scan.
                raise
            if not isinstance(page, dict) or set(page) != set(batch):
                raise RecoveryConflict("Incomplete Matrix input batch")
            rows.update(page)
        return rows

    def pending(self, snapshot, *, on_unavailable=None):
        """Read pending work in index order, strictly unless a callback is supplied.

        Opted-in dispatchers may report an unreadable row via
        on_unavailable(key, error) and let healthy rows continue. This never
        acknowledges or removes the failed row; the next poll can retry it.
        """
        # The server resolves the Worker prefix from authenticated identity.
        # Native adapters cannot supply another Worker's storage path.
        rows = []
        cached = self.read_batch(snapshot["state"]["pending"], enabled=snapshot.get("input_batch") is True)
        for key in snapshot["state"]["pending"]:
            try:
                record = cached.get(key) or self.recovery.request("GET", "runtime/matrix/events/" + key)
            except (RecoveryConflict, RecoveryUnavailable) as error:
                cause = error.__cause__
                if (on_unavailable is None or
                        (isinstance(cause, urllib.error.HTTPError)
                         and cause.code not in {404, 409, 412} and not 500 <= cause.code < 600)):
                    raise
                on_unavailable(key, error)
                continue
            rows.append(dispatch_input(record))
        return rows

    def recover_group_controls(self, snapshot):
        keys = snapshot["state"].get("group_controls") or []
        if not keys:
            return snapshot
        from group_matrix import GroupRun

        settled = False
        for key in keys:
            try:
                record = self.input(key)
            except (RecoveryConflict, RecoveryUnavailable):
                continue  # A later sync retries the durable pending entry.
            if record:
                direct = record["input"]["type"] == "m.room.message"
                settled = GroupRun.recover_pending(self, snapshot["state"]["active_start"], record, direct=direct) or settled
        return self.load() if settled else snapshot

    def input(self, key):
        task_recovery.recovery_read_timeout()
        try:
            return self.recovery.request("GET", "runtime/matrix/events/" + key)
        except RecoveryConflict as error:
            if isinstance(error.__cause__, urllib.error.HTTPError) and error.__cause__.code == 404:
                return None
            raise  # Unavailable/forbidden/changed state is not a missing input.

    def group_run(self, run_id, action=None, **fields):
        path = "runtime/matrix/group-runs/" + quote(run_id, safe="")
        # Native runners and their Matrix consumers may call through separate
        # processes. Keep a failed close retryable for this Worker start.
        key = hashlib.sha256(json.dumps([self.recovery.process, run_id]).encode()).hexdigest()
        closing = Path(tempfile.gettempdir()) / ("agentteams-matrix-close-" + key)
        if action is not None:
            if action == "end":
                closing.touch(mode=0o600)
            snapshot = self.start()
            saved = self.recovery.request("POST", path, {"action": action, "instance_id": snapshot["instance_id"],
                                                        "process_id": self.recovery.process, **fields})
            if action == "end":
                closing.unlink(missing_ok=True)
            return saved
        try:
            run = self.recovery.request("GET", path)
        except RecoveryConflict as error:
            if isinstance(error.__cause__, urllib.error.HTTPError) and error.__cause__.code == 404:
                return None
            raise
        if (not run["ended"] and run["owner"]["process_id"] == self.recovery.process and closing.is_file()):
            return self.group_run(run_id, "end")
        return run

    def prepare_group_input(self, room, account, raw):
        from runtime_control import group_control_target

        target = group_control_target(raw, account)
        if not target or len(target["run_id"]) != 32 or any(c not in "0123456789abcdef" for c in target["run_id"]):
            return None
        run = self.group_run(target["run_id"])
        if not run or run["room_id"] != room or raw["sender"] not in run["controllers"]:
            return None
        source = {k: raw[k] for k in ("sender", "type", "content")}
        source["origin_server_ts"] = raw.get("origin_server_ts", 0)
        return self.prepare_input(room, raw["event_id"], source, "control")

    def group_control(self, key, action, *, status="", reason="", run_id="", task_id="", team_id=""):
        snapshot = self.start()
        return self.recovery.request("POST", f"runtime/matrix/events/{key}/group-control", {
            "action": action, "instance_id": snapshot["instance_id"], "process_id": self.recovery.process,
            "status": status, "reason": reason,
            **({"run_id": run_id} if run_id else {}),
            **({"task_id": task_id, "team_id": team_id} if task_id and team_id else {}),
        })

    def backfill(self, snapshot, page):
        start = snapshot["state"]["active_start"]
        if start["process_id"] != self.recovery.process or start["runtime"] != self.runtime:
            raise RecoveryConflict("History page belongs to another native start")
        saved = self.recovery.request("POST", "runtime/matrix", {
            "action": "backfill", "instance_id": start["instance_id"],
            "process_id": self.recovery.process, "backfill": page,
        }, snapshot["etag"])
        self.acknowledge_inbox(saved["state"], page["inputs"])
        return self.recover_group_controls({**snapshot, **saved})

    def native_input(self, key):
        return self.recovery.request("GET", "runtime/matrix/events/" + key + "/native")

    def native_committed(self, key, snapshot, native_ref, native_digest):
        input_ = snapshot["input"]
        if snapshot["runtime"] != self.runtime or matrix_event_key(input_["room_id"], input_["event_id"]) != key:
            raise RecoveryConflict("Native persistence facts belong to another input or Harness")
        return self.recovery.request("POST", "runtime/matrix/events/" + key + "/native", {
            "instance_id": snapshot["instance_id"], "process_id": self.recovery.process,
            "native_ref": native_ref, "native_digest": native_digest,
        }, snapshot["etag"])

    def native_current(self, snapshot, native_ref, native_digest):
        # Verify a persisted input row, not just a session ID or read ACK.
        receipt = snapshot["input"].get("native_commit") or {}
        start = receipt.get("start") or {}
        return bool(snapshot.get("current") and native_ref and native_digest
                    and snapshot["runtime"] == receipt.get("runtime") == start.get("runtime") == self.runtime
                    and start.get("instance_id") == snapshot["instance_id"]
                    and start.get("process_id") == self.recovery.process
                    and receipt.get("native_ref") == native_ref and receipt.get("native_digest") == native_digest)

    @staticmethod
    def _message_path(key):
        return "runtime/matrix/events/" + key + "/execution"

    def message(self, key):
        return self.recovery.request("GET", self._message_path(key))

    def _message_update(self, key, snapshot, action, checkpoint=None):
        if snapshot["runtime"] != self.runtime:
            raise RecoveryConflict("Actual Worker Harness differs from this native adapter")
        try:
            result = self.recovery.request("POST", self._message_path(key), {
                "action": action, "instance_id": snapshot["instance_id"],
                "process_id": self.recovery.process,
                "generation": snapshot["execution"].get("generation", 0), "checkpoint": checkpoint,
            }, snapshot["etag"])
        except RecoveryUnavailable:
            if action == "checkpoint":
                confirmed = self.message(key)
                actual = confirmed["execution"]
                if (confirmed["runtime"] == self.runtime
                        and confirmed["instance_id"] == snapshot["instance_id"]
                        and actual.get("process_id") == self.recovery.process
                        and all(actual.get(field) == snapshot["execution"].get(field)
                                for field in ("generation", "instance_id", "process_id"))
                        and Recovery.checkpoint_committed(actual.get("checkpoint"), checkpoint)):
                    result = confirmed
                else:
                    raise
            else:
                raise
        done = action == "release" or result.get("recovery") == "done"
        if action == "claim" or done:
            worker_activity.record("message:" + key, not done)
        return result

    def message_recovery_failed(self, key):
        """Report one dispatch failure without aborting the rest of the inbox."""
        try:
            view = self.message(key)
            if view["recovery"] not in {"resume", "deliver"}:
                return
            result = self._message_update(key, view, "recovery_failed")
            if result["recovery"] == "done":
                logging.error("Matrix message %s stopped after three recovery retries", key)
        except Exception as exc:
            # Failure reporting must never interrupt the rest of the scan.
            logging.warning("Cannot record Matrix recovery failure for %s (%s)", key, type(exc).__name__)

    def message_claim(self, key):
        claimed = self._message_update(key, self.message(key), "claim")
        view = self._message_view(key, claimed)
        operation = (view['execution'].get('checkpoint') or {}).get('operation') or {}
        if view['recovery'] == 'verify' and operation.get('state') == 'started':
            from native_tool_returns import load
            stored = load(view['identity'], operation['id'])
            if stored:
                return self.message_finish_tools(view['identity'], operation['id'], stored['results'],
                                                 deliver_result=stored.get('deliver_result', False))
        return view

    @staticmethod
    def _message_view(key, entry):
        execution = entry["execution"]
        checkpoint = execution.get("checkpoint")
        view = {**entry, "identity": {"event_key": key, "generation": execution["generation"],
            "instance_id": execution["instance_id"], "process_id": execution["process_id"]},
            "checkpoint_digest": Recovery.digest(checkpoint)}
        if entry["recovery"] == "resume":
            view["resume_text"] = (
                "Continue this existing Matrix work from the shared checkpoint. "
                "Do not repeat completed steps. Use verified artifacts and necessary room history. "
                "Before a side effect, persist its operation identity; unknown operations require "
                "verification before further execution. Save result bytes before publishing their reference.\n"
                + json.dumps({"room_id": entry["input"]["room_id"], "event_id": entry["input"]["event_id"],
                    "input": entry["input"].get("input"), "generation": execution["generation"],
                    "checkpoint": checkpoint}, ensure_ascii=False))
        return view

    def _message_owned(self, identity):
        entry = self.message(identity["event_key"])
        execution = entry["execution"]
        if (entry["runtime"] != self.runtime or entry["instance_id"] != execution.get("instance_id")
                or execution.get("runtime") != self.runtime
                or execution.get("process_id") != self.recovery.process
                or identity["process_id"] != self.recovery.process
                or execution.get("instance_id") != identity["instance_id"]
                or execution.get("generation") != identity["generation"]):
            raise RecoveryConflict("Message execution was replaced")
        return entry

    def message_current(self, identity):
        entry = self._message_owned(identity)
        if entry["execution"]["state"] != "active" or entry["recovery"] != "resume":
            raise RecoveryConflict("Message is not admitted for normal inference or tools")
        return self._message_view(identity["event_key"], entry)

    def message_checkpoint(self, identity, checkpoint, *, release=False):
        entry = self._message_owned(identity)
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], entry, "release" if release else "checkpoint", checkpoint))

    def message_begin_tools(self, identity, calls, *, reply=None, output_bytes=()):
        """Commit the native call identities before the adapter invokes any tool."""
        entry = self.message_current(identity)
        from task_operation import begin
        op, cp = begin(entry['execution'].get('checkpoint'), identity['event_key'], calls)
        if reply is not None:
            if not reply:
                raise RecoveryConflict("An attachment reply needs a saved result")
            cp["result"] = self._message_artifact(entry, reply.encode())
            cp["artifacts"] = list(cp.get("artifacts") or [])
            for data in output_bytes:
                cp["artifacts"].append(self._message_artifact(entry, data))
        try:
            self._message_update(identity["event_key"], entry, "checkpoint", cp)
        except RecoveryUnavailable:
            from native_tool_returns import not_dispatched
            not_dispatched(identity, op, calls)
            raise
        return op

    def message_pending_tools(self, identity, operation_id, *, allow_verified=False):
        """Recheck the operation immediately before issuing a native side effect."""
        entry = self._message_owned(identity)
        from task_operation import pending
        operation = (entry['execution'].get('checkpoint') or {}).get('operation') or {}
        if allow_verified and operation.get('id') == operation_id and operation.get('state') == 'verified':
            return entry
        if entry['recovery'] != 'verify':
            raise RecoveryConflict('Native results do not own an outstanding tool operation')
        pending(entry['execution'].get('checkpoint'), operation_id)
        return entry

    def message_stage_tools(self, identity, operation_id, results, *, deliver_result=False):
        """Persist a confirmed return before cleanup or a receipt write can be lost.

        This is evidence only. The owned finish API still validates the
        operation, admitted calls and immutable bytes before clearing the fence.
        """
        from native_tool_returns import stage
        stage(identity, operation_id, results, deliver_result=deliver_result)

    def message_finish_tools(self, identity, operation_id, results, *, deliver_result=False):
        """Call only for confirmed tool returns. Uncertain effects remain fenced."""
        from native_tool_returns import stage
        from secret_redaction import redact_results
        # The message artifact is another durable copy of the raw results;
        # redact it before it is hashed, uploaded and recorded as evidence.
        results = redact_results(results)
        stage(identity, operation_id, results, deliver_result=deliver_result)
        entry = self.message_pending_tools(identity, operation_id, allow_verified=True)
        from task_operation import result_bytes, finish, verified_return
        original = entry['execution']['checkpoint']
        if verified_return(original, operation_id, results):
            return {**self._message_view(identity['event_key'], entry), 'idempotent_hit': True}
        data = result_bytes(original, operation_id, results)
        if deliver_result and not original.get('result'):
            raise RecoveryConflict('Message has no staged result')
        artifact = self._message_artifact(entry, data)
        cp = finish(original, operation_id, artifact)
        if deliver_result:
            self._pending_reply(entry, cp)
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], entry, "checkpoint", cp))

    @staticmethod
    def _message_artifact(entry, data):
        digest = hashlib.sha256(data).hexdigest()
        source = entry["input"]
        event = matrix_event_key(source["room_id"], source["event_id"])
        key = f'{source["member_prefix"]}/runtime/matrix/results/{event}/{digest}.txt'
        for attempt in range(2):
            try:
                subprocess.run(["mc", "pipe", os.environ["AGENTTEAMS_STORAGE_PREFIX"].rstrip("/") + "/" + key],
                               input=data, capture_output=True, check=True, timeout=30)
                break
            except (OSError, subprocess.SubprocessError) as error:
                # The key is a digest of these exact bytes. Retrying a timed-out
                # upload cannot repeat the native tool that produced them.
                if isinstance(error, subprocess.TimeoutExpired) and attempt == 0:
                    continue
                raise RecoveryUnavailable(f"Native receipt upload failed ({type(error).__name__}); keep the operation pending and do not replay its tool") from error
        return {"key": key, "sha256": digest, "size": len(data)}

    def message_save_reply(self, identity, text):
        entry = self._message_owned(identity)
        if entry["recovery"] == "deliver":
            # Claim verifies stored bytes; never replace them with late native text.
            return self.message_claim(identity["event_key"])
        if entry["recovery"] != "resume" or entry["execution"]["state"] != "active" or not text:
            raise RecoveryConflict("A verified active message and a result are required")
        cp = dict(entry["execution"].get("checkpoint") or {})
        cp.update(version=cp.get("version", 0)+1, result=self._message_artifact(entry, text.encode()))
        self._pending_reply(entry, cp)
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], entry, "checkpoint", cp))

    def _pending_reply(self, entry, cp):
        cp.update(delivery="pending", reply_txn="matrix-reply:" + Recovery.digest([
            entry["input"]["member_prefix"], entry["input"]["room_id"], entry["input"]["event_id"],
            cp["version"], cp["result"]["sha256"]]))
        if getattr(self.recovery, "device_delivery", False) is True:
            cp["reply_attempt"] = {"state": "ready"}
        cp.pop("reply_event", None)

    def message_delivered(self, identity, event_id):
        entry = self._message_owned(identity)
        cp = dict(entry["execution"].get("checkpoint") or {})
        if cp.get("delivery") == "delivered":
            return self._message_view(identity["event_key"], entry)
        if entry["recovery"] != "deliver" or entry["execution"]["state"] == "cancelled":
            raise RecoveryConflict("Message has no pending saved reply")
        cp.update(version=cp["version"]+1, delivery="delivered", reply_event=event_id)
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], entry, "checkpoint", cp))

    def message_complete(self, identity):
        """Retain a verified internal result without sending a room reply."""
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], self._message_owned(identity), "complete"))

    def message_cancel(self, identity):
        """Mark an owned message's execution as cancelled without a room reply."""
        return self._message_view(identity["event_key"], self._message_update(identity["event_key"], self._message_owned(identity), "cancel"))


# ---------------------------------------------------------------------------
# Event-level poison isolation (SPEC--POISON-EVENT-ISOLATION section 3).
#
# The shared Matrix cursor must never wedge on one event that can never be
# processed. A deterministic identity conflict isolates its event on the
# first failure; a transient conflict isolates it after repeated consecutive
# failures. Isolated events stay out of later input batches so the cursor can
# advance past them while the rest of the batch is retained.
# ---------------------------------------------------------------------------

POISON_LEDGER_LIMIT = 200
TRANSIENT_POISON_THRESHOLD = 5
DETERMINISTIC_IDENTITY_CONFLICT = "Task input has no unambiguous Worker/team/room identity"


class MatrixSkipLedger:
    """Bounded, durable skip ledger for isolated Matrix events.

    Only already-isolated entries survive a restart: deterministic events
    re-isolate on their first failure anyway, and transient accounting is
    meaningful within one loop lifetime.
    """

    def __init__(self, path=None):
        self.path = path or os.environ.get(
            "AGENTTEAMS_MATRIX_SKIP_LEDGER", "/root/agentteams-fs/matrix_skip_ledger.json")
        self.entries = {}
        self._load()

    def _load(self):
        try:
            with open(self.path) as handle:
                data = json.load(handle)
        except (OSError, ValueError):
            self.entries = {}
            return
        entries = data.get("entries") if isinstance(data, dict) else None
        if isinstance(entries, dict):
            self.entries = {key: dict(value) for key, value in entries.items()
                            if isinstance(value, dict) and value.get("poisoned_ts")}

    def _persist(self):
        ordered = sorted(self.entries.items(), key=lambda item: item[1].get("first_ts", ""))
        while len(ordered) > POISON_LEDGER_LIMIT:
            evicted, _ = ordered.pop(0)
            self.entries.pop(evicted, None)
            log.info("Matrix skip ledger full; evicted oldest isolated event %s", evicted)
        try:
            with open(self.path, "w") as handle:
                json.dump({"entries": self.entries}, handle)
        except OSError:
            pass  # Persistence is best effort; the in-memory map still isolates.

    def isolated(self, key):
        entry = self.entries.get(key)
        return bool(entry and entry.get("poisoned_ts"))

    def record_failure(self, key, room_id, event_id, error):
        """Record one event-level failure.

        Returns True while the event should still be retried (the caller
        re-raises the conflict); returns False the moment it is isolated so
        the caller can let the rest of the batch proceed.
        """
        deterministic = DETERMINISTIC_IDENTITY_CONFLICT in str(error)
        now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        entry = self.entries.get(key) or {}
        if entry.get("poisoned_ts"):
            self.entries[key] = entry
            return False
        entry["event_id"] = event_id
        entry["room_id"] = room_id
        entry.setdefault("first_ts", now)
        entry["consecutive_failures"] = int(entry.get("consecutive_failures", 0)) + 1
        entry["error_class"] = type(error).__name__
        threshold = 1 if deterministic else TRANSIENT_POISON_THRESHOLD
        if entry["consecutive_failures"] >= threshold:
            entry["poisoned_ts"] = now
            self.entries[key] = entry
            self._persist()
            return False
        self.entries[key] = entry
        self._persist()
        return True

    def clear_failure(self, key):
        """A successful preparation resets transient failure accounting."""
        entry = self.entries.get(key)
        if entry and not entry.get("poisoned_ts"):
            self.entries.pop(key, None)
            self._persist()

