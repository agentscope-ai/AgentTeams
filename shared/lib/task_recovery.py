"""Worker execution recovery shared by native Harness adapters and Task tools.

Native sessions are caches. Only a claimed authoritative Task can start work;
delivery-only recovery never enters the model. No Matrix cursor is discarded.
"""
from __future__ import annotations

from contextlib import contextmanager
from contextvars import ContextVar
from datetime import datetime
import hashlib
import http.client
import json
import os
import re
from pathlib import Path
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request

import worker_activity


_read_budget = ContextVar("recovery_read_budget", default=None)


@contextmanager
def recovery_read_budget(remaining):
    """Scope nested controller reads to the current history preparation task."""
    token = _read_budget.set(remaining)
    try:
        yield
    finally:
        _read_budget.reset(token)


def recovery_read_timeout():
    remaining = _read_budget.get()
    return min(15, remaining()) if remaining is not None else 15


class RecoveryConflict(ValueError):
    pass


class MetadataConflict(RecoveryConflict):
    """The conditional metadata write was rejected without committing it."""


class RecoveryUnavailable(ValueError):
    """A failed request is not proof that execution ownership was lost."""


class MatrixBatchTooLarge(RecoveryUnavailable):
    """The local encoder rejected an ingest before any network write."""


class Recovery:
    def __init__(self, *, request=None, device_delivery=False):
        self.device_delivery = device_delivery
        self.request = request or self._request
        self.process = os.environ["AGENTTEAMS_PROCESS_ID"]

    def _request(self, method, path, body=None, etag=None, *, create=False, response_etag=False):
        token = Path(os.getenv("AGENTTEAMS_AUTH_TOKEN_FILE") or "/var/run/secrets/agentteams/token").read_text().strip()
        headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json",
                   "X-AgentTeams-Process-ID": self.process}
        if self.device_delivery:
            headers["X-AgentTeams-Reply-Scope"] = "device-v1"
        if create and etag:
            raise ValueError("Use one conditional write precondition")
        if create:
            headers["If-None-Match"] = "*"
        elif etag:
            headers["If-Match"] = etag
        if path == "runtime/matrix" and body is not None and body.get("action") == "ingest":
            data = json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
            # WorkerMatrixHandler.Update caps the entire encoded request at 1 MiB.
            if len(data) > 1 << 20:
                raise MatrixBatchTooLarge("Matrix ingest exceeds the Controller's 1 MiB limit")
        else:
            data = json.dumps(body).encode() if body is not None else None
        request = urllib.request.Request(os.environ["AGENTTEAMS_CONTROLLER_URL"].rstrip("/") + "/api/v1/" + path,
            data=data, method=method, headers=headers)
        for attempt in range(2):
            timeout = recovery_read_timeout() if method == "GET" else 15
            try:
                with urllib.request.urlopen(request, timeout=timeout) as response:
                    payload = json.load(response)
                    return (payload, response.headers.get("ETag")) if response_etag else payload
            except (json.JSONDecodeError, UnicodeDecodeError) as error:
                # A checkpoint may have committed before its response became unreadable.
                raise RecoveryUnavailable("Task recovery returned an unreadable response") from error
            except urllib.error.HTTPError as error:
                if error.code in {403, 404, 409, 412}:
                    message = error.read().decode()[:1024]
                    try:
                        conflict = json.loads(message).get("code") == "conflict"
                    except (ValueError, AttributeError):
                        conflict = False
                    kind = MetadataConflict if error.code in {409, 412} and conflict else RecoveryConflict
                    raise kind(message) from error
                raise RecoveryUnavailable(f"Task recovery request failed (HTTP {error.code}); read the current Task before retrying") from error
            except (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException) as error:
                if method == "GET" and attempt == 0:
                    if recovery_read_timeout() <= 0.25:
                        raise TimeoutError("Insufficient read budget for retry") from error
                    time.sleep(0.25)
                    continue
                raise RecoveryUnavailable("Task recovery connection failed; read the current Task before retrying") from error

    def discover(self, *, include_waiting=False, include_leader_checks=False):
        path = "tasks/recoverable"
        if include_leader_checks:
            path += "?leaderChecks=1"
        snapshot = self.request("GET", path)
        if include_waiting:
            return snapshot
        return {**snapshot, "tasks": [entry for entry in snapshot["tasks"]
            if entry["task"].get("session_state") != "waiting_user" and self.verification_due(entry["task"])]}

    @staticmethod
    def verification_due(task):
        execution = task.get("execution") or {}
        budget = execution.get("verification") or {}
        op = (execution.get("checkpoint") or {}).get("operation") or {}
        if (execution.get("state") != "needs_verification" or not budget.get("next")
                or budget.get("operation") != op.get("id") or budget.get("assignee") != task.get("assigned_to")):
            return True
        return budget["attempts"] < 3 and datetime.fromisoformat(budget["next"].replace("Z", "+00:00")).timestamp() <= time.time()

    @staticmethod
    def task_path(task_id, team):
        return "tasks/" + urllib.parse.quote(task_id, safe="") + "/execution?team=" + urllib.parse.quote(team, safe="")

    def preparation_failed(self, task_id, team=None):
        snapshot = self.discover()
        matches = [entry for entry in snapshot["tasks"] if entry["task"]["task_id"] == task_id
                   and (not team or team == entry["team_id"])]
        if len(matches) != 1:
            return
        entry = matches[0]
        task = entry["task"]
        run = task.get("execution") or {}
        if (not task.get("task_plan_id") or run.get("state") != "active"
                or run.get("process_id") != self.process or run.get("instance_id") != snapshot["instance_id"]
                or task["status"] not in {"assigned", "in_progress"}):
            return
        return self.request("POST", self.task_path(task_id, entry["team_id"]),
            {"action": "preparation_failed", "instance_id": snapshot["instance_id"],
             "process_id": self.process}, entry["etag"])

    def claim(self, snapshot, entry):
        claimed = self.request("POST", self.task_path(entry["task"]["task_id"], entry["team_id"]),
            {"action": "claim", "instance_id": snapshot["instance_id"], "process_id": self.process}, entry["etag"])
        task = claimed['task']
        execution = task.get('execution') or {}
        # A delivery may already have been committed by another recovery pass.
        # Reconcile only this execution's marker, leaving parallel claims intact.
        # A parked verification has no live execution. The Controller owns
        # escalation even if this adapter exits before it can report.
        active = execution.get("state") != "needs_verification"
        worker_activity.record("task:" + entry["task"]["task_id"],
                               active and (execution.get("checkpoint") or {}).get("delivery") != "delivered")
        operation = (execution.get('checkpoint') or {}).get('operation') or {}
        if execution.get('state') == 'needs_verification' and operation.get('state') in {'started', 'unknown'}:
            from task_operation import admitted_calls, result_bytes
            calls = admitted_calls(operation)
            if not calls or not re.fullmatch('tools:[0-9a-f]{64}', operation.get('id') or ''):
                return claimed
            from native_tool_returns import load
            identity = {**execution, 'task_id': task['task_id'], 'team_id': entry['team_id']}
            stored = load(identity, operation['id'])
            if stored:
                # A staged terminal return can outlive the process and its
                # acknowledgement. Validate the whole batch before publishing.
                result_bytes(execution['checkpoint'], operation['id'], stored['results'])
                self.finish_tools(identity, operation['id'], stored['results'], artifacts=stored.get('artifacts', []))
            elif all(call.get('read_only') is True for call in calls):
                # Only trusted admission flags can prove no side effects.
                # Return an interruption, never fabricate a successful read.
                self.finish_tools(identity, operation['id'], [
                    {'id': call['id'], 'effect': 'none', 'status': 'error', 'isError': True,
                     'content': 'Read interrupted before delivery. Obtain fresh evidence if still needed.'}
                    for call in calls])
            else:
                budget = execution.get("verification") or {}
                if (budget.get("replaced") and budget["attempts"] >= 2 and not execution.get("interrupted_operation")
                        and all(call.get("name") and call.get("arguments_sha256") for call in calls)):
                    claimed = self.request("POST", self.task_path(task["task_id"], entry["team_id"]),
                        {"action": "resume_interrupted", "instance_id": snapshot["instance_id"],
                         "process_id": self.process}, claimed["etag"])
                    worker_activity.record("task:" + task["task_id"], True)
                return claimed
            current = self.current(task['task_id'], entry['team_id'])
            if current is None or any(current.get('execution', {}).get(key) != identity.get(key)
                                      for key in ('generation', 'instance_id', 'process_id')):
                raise RecoveryConflict('Task changed after verification')
            claimed = {**claimed, 'task': current, 'execution': current['execution']}
            worker_activity.record("task:" + task['task_id'], current['execution'].get('state') == 'active')
        return claimed

    def checkpoint(self, task_id, team, checkpoint, *, release=False, expected_identity=None, expected_digest=None):
        for attempt in range(2):
            snapshot = self.discover(include_waiting=True)
            entry = next((e for e in snapshot["tasks"] if e["task"]["task_id"] == task_id and e["team_id"] == team), None)
            if entry is None:
                raise RecoveryConflict("Task was cancelled, reassigned or is no longer recoverable")
            execution = entry["task"].get("execution", {})
            if execution.get("process_id") != self.process or execution.get("instance_id") != snapshot["instance_id"]:
                raise RecoveryConflict("Task is not owned by this process")
            if expected_identity is None:
                expected_identity = {key: execution.get(key) for key in ('generation', 'instance_id', 'process_id')}
            if expected_digest is None:
                expected_digest = self.digest(execution.get('checkpoint'))
            if expected_identity is not None and any(execution.get(key) != expected_identity.get(key)
                                                    for key in ('generation', 'instance_id', 'process_id')):
                raise RecoveryConflict('Native execution ownership changed')
            if expected_digest is not None and self.digest(execution.get('checkpoint')) != expected_digest:
                raise RecoveryConflict('Native checkpoint changed before commit')
            try:
                result = self.request("POST", self.task_path(task_id, team),
                    {"action": "release" if release else "checkpoint", "instance_id": snapshot["instance_id"],
                     "process_id": self.process, "checkpoint": checkpoint}, entry["etag"])
            except MetadataConflict:
                if attempt:
                    raise
                # No tool is repeated. Merge only after rechecking the same
                # generation, owner and unchanged original checkpoint.
                continue
            except RecoveryUnavailable:
                # A checkpoint and a release can carry identical progress.
                # Confirm the ownership transition as well, without replaying the POST.
                confirmed = self.discover(include_waiting=True)
                saved = next((e for e in confirmed["tasks"]
                    if e["task"]["task_id"] == task_id and e["team_id"] == team), None)
                actual = saved["task"].get("execution", {}) if saved else {}
                if (not saved or confirmed["instance_id"] != expected_identity.get("instance_id")
                        or any(actual.get(key) != expected_identity.get(key)
                               for key in ("generation", "instance_id", "process_id"))
                        or (actual.get("state") == "released") != release
                        or not self.checkpoint_committed(actual.get("checkpoint"), checkpoint)):
                    raise
                result = {**saved, "execution": actual, "idempotent_hit": True}
            if release or checkpoint.get("delivery") == "delivered":
                worker_activity.record("task:" + task_id, False)
            return result

    @staticmethod
    def checkpoint_committed(actual, proposed):
        """Compare the submitted fields, excluding Core's commit timestamp."""
        def fields(checkpoint):
            value = dict(checkpoint or {})
            value.pop("saved_at", None)
            for key in ("completed_steps", "remaining_steps", "artifacts"):
                value.setdefault(key, None)
            return value
        return fields(actual) == fields(proposed)

    def current(self, task_id, team):
        snapshot = self.discover(include_waiting=True)
        return next((e["task"] for e in snapshot["tasks"]
                     if e["task"]["task_id"] == task_id and e["team_id"] == team), None)

    def tools_current(self, identity, *, verification=False):
        task = self.current(identity['task_id'], identity['team_id'])
        execution = task.get('execution', {}) if task else {}
        if (not task or execution.get('process_id') != self.process
                or any(execution.get(key) != identity.get(key) for key in ('generation', 'instance_id', 'process_id'))):
            raise RecoveryConflict('Native tool execution ownership was replaced')
        if not verification and task.get('status') != 'in_progress':
            raise RecoveryConflict('Task execution is already submitted or completed; only its owned tool return may settle')
        if execution.get('state') not in ({'active', 'needs_verification'} if verification else {'active'}):
            raise RecoveryConflict('Native unconfirmed operation requires verification before normal admission')
        if not verification and task.get('session_state') == 'waiting_user':
            raise RecoveryConflict('Task is waiting for a human decision')
        return task

    def begin_tools(self, identity, calls):
        from task_operation import begin
        task = self.tools_current(identity)
        original = task['execution'].get('checkpoint')
        from task_operation import admitted_calls
        interrupted = admitted_calls(task["execution"].get("interrupted_operation") or {})
        for previous in interrupted:
            if previous.get("read_only") is True:
                continue
            if any(call.get("name") == previous["name"] and self.digest(call.get("arguments")) ==
                   previous["arguments_sha256"] for call in calls):
                raise RecoveryConflict("Interrupted action may have succeeded. Inspect existing work or submit the uncertainty for review.")
        operation, cp = begin(original, [identity['team_id'], identity['task_id']], calls)
        try:
            self.checkpoint(identity['task_id'], identity['team_id'], cp,
                            expected_identity=identity, expected_digest=self.digest(original))
        except RecoveryUnavailable:
            from native_tool_returns import not_dispatched
            not_dispatched(identity, operation, calls)
            raise
        return operation

    def stage_tools(self, identity, operation, results, *, artifacts=()):
        """Persist a confirmed return before cleanup or a receipt write can be lost.

        This is evidence only. The owned finish API still validates the
        operation, admitted calls and immutable bytes before clearing the fence.
        """
        from native_tool_returns import stage
        stage(identity, operation, results, artifacts=list(artifacts))

    def finish_tools(self, identity, operation, results, *, artifacts=()):
        from native_tool_returns import stage
        stage(identity, operation, results, artifacts=list(artifacts))
        from task_operation import result_bytes, finish, verified_return
        task = self.tools_current(identity, verification=True)
        original = task['execution'].get('checkpoint')
        if verified_return(original, operation, results):
            return {**task, 'idempotent_hit': True}
        data = result_bytes(original, operation, results)
        digest = hashlib.sha256(data).hexdigest()
        key = f"teams/{identity['team_id']}/shared/tasks/{identity['task_id']}/checkpoints/tools-{digest}.txt"
        subprocess.run(['mc', 'pipe', os.environ['AGENTTEAMS_STORAGE_PREFIX'].rstrip('/') + '/' + key],
                       input=data, check=True, capture_output=True, timeout=30)
        cp = finish(original, operation, {'key': key, 'sha256': digest, 'size': len(data)})
        from task_output_snapshot import save
        save(identity, cp)
        for artifact in artifacts:
            if artifact not in cp['artifacts']:
                cp['artifacts'].append(artifact)
        return self.checkpoint(identity['task_id'], identity['team_id'], cp,
                               expected_identity=identity, expected_digest=self.digest(original))

    def save_reply(self, task_id, team, text, *, task=None):
        if task is None:
            task = self.current(task_id, team)
        if task is None:
            raise RecoveryConflict("Task is no longer assigned to this Worker")
        cp = dict(task["execution"].get("checkpoint") or {})
        if cp.get("result") and (cp.get("delivery") != "delivered" or task["status"] == "submitted"):
            raise RecoveryConflict("A saved reply already exists; recover its delivery instead")
        data = text.encode()
        digest = hashlib.sha256(data).hexdigest()
        key = f"teams/{team}/shared/tasks/{task_id}/checkpoints/reply-{digest}.txt"
        # mc receives bytes on stdin; no shell or native-session format is used.
        subprocess.run(["mc", "pipe", os.environ["AGENTTEAMS_STORAGE_PREFIX"].rstrip("/") + "/" + key],
                       input=data, check=True, capture_output=True, timeout=30)
        version = cp.get("version", 0) + 1
        if self.device_delivery:
            cp["reply_attempt"] = {"state": "ready"}
        else:
            cp.pop("reply_attempt", None)
        cp.pop("reply_event", None)
        cp.update(version=version, result={"key": key, "sha256": digest, "size": len(data)},
                  delivery="pending", reply_txn="task-reply:" + hashlib.sha256(f"{team}/{task_id}/{version}/{digest}".encode()).hexdigest())
        execution = task["execution"]
        return self.checkpoint(task_id, team, cp, expected_identity=execution,
                               expected_digest=self.digest(execution.get("checkpoint")))

    def prepare_reply(self, task_id, team, text, *, expected_generation=None):
        """Fence a native final callback and prefer an already saved report.

        A Task tool can release execution after submission. The same verified
        process may reclaim it for delivery; a replaced process cannot.
        """
        snapshot = self.discover(include_waiting=True)
        entry = next((e for e in snapshot["tasks"] if e["task"]["task_id"] == task_id and e["team_id"] == team), None)
        execution = entry["task"].get("execution", {}) if entry else {}
        if (execution.get("process_id") != self.process or execution.get("instance_id") != snapshot["instance_id"]
                or expected_generation is not None and execution.get("generation") != expected_generation):
            raise RecoveryConflict("Native reply execution was replaced or is no longer recoverable")
        # Claiming released work without a result starts a new generation,
        # even in this process. A late final callback cannot start that run.
        if (execution.get("state") == "released" and entry["task"]["status"] in {"assigned", "in_progress"}
                and not (execution.get("checkpoint") or {}).get("result")):
            raise RecoveryConflict("Native reply execution was released")
        # submit_task permits a summary without a report file. While this
        # process still owns active execution, persist its final answer before
        # asking claim to recover an already persisted submitted report.
        final_report = entry["task"]["status"] in {"submitted", "completed"} and entry["task"].get("result_path")
        if execution.get("state") == "active" and not (execution.get("checkpoint") or {}).get("result") and not final_report:
            return self.save_reply(task_id, team, text, task=entry["task"]), text
        try:
            claimed = self.claim(snapshot, entry)
        except MetadataConflict:
            # A concurrent metadata write may advance the ETag without changing
            # the submitted task. Never carry a callback across a new execution.
            fresh = self.discover(include_waiting=True)
            current = next((e for e in fresh["tasks"] if e["task"]["task_id"] == task_id and e["team_id"] == team), None)
            if not current or fresh["instance_id"] != snapshot["instance_id"] or current["task"] != entry["task"]:
                raise
            claimed = self.claim(fresh, current)
        cp = claimed["execution"].get("checkpoint") or {}
        if cp.get("delivery") == "pending":
            return claimed, claimed["saved_result"]
        if cp.get("delivery") == "delivered" and claimed["task"]["status"] in {"submitted", "completed"}:
            return claimed, ""
        return self.save_reply(task_id, team, text, task=claimed["task"]), text

    def delivered(self, task_id, team, event_id, *, task=None):
        if task is None:
            task = self.current(task_id, team)
        if task is None:
            raise RecoveryConflict("Task delivery ownership changed")
        execution = task["execution"]
        cp = dict(execution["checkpoint"])
        cp.update(version=cp["version"] + 1, delivery="delivered", reply_event=event_id)
        return self.checkpoint(task_id, team, cp, expected_identity=execution,
                               expected_digest=self.digest(execution["checkpoint"]))

    def interrupted(self, task_id, team):
        """Keep the last durable checkpoint; registered operations retain their own state."""

    def release_failed_turn(self, identity):
        """Release a failed inference only after every registered tool is settled."""
        task = self.current(identity['task_id'], identity['team_id'])
        execution = task.get('execution', {}) if task else {}
        checkpoint = dict(execution.get('checkpoint') or {})
        operation = checkpoint.get('operation') or {}
        if (not task or task['status'] not in {'assigned', 'in_progress'}
                or execution.get('state') != 'active' or checkpoint.get('result')
                or operation and operation.get('state') != 'verified'):
            return False
        checkpoint.update(version=checkpoint.get('version', 0) + 1)
        self.checkpoint(identity['task_id'], identity['team_id'], checkpoint,
                        release=True, expected_identity=identity)
        return True

    @staticmethod
    def session_usable(session, task, runtime, *, now=None):
        """The native adapter must additionally verify the session exists."""
        cp = task.get("execution", {}).get("checkpoint")
        return bool(session and session.get("runtime") == runtime
            and session.get("expires_at", 0) > (time.time() if now is None else now)
            and session.get("checkpoint_digest") == Recovery.digest(cp))

    @staticmethod
    def digest(checkpoint):
        return hashlib.sha256(json.dumps(checkpoint, sort_keys=True, separators=(",", ":")).encode()).hexdigest()

    @staticmethod
    def resume_text(task):
        execution = task["execution"]
        checkpoint = execution.get("checkpoint")
        decisions = [record for record in task.get('attention', []) if record.get('answer')]
        decision_context = {'human_decisions': decisions} if decisions else {}
        interrupted = execution.get("interrupted_operation")
        if interrupted:
            decision_context["interrupted_operation"] = interrupted
            decision_context["recovery"] = (
                "The previous tool outcome is unknown. Do not repeat the interrupted action. "
                "Check existing outputs or external status once and continue independent work. "
                "Submit available results with limitations for Leader review. If blocked, submit BLOCKED now.")
        if task.get('task_plan_id'):
            from task_output_snapshot import restore
            outputs = restore(task.get('team_id'), task['task_id'], checkpoint or {})
            if outputs:
                decision_context['restored_outputs'] = outputs
                decision_context['continuation'] = (
                    'These files are already present in outputDirectory. Read them to continue. '
                    'Do not recreate completed files.')
            progress = {key: [step for step in ((checkpoint or {}).get(key) or []) if not step.startswith('tools:')]
                        for key in ('completed_steps', 'remaining_steps')}
            progress = {key: steps for key, steps in progress.items() if steps}
            return ("Continue your existing Task through the common task protocol. Use its prepared inputs and output "
                "directory; read missing details on demand. Check prior receipts before repeating any external action. "
                "If its outcome is unclear, verify its status or report the uncertainty to your Leader. "
                "Preserve verified work and submit this Task's outputs.\n"
                + json.dumps({'task_id': task['task_id'], 'team_id': task.get('team_id'), 'status': task['status'],
                    **({'progress': progress} if progress else {}), **decision_context}, ensure_ascii=False))
        return ("Recover your existing Task from the authoritative task system. Do not create a new task.\n"
            "Before a new external side effect, record its operation identity with checkpoint_task. If an operation is "
            "started or unknown, verify its external outcome and save evidence before continuing; do not rerun it. "
            "Continue from the last saved progress. Repeat unsaved reasoning or replayable work when needed. "
            "Pull and verify referenced artifacts before using them. "
            "Save artifacts before committing their checkpoint. A read receipt or ACK is not a checkpoint.\n"
            "Use taskflow.checkpoint_task at step boundaries. If your assigned executor already persists these "
            "checkpoints, invoke it unchanged; do not pre-register its operation IDs or commit a duplicate checkpoint "
            "outside its protocol. Call submit_task directly with the same Task ID once prior operations are verified. "
            "It saves its own canonical result; do not register submission itself as a started operation.\n"
            + json.dumps({"task_id": task["task_id"], "team_id": task.get("team_id"),
                "status": task["status"], "title": task.get("title"), "spec": task.get("spec"),
                "project_id": task.get("project_id"), "main_task_id": task.get("main_task_id"),
                "generation": execution["generation"], "checkpoint": checkpoint,
                "history": task.get("history", [])[-10:], **decision_context}, ensure_ascii=False))


def enabled():
    return bool(os.getenv("AGENTTEAMS_CONTROLLER_URL") and os.getenv("AGENTTEAMS_PROCESS_ID")
                and os.getenv("AGENTTEAMS_AGENT_ROLE", "worker") in {"standalone", "worker", "remote-member", "leader", "team_leader"})
