"""Contract tests, not native Harness or real-model continuation evidence."""
import copy
import io
import os
from pathlib import Path
import sys
import unittest
import urllib.error
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "shared/lib"))
from task_recovery import Recovery, RecoveryConflict, MetadataConflict, RecoveryUnavailable, enabled


class RecoveryTests(unittest.TestCase):
    def setUp(self):
        self.environment = patch.dict(os.environ, {"AGENTTEAMS_PROCESS_ID": "actual-start"})
        self.environment.start()
        self.addCleanup(self.environment.stop)
        self.task = {"task_id": "stable-task", "status": "in_progress", "execution": {
            "instance_id": "container/started-at", "process_id": "actual-start", "generation": 2,
            "checkpoint": {"version": 3, "completed_steps": ["one"], "remaining_steps": ["two", "three"]}}}
        self.snapshot = {"instance_id": "container/started-at", "tasks": [
            {"task": self.task, "team_id": "team", "etag": "read-version"}]}
        self.request = Mock(return_value=self.snapshot)
        self.recovery = Recovery(request=self.request)

    def test_preparation_failure_bound_to_unique_current_claim(self):
        self.task.update(task_plan_id="plan", status="assigned")
        self.task["execution"]["state"] = "active"
        self.recovery.preparation_failed("stable-task")
        self.request.assert_called_with("POST", "tasks/stable-task/execution?team=team",
            {"action": "preparation_failed", "instance_id": "container/started-at",
             "process_id": "actual-start"}, "read-version")
        self.request.reset_mock()
        self.snapshot["tasks"].append(dict(self.snapshot["tasks"][0], team_id="other"))
        self.recovery.preparation_failed("stable-task")
        self.task["execution"]["process_id"] = "replacement"
        self.recovery.preparation_failed("stable-task", "team")
        self.assertTrue(all(c.args[0] == "GET" for c in self.request.call_args_list))

    def test_completed_handoff_cannot_start_another_tool_but_can_settle_owned_return(self):
        self.task['status'] = 'completed'
        self.task['execution']['state'] = 'needs_verification'
        identity = {'task_id': 'stable-task', 'team_id': 'team', 'instance_id': 'container/started-at',
                    'process_id': 'actual-start', 'generation': 2}
        with self.assertRaises(RecoveryConflict):
            self.recovery.tools_current(identity)
        self.assertEqual(self.recovery.tools_current(identity, verification=True)['status'], 'completed')

    def test_managed_standalone_boot_still_discovers_later_team_assignments(self):
        with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL": "http://controller", "AGENTTEAMS_AGENT_ROLE": "standalone"}):
            self.assertTrue(enabled())

    def test_scrubbed_token_file_environment_uses_the_scoped_worker_mount(self):
        with patch.dict(os.environ, {"AGENTTEAMS_PROCESS_ID": "actual-start", "AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid"}, clear=True), \
                patch("task_recovery.Path.read_text", autospec=True, return_value="scoped-worker-token\n") as read, \
                patch("task_recovery.urllib.request.urlopen", return_value=io.BytesIO(b'{"tasks":[]}')) as request:
            self.assertEqual(Recovery().discover(), {"tasks": []})
        read.assert_called_once_with(Path("/var/run/secrets/agentteams/token"))
        headers = dict((key.lower(), value) for key, value in request.call_args.args[0].header_items())
        self.assertEqual(headers["authorization"], "Bearer scoped-worker-token")
        self.assertEqual(headers["x-agentteams-process-id"], "actual-start")

    def test_only_task_claim_negotiates_combined_publication(self):
        with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid"}), \
                patch("task_recovery.Path.read_text", return_value="worker-token"), \
                patch("task_recovery.urllib.request.urlopen", side_effect=lambda *args, **kw: io.BytesIO(b'{}')) as send:
            recovery = Recovery(device_delivery=True)
            for path, action, expected in (("tasks/t/execution", "claim", "matrix-v1"),
                                           ("tasks/t/execution", "checkpoint", None),
                                           ("runtime/matrix", "claim", None)):
                recovery.request("POST", path, {"action": action})
                headers = {k.lower(): v for k, v in send.call_args.args[0].header_items()}
                self.assertEqual(headers.get("x-agentteams-review-reply"), expected)
                self.assertEqual(headers["x-agentteams-reply-scope"], "device-v1")

    def test_temporary_controller_failure_is_a_controlled_tool_error(self):
        failures = [urllib.error.HTTPError("http://controller", 503, "Unavailable", {}, None),
            urllib.error.URLError("connection reset"), TimeoutError()]
        for failure in failures:
            with self.subTest(failure=type(failure).__name__), patch.dict(os.environ, {
                    "AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid", "AGENTTEAMS_AUTH_TOKEN_FILE": "/unused"}), \
                    patch("task_recovery.Path.read_text", return_value="private-test-token"), \
                    patch("task_recovery.urllib.request.urlopen", side_effect=failure):
                with self.assertRaises(RecoveryUnavailable):
                    Recovery()._request("GET", "tasks/recoverable")

    def test_read_only_recovery_retries_a_transient_timeout(self):
        with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid"}), \
                patch("task_recovery.Path.read_text", return_value="private-test-token"), \
                patch("task_recovery.time.sleep"), \
                patch("task_recovery.urllib.request.urlopen", side_effect=[TimeoutError(), io.BytesIO(b'{"tasks":[]}')]) as request:
            self.assertEqual(Recovery()._request("GET", "tasks/recoverable"), {"tasks": []})
            self.assertEqual(request.call_count, 2)

    def test_write_recovery_timeout_is_not_replayed(self):
        with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL": "http://controller.invalid"}), \
                patch("task_recovery.Path.read_text", return_value="private-test-token"), \
                patch("task_recovery.urllib.request.urlopen", side_effect=TimeoutError()) as request:
            with self.assertRaises(RecoveryUnavailable):
                Recovery()._request("POST", "tasks/task-one/execution", {"action": "checkpoint"})
            self.assertEqual(request.call_count, 1)

    def test_native_return_cache_retains_receipt_and_cleans_temporary_files(self):
        import json
        import tempfile
        from native_tool_returns import cache
        record = {'identity': {'generation': 1}, 'results': [{'id': 'one'}]}
        data = json.dumps(record).encode()
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'return.json'
            cache(path, data)
            cache(path, data)
            self.assertEqual(path.read_bytes(), data)
            changed = {**record, 'results': [{'id': 'different'}]}
            with self.assertRaises(RecoveryConflict):
                cache(path, json.dumps(changed).encode())
            self.assertEqual(path.read_bytes(), data)
            self.assertEqual(list(Path(directory).iterdir()), [path])

    def test_native_return_cache_flushes_file_and_supported_directory(self):
        import stat
        import tempfile
        from native_tool_returns import cache
        synced_directories = []
        fsync = os.fsync

        def sync(descriptor):
            synced_directories.append(stat.S_ISDIR(os.fstat(descriptor).st_mode))
            fsync(descriptor)

        with tempfile.TemporaryDirectory() as directory, \
                patch('native_tool_returns.os.fsync', side_effect=sync):
            cache(Path(directory) / 'return.json', b'{}')
        self.assertEqual(synced_directories, [False] if os.name == 'nt' else [False, True])

    def test_native_return_cache_cleanup_preserves_write_failure(self):
        import tempfile
        from native_tool_returns import cache
        with tempfile.TemporaryDirectory() as directory, \
                patch('native_tool_returns.os.fsync', side_effect=OSError('file sync failed')):
            path = Path(directory) / 'return.json'
            with self.assertRaisesRegex(OSError, 'file sync failed'):
                cache(path, b'{}')
            self.assertEqual(list(Path(directory).iterdir()), [])

    @unittest.skipIf(os.name == 'nt', 'POSIX directory fsync')
    def test_native_return_cache_does_not_swallow_directory_sync_failure(self):
        import stat
        import tempfile
        from native_tool_returns import cache
        fsync = os.fsync

        def sync(descriptor):
            if stat.S_ISDIR(os.fstat(descriptor).st_mode):
                raise OSError('directory sync failed')
            fsync(descriptor)

        with tempfile.TemporaryDirectory() as directory, \
                patch('native_tool_returns.os.fsync', side_effect=sync):
            path = Path(directory) / 'return.json'
            with self.assertRaisesRegex(OSError, 'directory sync failed'):
                cache(path, b'{}')
            self.assertEqual(path.read_bytes(), b'{}')
            self.assertEqual(list(Path(directory).iterdir()), [path])

    def test_unavailable_admission_keeps_a_receipt_before_any_tool_can_be_dispatched(self):
        import tempfile
        from native_tool_returns import load
        from task_operation import begin
        from worker_matrix_state import WorkerMatrix
        calls = [{"id": "call-one", "name": "fixture", "arguments": {}}]
        identity = {"task_id": "stable-task", "team_id": "team", **{
            key: self.task['execution'][key] for key in ('process_id', 'instance_id', 'generation')}}
        for kind in ('task', 'message'):
            with self.subTest(kind=kind), tempfile.TemporaryDirectory() as directory, \
                    patch.dict(os.environ, {'TEAMHARNESS_RUNTIME_CONFIG': directory + '/runtime.yaml',
                                            'AGENTTEAMS_STORAGE_PREFIX': ''}):
                current = copy.deepcopy(self.task)
                owned = dict(identity)
                if kind == 'task':
                    owner = self.recovery
                    method, update = owner.begin_tools, 'checkpoint'
                    read = patch.object(owner, 'tools_current', return_value=current)
                    anchor = ['team', 'stable-task']
                else:
                    owner = WorkerMatrix('hermes', recovery=self.recovery)
                    owned['event_key'] = 'event-one'
                    method, update = owner.message_begin_tools, '_message_update'
                    read = patch.object(owner, 'message_current', return_value=current)
                    anchor = 'event-one'
                operation, _ = begin(current['execution']['checkpoint'], anchor, calls)
                with read, patch.object(owner, update, side_effect=RecoveryUnavailable('admission response and readback unavailable')):
                    with self.assertRaises(RecoveryUnavailable):
                        method(owned, calls)
                receipt = load(owned, operation)
                self.assertEqual(receipt['results'][0]['id'], 'call-one')
                self.assertTrue(receipt['results'][0]['isError'])
                self.assertEqual(receipt['results'][0]['status'], 'error')
                self.assertIn('not dispatched', receipt['results'][0]['content'][0]['text'])
                self.assertNotIn('effect', receipt['results'][0])

    def test_completed_call_is_not_relabelled_as_an_admission_failure(self):
        from task_operation import begin
        from worker_matrix_state import WorkerMatrix
        calls = [{"id": "call-one", "name": "fixture", "arguments": {}}]
        for kind in ('task', 'message'):
            with self.subTest(kind=kind):
                current = copy.deepcopy(self.task)
                identity = {"task_id": "stable-task", "team_id": "team", "event_key": "event-one"}
                anchor = ['team', 'stable-task'] if kind == 'task' else 'event-one'
                operation, _ = begin(current['execution']['checkpoint'], anchor, calls)
                current['execution']['checkpoint']['completed_steps'].append(operation)
                owner = self.recovery if kind == 'task' else WorkerMatrix('hermes', recovery=self.recovery)
                read = 'tools_current' if kind == 'task' else 'message_current'
                method = owner.begin_tools if kind == 'task' else owner.message_begin_tools
                with patch.object(owner, read, return_value=current), \
                        patch('native_tool_returns.not_dispatched') as record:
                    with self.assertRaises(RecoveryConflict):
                        method(identity, calls)
                    record.assert_not_called()

    def test_failed_inference_can_release_verified_progress_for_recovery(self):
        self.task['execution']['state'] = 'active'
        identity = {'task_id': 'stable-task', 'team_id': 'team', **{
            key: self.task['execution'][key] for key in ('process_id', 'instance_id', 'generation')}}
        self.assertTrue(self.recovery.release_failed_turn(identity))
        payload = self.request.call_args.args[2]
        self.assertEqual(payload['action'], 'release')
        self.assertEqual(payload['checkpoint']['completed_steps'], ['one'])
        self.assertEqual(payload['checkpoint']['version'], 4)

    def test_failed_inference_does_not_release_uncertain_tools_or_saved_replies(self):
        identity = {'task_id': 'stable-task', 'team_id': 'team', **{
            key: self.task['execution'][key] for key in ('process_id', 'instance_id', 'generation')}}
        self.task['execution']['state'] = 'active'
        for operation in [{'id': 'write', 'state': 'started'}, {'id': 'write', 'state': 'unknown'}]:
            self.task['execution']['checkpoint']['operation'] = operation
            self.assertFalse(self.recovery.release_failed_turn(identity))
        self.task['execution']['checkpoint'].pop('operation')
        self.task['execution']['checkpoint']['result'] = {'key': 'saved-result'}
        self.assertFalse(self.recovery.release_failed_turn(identity))
        self.assertTrue(all(call.args[0] == 'GET' for call in self.request.call_args_list))

    def test_session_cache_requires_harness_version_and_expiry(self):
        checkpoint = self.task["execution"]["checkpoint"]
        session = {"runtime": "codex", "checkpoint_digest": self.recovery.digest(checkpoint), "expires_at": 100}
        self.assertTrue(self.recovery.session_usable(session, self.task, "codex", now=99))
        self.assertFalse(self.recovery.session_usable(session, self.task, "hermes", now=99))
        self.assertFalse(self.recovery.session_usable(session, self.task, "codex", now=100))
        self.task["execution"]["checkpoint"]["version"] = 4
        self.assertFalse(self.recovery.session_usable(session, self.task, "codex", now=99))
        self.assertFalse(self.recovery.session_usable(None, self.task, "codex", now=99))

    def test_reclaimed_delivery_clears_only_its_activity(self):
        self.request.return_value = {"task": self.task}
        with patch("task_recovery.worker_activity.record") as activity:
            self.task["execution"]["checkpoint"]["delivery"] = "pending"
            self.recovery.claim(self.snapshot, self.snapshot["tasks"][0])
            activity.assert_called_once_with("task:stable-task", True)
            activity.reset_mock()
            self.task["execution"]["checkpoint"]["delivery"] = "delivered"
            self.recovery.claim(self.snapshot, self.snapshot["tasks"][0])
            activity.assert_called_once_with("task:stable-task", False)

    def test_claim_uses_team_and_stable_task_not_project(self):
        self.request.return_value = {'task': self.task}
        self.recovery.claim(self.snapshot, self.snapshot["tasks"][0])
        args = self.request.call_args.args
        self.assertEqual(args[:2], ("POST", "tasks/stable-task/execution?team=team"))
        self.assertEqual(args[2]["process_id"], "actual-start")
        self.assertEqual(args[3], "read-version")

    def test_checkpoint_rereads_only_metadata_cas_conflicts(self):
        identity = {**self.task["execution"], "task_id": "stable-task", "team_id": "team"}
        digest = self.recovery.digest(self.task["execution"]["checkpoint"])
        posts = []
        reads = []
        def request(method, path, body=None, etag=None):
            if method == "GET":
                reads.append(path)
                return copy.deepcopy(self.snapshot)
            posts.append((body, etag))
            if len(posts) == 1:
                self.snapshot["tasks"][0]["etag"] = "amended-version"
                self.task["spec"] = "Leader supplement, same execution"
                raise MetadataConflict("metadata race")
            return {"checkpoint": body["checkpoint"]}
        self.recovery.request = request
        result = self.recovery.checkpoint("stable-task", "team", {"version": 4},
            expected_identity=identity, expected_digest=digest, snapshot=copy.deepcopy(self.snapshot))
        self.assertEqual(result["checkpoint"], {"version": 4})
        self.assertEqual([etag for _, etag in posts], ["read-version", "amended-version"])
        self.assertEqual(posts[0][0], posts[1][0])
        self.assertEqual(reads, ["tasks/recoverable?task_id=stable-task&team=team"])

    def test_checkpoint_conflict_cannot_reuse_snapshot_after_reassignment_or_progress(self):
        for change in ("generation", "process_id", "checkpoint"):
            with self.subTest(change=change):
                fresh = copy.deepcopy(self.snapshot)
                execution = fresh["tasks"][0]["task"]["execution"]
                execution[change] = {"generation": 3, "process_id": "other", "checkpoint": {"version": 4}}[change]
                request = Mock(side_effect=[MetadataConflict("metadata race"), fresh])
                with self.assertRaises(RecoveryConflict):
                    Recovery(request=request).checkpoint("stable-task", "team", {"version": 4},
                                                         snapshot=copy.deepcopy(self.snapshot))
                self.assertEqual([c.args[0] for c in request.call_args_list], ["POST", "GET"])

    def test_checkpoint_lost_response_reads_back_exact_commit_without_repeating_write(self):
        for change in ("none", "checkpoint", "generation", "process", "missing"):
            with self.subTest(change=change):
                snapshot = copy.deepcopy(self.snapshot)
                expected = {"version": 4, "operation": {"id": "native-call", "state": "started"}}
                posts = []
                reads = []
                def request(method, path, body=None, etag=None):
                    if method == "GET":
                        reads.append(path)
                        return copy.deepcopy(snapshot)
                    posts.append(body)
                    execution = snapshot["tasks"][0]["task"]["execution"]
                    execution["checkpoint"] = copy.deepcopy(body["checkpoint"])
                    if change == "checkpoint":
                        execution["checkpoint"]["version"] += 1
                    if change == "generation":
                        execution["generation"] += 1
                    if change == "process":
                        execution["process_id"] = "successor"
                    if change == "missing":
                        snapshot["tasks"] = []
                    raise RecoveryUnavailable("response lost after commit")
                recovery = Recovery(request=request)
                if change == "none":
                    result = recovery.checkpoint("stable-task", "team", expected, snapshot=copy.deepcopy(self.snapshot))
                    self.assertEqual(result["execution"]["checkpoint"], expected)
                    self.assertTrue(result["idempotent_hit"])
                else:
                    with self.assertRaises(RecoveryUnavailable):
                        recovery.checkpoint("stable-task", "team", expected, snapshot=copy.deepcopy(self.snapshot))
                self.assertEqual(reads, ["tasks/recoverable?task_id=stable-task&team=team"])
                self.assertEqual(len(posts), 1, "read-back must not replay the write or native tool")

    def test_released_execution_cannot_confirm_a_normal_checkpoint_with_identical_progress(self):
        progress = {**self.task["execution"]["checkpoint"], "version": 4}
        confirmed = copy.deepcopy(self.snapshot)
        confirmed["tasks"][0]["task"]["execution"].update(state="released", checkpoint=progress)
        request = Mock(side_effect=[self.snapshot, RecoveryUnavailable("lost"), confirmed])
        with self.assertRaises(RecoveryUnavailable):
            Recovery(request=request).checkpoint("stable-task", "team", progress)

    def test_lost_release_response_requires_matching_owner_progress_and_state(self):
        self.task["execution"]["state"] = "active"
        identity = {**self.task["execution"], "task_id": "stable-task", "team_id": "team"}
        for change in ("active", "reclaimed", "process", "instance", "controller", "team", "progress", "unavailable"):
            with self.subTest(change=change), patch("worker_activity.record") as record:
                confirmed = copy.deepcopy(self.snapshot)
                entry = confirmed["tasks"][0]
                execution = entry["task"]["execution"]
                execution["state"] = "released"
                execution["checkpoint"]["version"] += 1
                if change == "active":
                    execution["state"] = "active"
                elif change == "reclaimed":
                    execution["generation"] += 1
                elif change == "process":
                    execution["process_id"] = "other"
                elif change == "instance":
                    execution["instance_id"] = "other"
                elif change == "controller":
                    confirmed["instance_id"] = "other"
                elif change == "team":
                    entry["team_id"] = "other"
                elif change == "progress":
                    execution["checkpoint"]["completed_steps"] = ["different"]
                elif change == "unavailable":
                    confirmed = RecoveryUnavailable("read failed")
                request = Mock(side_effect=[self.snapshot, self.snapshot, RecoveryUnavailable("lost"), confirmed])
                with self.assertRaises(RecoveryUnavailable):
                    Recovery(request=request).release_failed_turn(identity)
                self.assertEqual([call.args[0] for call in request.call_args_list], ["GET", "GET", "POST", "GET"])
                record.assert_not_called()

    def test_message_checkpoint_lost_response_uses_same_exact_readback_rule(self):
        from worker_matrix_state import WorkerMatrix
        for change in ("none", "checkpoint", "generation", "process", "runtime", "instance"):
            with self.subTest(change=change):
                entry = {"runtime": "hermes", "instance_id": "container/started-at", "etag": "old",
                         "execution": copy.deepcopy(self.task["execution"])}
                initial = copy.deepcopy(entry)
                expected = {"version": 4, "operation": {"id": "native-call", "state": "started"}}
                posts = []
                def request(method, path, body=None, etag=None):
                    if method == "GET":
                        return copy.deepcopy(entry)
                    posts.append(body)
                    entry["execution"]["checkpoint"] = copy.deepcopy(expected)
                    if change == "checkpoint":
                        entry["execution"]["checkpoint"]["version"] += 1
                    if change == "generation":
                        entry["execution"]["generation"] += 1
                    if change == "process":
                        entry["execution"]["process_id"] = "successor"
                    if change == "runtime":
                        entry["runtime"] = "codex"
                    if change == "instance":
                        entry["instance_id"] = "replacement"
                    raise RecoveryUnavailable("response lost after commit")
                matrix = WorkerMatrix("hermes", recovery=Recovery(request=request))
                if change == "none":
                    result = matrix._message_update("event", initial, "checkpoint", expected)
                    self.assertEqual(result["execution"]["checkpoint"], expected)
                else:
                    with self.assertRaises(RecoveryUnavailable):
                        matrix._message_update("event", initial, "checkpoint", expected)
                self.assertEqual(len(posts), 1)

    def test_commit_readback_ignores_only_server_owned_shape(self):
        proposed = {"version": 4, "operation": {"id": "one", "state": "started"}}
        committed = {**copy.deepcopy(proposed), "saved_at": "server time", "completed_steps": None,
                     "remaining_steps": None, "artifacts": None}
        self.assertTrue(Recovery.checkpoint_committed(committed, proposed))
        for key, value in (("version", 5), ("operation", {"id": "other", "state": "started"}),
                           ("completed_steps", ["unexpected"]), ("artifacts", [{"key": "other"}]),
                           ("result", {"key": "unexpected"})):
            with self.subTest(key=key):
                self.assertFalse(Recovery.checkpoint_committed({**committed, key: value}, proposed))

    def test_real_http_lost_checkpoint_response_continues_without_replaying_tool(self):
        for response in (None, b"", b'{"task":', b'{"task":"\xff"}'):
            with self.subTest(response=response):
                self._check_lost_checkpoint_response(response)

    def test_real_http_lost_release_response_confirms_progress_without_replaying_release(self):
        for response in (None, b'{"task":'):
            with self.subTest(response=response):
                self._check_lost_checkpoint_response(response, release=True)

    def _check_lost_checkpoint_response(self, response, *, release=False):
        import http.server
        import socket
        import threading
        import json
        snapshot = copy.deepcopy(self.snapshot)
        snapshot["tasks"][0]["task"]["execution"]["state"] = "active"
        methods = []
        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass
            def reply(self, body):
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def do_GET(self):
                methods.append("GET")
                self.reply(json.dumps(snapshot).encode())
            def do_POST(self):
                methods.append("POST")
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                committed = body["checkpoint"]
                committed["saved_at"] = "2026-11-28T06:00:00Z"
                for field in ("completed_steps", "remaining_steps", "artifacts"):
                    committed.setdefault(field, None)
                execution = snapshot["tasks"][0]["task"]["execution"]
                execution["checkpoint"] = committed
                if body["action"] == "release":
                    execution["state"] = "released"
                if response is None:
                    self.connection.shutdown(socket.SHUT_RDWR)
                    self.connection.close()
                else:
                    self.reply(response)
        with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
            thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
            thread.start()
            try:
                with patch.dict(os.environ, {"AGENTTEAMS_CONTROLLER_URL":
                        "http://127.0.0.1:" + str(server.server_port)}), \
                        patch("task_recovery.Path.read_text", return_value="fixture-token"):
                    recovery = Recovery()
                    identity = {**self.task["execution"], "task_id": "stable-task", "team_id": "team"}
                    execution = snapshot["tasks"][0]["task"]["execution"]
                    if release:
                        with patch("worker_activity.record") as record:
                            self.assertTrue(recovery.release_failed_turn(identity))
                            record.assert_called_once_with("task:stable-task", False)
                        self.assertEqual(execution["state"], "released")
                        self.assertEqual(execution["checkpoint"]["completed_steps"], ["one"])
                    else:
                        operation = recovery.begin_tools(identity, [{"id": "call-one", "name": "fixture", "arguments": {}}])
                        self.assertEqual(operation, execution["checkpoint"]["operation"]["id"])
                    self.assertEqual(methods[methods.index("POST"):], ["POST", "GET"])
            finally:
                server.shutdown()
                thread.join()

    def test_metadata_retry_preserves_execution_fences_and_is_bounded(self):
        for change in ("checkpoint", "generation", "process", "repeat", "unavailable"):
            with self.subTest(change=change):
                snapshot = copy.deepcopy(self.snapshot)
                posts = []
                def request(method, path, body=None, etag=None):
                    if method == "GET":
                        return copy.deepcopy(snapshot)
                    posts.append(body)
                    execution = snapshot["tasks"][0]["task"]["execution"]
                    if change == "checkpoint":
                        execution["checkpoint"]["version"] += 1
                    if change == "generation":
                        execution["generation"] += 1
                    if change == "process":
                        execution["process_id"] = "successor"
                    if change == "unavailable":
                        raise RecoveryUnavailable("write outcome unknown")
                    raise MetadataConflict("metadata race")
                recovery = Recovery(request=request)
                with self.assertRaises(RecoveryUnavailable if change == "unavailable" else RecoveryConflict):
                    recovery.checkpoint("stable-task", "team", {"version": 4})
                self.assertEqual(len(posts), 2 if change == "repeat" else 1)

    def test_only_structured_metadata_conflicts_are_retryable(self):
        cases = [(409, b'{"code":"conflict"}', MetadataConflict),
                 (412, b'{"code":"conflict"}', MetadataConflict),
                 (409, b'{"error":"ownership changed"}', RecoveryConflict),
                 (403, b'{"code":"conflict"}', RecoveryConflict)]
        for status, body, expected in cases:
            with self.subTest(status=status, body=body), patch.dict(os.environ, {
                    "AGENTTEAMS_CONTROLLER_URL": "http://controller"}), \
                    patch("task_recovery.Path.read_text", return_value="worker-token"), \
                    patch("task_recovery.urllib.request.urlopen", side_effect=urllib.error.HTTPError(
                        "http://controller", status, "Conflict", {}, io.BytesIO(body))):
                with self.assertRaises(expected) as error:
                    Recovery()._request("POST", "tasks/task/execution", {})
                self.assertIs(type(error.exception), expected)

    def test_stale_process_cannot_commit_to_new_container(self):
        self.snapshot["instance_id"] = "replacement/started-at"
        with self.assertRaises(RecoveryConflict):
            self.recovery.checkpoint("stable-task", "team", {"version": 4})
        self.assertEqual(self.request.call_count, 1)

    def test_cancelled_or_reassigned_task_cannot_commit(self):
        self.snapshot["tasks"] = []
        with self.assertRaises(RecoveryConflict):
            self.recovery.checkpoint("stable-task", "team", {"version": 4})
        self.assertEqual(self.request.call_count, 1)

    def test_reply_upload_precedes_checkpoint_and_retains_step_progress(self):
        calls = []
        def request(method, path, *args):
            if method == "GET":
                return self.snapshot
            calls.append("checkpoint")
            return args[0]
        self.recovery.request = request
        with patch.dict(os.environ, {"AGENTTEAMS_STORAGE_PREFIX": "alias/bucket"}), patch("task_recovery.subprocess.run", side_effect=lambda *a, **k: calls.append("upload")) as upload:
            result = self.recovery.save_reply("stable-task", "team", "Saved answer")
        self.assertEqual(calls, ["upload", "checkpoint"])
        cp = result["checkpoint"]
        self.assertEqual(cp["completed_steps"], ["one"])
        self.assertEqual(cp["version"], 4)
        self.assertEqual(cp["delivery"], "pending")
        self.assertTrue(cp["reply_txn"].startswith("task-reply:"))
        self.assertEqual(upload.call_args.kwargs["input"], b"Saved answer")

    def test_late_final_cannot_restart_released_work(self):
        self.task["execution"]["state"] = "released"
        with patch.object(self.recovery, "claim", side_effect=AssertionError("unexpected restart")), \
                self.assertRaises(RecoveryConflict):
            self.recovery.prepare_reply("stable-task", "team", "late answer")

    def test_native_reply_cannot_follow_a_same_process_reclaim(self):
        # A claim of released work advances the generation without changing
        # the process, instance or checkpoint. The old callback already passed owned().
        self.task["execution"]["state"] = "released"
        fresh = copy.deepcopy(self.snapshot)
        fresh["tasks"][0]["etag"] = "reclaimed"
        fresh["tasks"][0]["task"]["execution"].update(state="active", generation=3)
        with patch("task_recovery.subprocess.run") as upload:
            self._assert_stale_callback(fresh, "prepare_reply", text="late answer")
        upload.assert_not_called()

    def test_delivery_cannot_acknowledge_a_newer_pending_reply(self):
        self.task["execution"]["state"] = "active"
        cp = self.task["execution"]["checkpoint"]
        cp.update(delivery="pending", reply_txn="old", result={"key": "old.txt"})
        fresh = copy.deepcopy(self.snapshot)
        fresh["tasks"][0]["etag"] = "another-reply"
        # Another callback acknowledged v3 and saved the next progress reply.
        fresh["tasks"][0]["task"]["execution"]["checkpoint"].update(
            version=5, reply_txn="new", result={"key": "new.txt"})
        self._assert_stale_callback(fresh, "delivered", event_id="$old")

    def _assert_stale_callback(self, fresh, action, **fields):
        import task_recovery_rpc as rpc
        identity = {"task_id": "stable-task", "team_id": "team", "generation": 2,
                    "instance_id": self.snapshot["instance_id"]}

        def read(method, path, *args):
            self.assertEqual(method, "GET", "a stale callback must not write the replacement checkpoint")
            return self.snapshot if self.request.call_count == 1 else fresh

        self.request.side_effect = read
        with patch.object(rpc, "enabled", return_value=True), \
                patch.object(rpc, "Recovery", return_value=self.recovery), \
                patch.dict(os.environ, {"AGENTTEAMS_STORAGE_PREFIX": "alias/bucket"}), \
                self.assertRaises(RecoveryConflict):
            rpc.execute({"action": action, "identity": identity, **fields})

    def test_reclaim_during_reply_upload_prevents_checkpoint_write(self):
        self.task["execution"]["state"] = "active"
        fresh = copy.deepcopy(self.snapshot)
        fresh["tasks"][0]["etag"] = "reclaimed"
        execution = fresh["tasks"][0]["task"]["execution"]
        execution["generation"] += 1
        execution["checkpoint"]["version"] += 1  # release, then reclaim
        self.request.side_effect = [self.snapshot, fresh, fresh]
        with patch.dict(os.environ, {"AGENTTEAMS_STORAGE_PREFIX": "alias/bucket"}), \
                patch("task_recovery.subprocess.run") as upload, self.assertRaises(RecoveryConflict):
            self.recovery.save_reply("stable-task", "team", "late answer")
        upload.assert_called_once()
        self.assertTrue(all(call.args[0] == "GET" for call in self.request.call_args_list))

    def test_delivery_only_reuses_saved_transaction_and_result(self):
        cp = self.task["execution"]["checkpoint"]
        cp.update(result={"key": "saved.txt", "sha256": "a"*64, "size": 12}, delivery="pending", reply_txn="stable-reply")
        original = copy.deepcopy(cp)
        self.recovery.delivered("stable-task", "team", "$sent")
        sent = self.request.call_args.args[2]["checkpoint"]
        self.assertEqual(sent["result"], original["result"])
        self.assertEqual(sent["reply_txn"], "stable-reply")
        self.assertEqual(sent["delivery"], "delivered")
        self.assertEqual(sent["reply_event"], "$sent")

    def test_delivered_progress_allows_next_reply_but_pending_and_submitted_do_not(self):
        cp = self.task["execution"]["checkpoint"]
        cp.update(result={"key": "progress.txt"}, delivery="delivered", reply_txn="progress", reply_event="$progress")
        with patch.dict(os.environ, {"AGENTTEAMS_STORAGE_PREFIX": "alias/bucket"}), patch("task_recovery.subprocess.run"):
            self.recovery.save_reply("stable-task", "team", "Step two done")
        saved = self.request.call_args.args[2]["checkpoint"]
        self.assertEqual(saved["remaining_steps"], ["two", "three"])
        self.assertNotIn("reply_event", saved)
        self.assertNotEqual(saved["reply_txn"], "progress")
        for status, delivery in (("in_progress", "pending"), ("submitted", "delivered")):
            self.task["status"] = status
            cp["delivery"] = delivery
            self.request.reset_mock()
            with patch("task_recovery.subprocess.run") as upload, self.assertRaises(RecoveryConflict):
                self.recovery.save_reply("stable-task", "team", "Do not replace")
            upload.assert_not_called()

    def test_interrupted_turn_leaves_saved_progress_available_to_the_next_start(self):
        cp = self.task["execution"]["checkpoint"]
        cp.update(result={"key": "progress.txt"}, delivery="delivered", reply_txn="progress", reply_event="$progress")
        before = copy.deepcopy(self.task)
        self.recovery.interrupted("stable-task", "team")
        self.assertEqual(self.task, before)
        self.request.assert_not_called()

    def test_combined_review_receipt_suppresses_a_second_worker_message(self):
        self.task.update(status="submitted", result_path="report.md")
        result = copy.deepcopy(self.task)
        result["execution"]["checkpoint"].update(delivery="delivered", reply_event="$combined")
        claimed = {"task": result, "execution": result["execution"], "saved_result": "Saved report"}
        self.request.side_effect = [self.snapshot, claimed]
        with patch.object(self.recovery, "save_reply") as upload:
            saved, body = self.recovery.prepare_reply("stable-task", "team", "Later callback")
            self.assertEqual(saved["execution"]["checkpoint"]["reply_event"], "$combined")
            self.assertEqual(body, "")
            upload.assert_not_called()

    def test_native_callback_reclaims_only_its_process_and_delivers_saved_submission(self):
        self.task.update(status="submitted")
        self.task["execution"]["state"] = "released"
        claimed = {"task": self.task, "execution": {"checkpoint": {"delivery": "pending"}}, "saved_result": "Persisted report"}
        with patch.object(self.recovery, "claim", return_value=claimed) as claim, patch.object(self.recovery, "save_reply") as upload:
            saved, body = self.recovery.prepare_reply("stable-task", "team", "Local native final answer")
            self.assertEqual(saved, claimed)
            self.assertEqual(body, "Persisted report")
            claim.assert_called_once()
            upload.assert_not_called()
        self.snapshot["instance_id"] = "replacement-start"
        with patch.object(self.recovery, "claim") as claim, self.assertRaises(RecoveryConflict):
            self.recovery.prepare_reply("stable-task", "team", "Stale answer")
        claim.assert_not_called()

    def test_reply_reclaims_after_metadata_only_conflict(self):
        self.task.update(status="submitted", result_path="report.md")
        fresh = copy.deepcopy(self.snapshot)
        fresh["tasks"][0]["etag"] = "fresh"
        claimed = {"execution": {"checkpoint": {"delivery": "pending"}}, "saved_result": "saved"}
        self.request.side_effect = [self.snapshot, fresh]
        with patch.object(self.recovery, "claim", side_effect=[MetadataConflict("race"), claimed]) as claim:
            self.assertEqual(self.recovery.prepare_reply("stable-task", "team", "local"), (claimed, "saved"))
            self.assertEqual(claim.call_args.args[1]["etag"], "fresh")
            self.assertEqual([c.args for c in self.request.call_args_list],
                             [("GET", "tasks/recoverable?task_id=stable-task&team=team")] * 2)

    def test_reply_does_not_reclaim_replaced_execution_after_metadata_conflict(self):
        self.task.update(status="submitted", result_path="report.md")
        fresh = copy.deepcopy(self.snapshot)
        fresh["tasks"][0]["task"]["execution"]["generation"] += 1
        self.request.side_effect = [self.snapshot, fresh]
        with patch.object(self.recovery, "claim", side_effect=MetadataConflict("race")) as claim:
            with self.assertRaises(RecoveryConflict):
                self.recovery.prepare_reply("stable-task", "team", "local")
            claim.assert_called_once()

    def test_interruption_after_durable_submission_keeps_delivery_recoverable(self):
        self.task.update(status="submitted", result_path="shared/tasks/stable-task/result.md")
        before = copy.deepcopy(self.task)
        self.recovery.interrupted("stable-task", "team")
        self.assertEqual(self.task, before)
        self.request.assert_not_called()

    def test_active_submitted_callback_saves_its_answer_before_delivery_claim(self):
        self.task.update(status="submitted")
        self.task["execution"]["state"] = "active"
        with patch.object(self.recovery, "claim", side_effect=RecoveryConflict("no submitted report")) as claim, patch.object(self.recovery, "save_reply", return_value={"saved": True}) as save:
            saved, body = self.recovery.prepare_reply("stable-task", "team", "Native final answer")
        self.assertEqual((saved, body), ({"saved": True}, "Native final answer"))
        save.assert_called_once_with("stable-task", "team", "Native final answer", task=self.task)
        claim.assert_not_called()

    def test_active_submitted_callback_prefers_authoritative_report_over_native_text(self):
        self.task.update(status="submitted", result_path="shared/tasks/stable-task/result.md")
        self.task["execution"]["state"] = "active"
        claimed = {"task": self.task, "execution": {"checkpoint": {"delivery": "pending"}}, "saved_result": "Authoritative report"}
        with patch.object(self.recovery, "claim", return_value=claimed) as claim, patch.object(self.recovery, "save_reply") as save:
            saved, body = self.recovery.prepare_reply("stable-task", "team", "Stale native summary")
        self.assertEqual((saved, body), (claimed, "Authoritative report"))
        claim.assert_called_once()
        save.assert_not_called()

    def test_completed_callback_recovers_the_accepted_report(self):
        self.task.update(status="completed", result_path="shared/tasks/stable-task/result.md")
        claimed = {"task": self.task, "execution": {"checkpoint": {"delivery": "pending"}}, "saved_result": "Accepted report"}
        with patch.object(self.recovery, "claim", return_value=claimed) as claim, patch.object(self.recovery, "save_reply") as save:
            result = self.recovery.prepare_reply("stable-task", "team", "Stale native summary")
        self.assertEqual(result, (claimed, "Accepted report"))
        claim.assert_called_once()
        save.assert_not_called()



    def test_resume_uses_only_common_protocol(self):
        managed = {**self.task, 'task_plan_id': 'current-plan'}
        self.assertIn('common task protocol', Recovery.resume_text(managed))
        self.assertIn('Check prior receipts', Recovery.resume_text(managed))
        self.assertNotIn('taskflow.checkpoint_task', Recovery.resume_text(managed))
        self.assertEqual(Recovery.resume_text(managed), Recovery.resume_text(self.task))

    def test_managed_resume_keeps_business_progress_without_repeating_control_snapshots(self):
        import json
        task = copy.deepcopy(self.task)
        task.update(task_plan_id='plan', team_id='team', spec='repeated whole requirement',
                    history=[{'summary': 'old whole result'}])
        checkpoint = task['execution']['checkpoint']
        checkpoint['completed_steps'].append('tools:internal-verified-call')
        checkpoint.update(operation={'state': 'verified', 'result': 'internal tool snapshot'},
                          artifacts={'report': {'content': 'whole report snapshot'}},
                          result='saved final result', reply_txn='internal delivery transaction',
                          delivery='delivered')
        before = copy.deepcopy(task)
        text = Recovery.resume_text(task)
        payload = json.loads(text.split('\n')[-1])
        self.assertEqual(payload, {'task_id': 'stable-task', 'team_id': 'team', 'status': 'in_progress',
            'progress': {'completed_steps': ['one'], 'remaining_steps': ['two', 'three']}})
        self.assertEqual(task, before, 'model projection must preserve authoritative recovery evidence')
        for duplicate in ['internal tool snapshot', 'whole report snapshot', 'saved final result',
                          'internal delivery transaction', 'repeated whole requirement', 'old whole result']:
            self.assertNotIn(duplicate, text)

    def test_managed_resume_accepts_controller_null_step_lists(self):
        import json
        task = copy.deepcopy(self.task)
        task['task_plan_id'] = 'plan'
        for completed, remaining in ((None, None), (['one'], None), (None, ['two'])):
            with self.subTest(completed=completed, remaining=remaining):
                task['execution']['checkpoint'].update(completed_steps=completed, remaining_steps=remaining)
                before = copy.deepcopy(task)
                payload = json.loads(Recovery.resume_text(task).split('\n')[-1])
                self.assertEqual(payload.get('progress', {}), {
                    key: value for key, value in {'completed_steps': completed, 'remaining_steps': remaining}.items()
                    if value})
                self.assertEqual(task, before)

    def test_waiting_task_is_not_automatically_resumed_but_current_turn_can_checkpoint(self):
        self.task['session_state'] = 'waiting_user'
        self.assertEqual(self.recovery.discover()['tasks'], [])
        self.assertEqual(self.recovery.current('stable-task', 'team'), self.task)
        self.recovery.checkpoint('stable-task', 'team', {'version': 4})
        self.assertEqual(self.request.call_args.args[0], 'POST')

    def test_resume_carries_the_durable_human_decision_in_both_task_protocols(self):
        import json
        decision = {'confirmation_id': 'attention:stable-task:one', 'question': 'Which region?',
                    'options': [{'id': 'east', 'label': 'East'}], 'resolved': True,
                    'answer': {'event_id': '$answer', 'sender': '@human:test',
                               'responses': [{'id': 'decision', 'selected': ['east']}]}}
        self.task['attention'] = [decision, {'question': 'Unanswered'}]
        for managed in (False, True):
            task = {**self.task, **({'task_plan_id': 'plan'} if managed else {})}
            payload = json.loads(Recovery.resume_text(task).split('\n')[-1])
            self.assertEqual(payload['human_decisions'], [decision])


if __name__ == "__main__":
    unittest.main()
