"""The same operation contract fences both native Task and Matrix tools."""
import copy
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'shared/lib'))
from task_recovery import Recovery, RecoveryConflict
import task_operation as operation
import task_recovery_rpc as rpc


class OperationTest(unittest.TestCase):
    def setUp(self):
        self.identity = dict(task_id='T', team_id='team', generation=2, instance_id='instance', process_id='process')
        self.task = {'task_id': 'T', 'status': 'in_progress', 'execution': {
            **{key: self.identity[key] for key in ('generation', 'instance_id', 'process_id')}, 'state': 'active',
            'checkpoint': {'version': 3, 'completed_steps': ['earlier']}}}
        self.calls = [{'id': 'call-1', 'name': 'exec', 'arguments': {'command': 'private-command'}}]
        self.results = [{'id': 'call-1', 'content': [{'type': 'text', 'text': 'confirmed output'}]}]
        self.addCleanup(patch.stopall)
        patch.dict(os.environ, AGENTTEAMS_PROCESS_ID='process', AGENTTEAMS_STORAGE_PREFIX='storage').start()
        self.writes = []
        self.request = Mock(side_effect=self.transport)
        self.recovery = Recovery(request=self.request)

    def transport(self, method, path, body=None, etag=None, **kwargs):
        if method == 'GET':
            return {'instance_id': 'instance', 'tasks': [{'task': copy.deepcopy(self.task), 'team_id': 'team', 'etag': 'etag'}]}
        self.assertEqual(etag, 'etag')
        self.writes.append(copy.deepcopy(body['checkpoint']))
        self.task['execution']['checkpoint'] = copy.deepcopy(body['checkpoint'])
        self.task['execution']['state'] = 'needs_verification' if body['checkpoint'].get('operation', {}).get('state') in {'started', 'unknown'} else 'active'
        return copy.deepcopy(self.task)

    def test_native_start_is_durable_before_execution_and_contains_only_argument_digest(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        self.assertEqual(self.writes[0]['operation']['state'], 'started')
        self.assertEqual(self.writes[0]['operation']['id'], op)
        self.assertNotIn('private-command', self.writes[0]['operation']['evidence'])
        with self.assertRaisesRegex(RecoveryConflict, 'unconfirmed'):
            self.recovery.begin_tools(self.identity, self.calls)
        self.assertEqual(len(self.writes), 1)

    def test_same_verified_return_is_an_idempotent_success_not_a_failed_retry(self):
        from types import SimpleNamespace
        op = self.recovery.begin_tools(self.identity, self.calls)
        saved = []
        def storage(command, **kwargs):
            if command[1] == 'pipe': saved.append(kwargs['input'])
            return SimpleNamespace(stdout=saved[-1])
        with patch('task_recovery.subprocess.run', side_effect=storage):
            self.recovery.finish_tools(self.identity, op, self.results)
            repeated = self.recovery.finish_tools(self.identity, op, self.results)
        self.assertTrue(repeated['idempotent_hit'])
        self.assertEqual(len(saved), 1)
        self.assertEqual(len(self.writes), 2, 'the duplicate return must not create a new checkpoint')

    def test_verified_operation_with_different_return_is_not_an_idempotent_hit(self):
        from types import SimpleNamespace
        op = self.recovery.begin_tools(self.identity, self.calls)
        saved = []
        def storage(command, **kwargs):
            if command[1] == 'pipe': saved.append(kwargs['input'])
            return SimpleNamespace(stdout=saved[-1])
        with patch('task_recovery.subprocess.run', side_effect=storage):
            self.recovery.finish_tools(self.identity, op, self.results)
            with self.assertRaises(RecoveryConflict):
                self.recovery.finish_tools(self.identity, op, [{'id':'call-1','content':'different result'}])
        self.assertEqual(len(saved), 1)


    def test_checkpoint_and_native_return_redact_secret_tool_output(self):
        from types import SimpleNamespace
        from native_tool_returns import load
        secret = '0123456789abcdef' * 3
        results = [{'id': 'call-1', 'content': [{'type': 'text', 'text':
            'AGENTTEAMS_FS_SECRET_KEY=' + secret + '\nAGENTTEAMS_WORKER_NAME=deepworker'}]}]
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            saved = []
            def storage(command, **kwargs):
                if command[1] == 'pipe':
                    saved.append(kwargs['input'])
                return SimpleNamespace(stdout=saved[-1] if saved else b'')
            with patch('task_recovery.subprocess.run', side_effect=storage):
                self.recovery.finish_tools(self.identity, op, results)
                repeated = self.recovery.finish_tools(self.identity, op, results)
            stored = load(self.identity, op)['results']
        self.assertTrue(repeated['idempotent_hit'])
        self.assertEqual(len(saved), 1, 'the redacted checkpoint must replay idempotently')
        payload = json.loads(saved[0])
        self.assertNotIn(secret, saved[0].decode())
        self.assertIn('<redacted>', payload['results'][0]['content'][0]['text'])
        self.assertIn('AGENTTEAMS_WORKER_NAME=deepworker', payload['results'][0]['content'][0]['text'])
        self.assertEqual(payload['calls'][0]['arguments_sha256'], operation.Recovery.digest(self.calls[0]['arguments']))
        self.assertEqual(stored, payload['results'])

    def test_confirmed_return_survives_receipt_connection_failure_and_claim_settles_without_tool_replay(self):
        from native_tool_returns import load
        from task_recovery import RecoveryUnavailable
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            with patch.object(self.recovery, 'current', side_effect=RecoveryUnavailable('connection failed')):
                with self.assertRaises(RecoveryUnavailable):
                    self.recovery.finish_tools(self.identity, op, self.results)
            self.assertEqual(load(self.identity, op)['results'], self.results)
            claimed = {'task':copy.deepcopy(self.task), 'spec':'same task', 'saved_result':''}
            original = self.recovery.request
            def request(method, path, body=None, *args, **kwargs):
                if body and body.get('action') == 'claim':
                    return claimed
                return original(method, path, body, *args, **kwargs)
            with patch.object(self.recovery, 'request', side_effect=request), patch('task_recovery.subprocess.run'):
                result = self.recovery.claim({'instance_id':'instance'}, {'task':self.task,'team_id':'team','etag':'etag'})
            self.assertEqual(result['task']['execution']['checkpoint']['operation']['state'], 'verified')
            self.assertEqual(len(self.writes), 2, 'one begin, one verified return; no native body replay')

    def test_staged_confirmed_return_alone_does_not_admit_and_claim_settles_it_once(self):
        from native_tool_returns import load
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            self.recovery.stage_tools(self.identity, op, self.results)
            stored = load(self.identity, op)
            self.assertEqual(stored['results'], self.results)
            self.assertEqual(stored['artifacts'], [])
            self.assertEqual(self.task['execution']['state'], 'needs_verification')
            with self.assertRaisesRegex(RecoveryConflict, 'unconfirmed'):
                self.recovery.tools_current(self.identity)
            self.assertEqual(len(self.writes), 1, 'staging is evidence, not a verified checkpoint')
            claimed = {'task': copy.deepcopy(self.task), 'spec': 'same task', 'saved_result': ''}
            original = self.recovery.request
            def request(method, path, body=None, *args, **kwargs):
                if body and body.get('action') == 'claim':
                    return claimed
                return original(method, path, body, *args, **kwargs)
            with patch.object(self.recovery, 'request', side_effect=request), patch('task_recovery.subprocess.run') as upload:
                result = self.recovery.claim({'instance_id': 'instance'}, {'task': self.task, 'team_id': 'team', 'etag': 'etag'})
            self.assertEqual(result['task']['execution']['checkpoint']['operation']['state'], 'verified')
            self.assertEqual(result['task']['execution']['state'], 'active')
            self.assertEqual(len(self.writes), 2, 'one begin, one verified return; no native body replay')
            upload.assert_called_once()

    def test_claim_does_not_adopt_a_successor_after_verifying_a_return(self):
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            self.recovery.stage_tools(self.identity, op, self.results)
            entry = {'task': copy.deepcopy(self.task), 'team_id': 'team', 'etag': 'etag'}
            finish = self.recovery.finish_tools

            def finish_then_reclaim(*args, **kwargs):
                result = finish(*args, **kwargs)
                self.task['execution']['generation'] += 1
                return result

            def request(method, path, body=None, *args, **kwargs):
                if body and body.get('action') == 'claim':
                    return entry
                return self.transport(method, path, body, *args, **kwargs)

            with patch.object(self.recovery, 'request', side_effect=request), \
                    patch.object(self.recovery, 'finish_tools', side_effect=finish_then_reclaim), \
                    patch('task_recovery.subprocess.run') as upload, self.assertRaises(RecoveryConflict):
                self.recovery.claim({'instance_id': 'instance'}, entry)
            upload.assert_called_once()
            self.assertEqual(self.writes[-1]['operation']['state'], 'verified')

    def test_resume_independent_work_keeps_uncertainty_and_prevents_repeat(self):
        self.recovery.begin_tools(self.identity, self.calls)
        execution = self.task["execution"]
        execution["verification"] = {"attempts": 2, "replaced": True}
        def request(method, path, body=None, etag=None):
            if body["action"] == "resume_interrupted":
                self.assertEqual(etag, "new")
                execution["interrupted_operation"] = execution["checkpoint"].pop("operation")
                execution["state"] = "active"
            return {"task": copy.deepcopy(self.task), "etag": "new"}
        with patch.object(self.recovery, "request", side_effect=request), patch("native_tool_returns.load", return_value=None):
            result = self.recovery.claim({"instance_id": "instance"}, {"task": self.task, "team_id": "team", "etag": "etag"})
        self.assertEqual(result["task"]["execution"]["state"], "active")
        self.assertIn("Do not repeat", self.recovery.resume_text(result["task"]))
        with self.assertRaisesRegex(RecoveryConflict, "Interrupted action"):
            self.recovery.begin_tools(self.identity, [dict(self.calls[0], id="new-id")])
        self.recovery.begin_tools(self.identity, [dict(self.calls[0], arguments={"command": "inspect"})])

    def test_verification_backoff_does_not_hide_task_from_receipt_handler(self):
        execution = self.task["execution"]
        execution.update(state="needs_verification", checkpoint={"operation": {"id": "op"}},
                         verification={"operation": "op", "attempts": 1, "next": "2099-01-01T00:00:00Z"})
        self.assertFalse(self.recovery.discover()["tasks"])
        self.assertIsNotNone(self.recovery.current("T", "team"))
        execution["checkpoint"]["operation"]["id"] = "other"
        self.assertTrue(self.recovery.discover()["tasks"])

    def test_unknown_claim_reconciles_late_return_or_interrupted_read_only_batch(self):
        for mode in ('late', 'read', 'mixed', 'absent'):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as root, patch.dict(
                    os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
                calls = [dict(self.calls[0], read_only=mode in ('read', 'mixed'))]
                if mode == 'mixed':
                    calls.append(dict(self.calls[0], id='write'))
                op, cp = operation.begin(None, ['team', 'T'], calls)
                cp['operation']['state'] = 'unknown'
                self.task['execution'].update(state='needs_verification', checkpoint=cp)
                original = self.recovery.request
                def request(method, path, body=None, *args, **kwargs):
                    if body and body.get('action') == 'claim':
                        return {'task': copy.deepcopy(self.task)}
                    return original(method, path, body, *args, **kwargs)
                entry = {'task': self.task, 'team_id': 'team', 'etag': 'etag'}
                with patch.object(self.recovery, 'request', side_effect=request), patch('task_recovery.subprocess.run') as upload:
                    if mode == 'late':
                        self.assertEqual(self.recovery.claim({'instance_id': 'instance'}, entry)['task']['execution']['state'], 'needs_verification')
                        self.recovery.stage_tools(self.identity, op, self.results)
                    saved = self.recovery.claim({'instance_id': 'instance'}, entry)['task']['execution']
                    if mode in ('mixed', 'absent'):
                        self.assertEqual(saved['state'], 'needs_verification')
                        upload.assert_not_called()
                    else:
                        self.assertEqual(saved['state'], 'active')
                        self.assertEqual(saved['checkpoint']['completed_steps'], [op])
                        upload.assert_called_once()
                        self.assertIn(b'confirmed output' if mode == 'late' else b'Read interrupted', upload.call_args.kwargs['input'])

    def test_stage_tools_rejects_unknown_effect_without_clearing_the_fence(self):
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            with self.assertRaises(RecoveryConflict):
                self.recovery.stage_tools(self.identity, op, [dict(self.results[0], effect='unknown')])
            with self.assertRaisesRegex(RecoveryConflict, 'unconfirmed'):
                self.recovery.tools_current(self.identity)
            self.assertEqual(len(self.writes), 1)

    def test_not_dispatched_return_settles_a_committed_operation_without_running_a_tool(self):
        from native_tool_returns import load, not_dispatched
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op, checkpoint = operation.begin(None, ['team', 'T'], self.calls)
            self.task['execution']['checkpoint'] = checkpoint
            self.task['execution']['state'] = 'needs_verification'
            not_dispatched(self.identity, op, self.calls)
            with patch('task_recovery.subprocess.run'):
                result = self.recovery.finish_tools(self.identity, op, load(self.identity, op)['results'])
            self.assertEqual(result['execution']['checkpoint']['operation']['state'], 'verified')
            self.assertEqual(self.writes[-1]['operation']['state'], 'verified')

    def test_receipt_recovery_still_rejects_replaced_owner(self):
        from native_tool_returns import stage
        with tempfile.TemporaryDirectory() as root, patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=root + '/runtime.yaml'):
            op = self.recovery.begin_tools(self.identity, self.calls)
            stage(self.identity, op, self.results, artifacts=[])
            self.task['execution']['process_id'] = 'other'
            claimed = {'task':copy.deepcopy(self.task)}
            original = self.recovery.request
            def request(method, path, body=None, *args, **kwargs):
                if body and body.get('action') == 'claim': return claimed
                return original(method, path, body, *args, **kwargs)
            with patch.object(self.recovery, 'request', side_effect=request), patch('task_recovery.subprocess.run') as upload:
                with self.assertRaises(RecoveryConflict):
                    self.recovery.claim({'instance_id':'instance'}, {'task':self.task,'team_id':'team','etag':'etag'})
            upload.assert_not_called()

    def test_confirmed_receipt_bytes_are_saved_before_verified_checkpoint(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        def upload(*args, **kwargs):
            self.assertEqual(len(self.writes), 1)
            self.assertIn(b'confirmed output', kwargs['input'])
        with patch('task_recovery.subprocess.run', side_effect=upload) as saved:
            self.recovery.finish_tools(self.identity, op, self.results)
        saved.assert_called_once()
        self.assertEqual(self.writes[-1]['operation']['state'], 'verified')
        self.assertEqual(self.writes[-1]['completed_steps'], ['earlier', op])
        with self.assertRaisesRegex(RecoveryConflict, 'already completed'):
            self.recovery.begin_tools(self.identity, self.calls)

    def test_attention_tool_can_finish_but_waiting_task_cannot_start_another_tool(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        self.task['session_state'] = 'waiting_user'
        with patch('task_recovery.subprocess.run'):
            self.recovery.finish_tools(self.identity, op, self.results)
        with self.assertRaisesRegex(RecoveryConflict, 'human'):
            self.recovery.begin_tools(self.identity, [dict(self.calls[0], id='followup')])
        self.task['session_state'] = 'running'
        self.recovery.begin_tools(self.identity, [dict(self.calls[0], id='followup')])

    def test_unknown_or_mismatched_receipts_do_not_upload_or_clear_the_fence(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        for results in ([dict(self.results[0], effect='unknown')], [dict(self.results[0], effect='none')],
                        [], [dict(self.results[0], id='different')]):
            with self.subTest(results=results), patch('task_recovery.subprocess.run') as upload:
                with self.assertRaises(RecoveryConflict):
                    self.recovery.finish_tools(self.identity, op, results)
                upload.assert_not_called()
        self.assertEqual(self.task['execution']['checkpoint']['operation']['state'], 'started')

    def test_confirmed_native_error_receipt_remains_available_for_model_correction(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        with patch('task_recovery.subprocess.run'):
            self.recovery.finish_tools(self.identity, op, [dict(self.results[0], isError=True)])
        self.assertEqual(self.task['execution']['checkpoint']['operation']['state'], 'verified')

    def test_tool_error_outcomes_reuse_existing_receipt_fields(self):
        import json

        calls = [dict(self.calls[0], pre_effect_error_codes=['native_refused'])]
        op, checkpoint = operation.begin(None, self.identity, calls)
        returned = dict(self.results[0], status='error')
        rejected = dict(returned, effect='none', error_code='native_refused')
        for receipt in (self.results[0], returned, rejected):
            with self.subTest(receipt=receipt):
                payload = operation.result_bytes(checkpoint, op, [receipt])
                self.assertEqual(json.loads(payload)['results'], [receipt])
        for receipt in (dict(returned, effect='unknown'), dict(rejected, error_code='unverified')):
            with self.subTest(receipt=receipt), self.assertRaises(RecoveryConflict):
                operation.result_bytes(checkpoint, op, [receipt])

    def test_needs_verification_finishes_only_the_exact_owned_pending_operation(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        self.assertEqual(self.task['execution']['state'], 'needs_verification')
        with self.assertRaises(RecoveryConflict):
            self.recovery.tools_current(self.identity)
        with patch('task_recovery.subprocess.run') as upload:
            with self.assertRaises(RecoveryConflict):
                self.recovery.finish_tools(self.identity, 'different-operation', self.results)
            upload.assert_not_called()
            self.recovery.finish_tools(self.identity, op, self.results)
        self.assertEqual(self.recovery.tools_current(self.identity)['execution']['state'], 'active')

    def test_upload_failure_retains_started_operation(self):
        op = self.recovery.begin_tools(self.identity, self.calls)
        with patch('task_recovery.subprocess.run', side_effect=OSError('own fixture')):
            with self.assertRaises(OSError):
                self.recovery.finish_tools(self.identity, op, self.results)
        self.assertEqual(len(self.writes), 1)

    def test_checkpoint_fences_changed_ownership_and_concurrent_checkpoint(self):
        original = self.task['execution']['checkpoint']
        for changed in ('generation', 'instance_id', 'process_id'):
            identity = dict(self.identity, **{changed: 'replaced'})
            with self.subTest(changed=changed), self.assertRaises(RecoveryConflict):
                self.recovery.checkpoint('T', 'team', {'version': 4}, expected_identity=identity)
        self.task['execution']['checkpoint'] = {'version': 4}
        with self.assertRaisesRegex(RecoveryConflict, 'checkpoint changed'):
            self.recovery.checkpoint('T', 'team', {'version': 4}, expected_identity=self.identity,
                                     expected_digest=Recovery.digest(original))
        self.assertEqual(self.writes, [])

    def test_unknown_after_restart_requires_verification_not_replay(self):
        cp = {'version': 4, 'operation': {'id': 'old', 'state': 'unknown', 'evidence': ''}}
        self.task['execution']['checkpoint'] = cp
        with self.assertRaises(RecoveryConflict):
            self.recovery.begin_tools(self.identity, self.calls)
        self.assertEqual(self.writes, [])

    def test_native_rpc_dispatch_preserves_all_owned_identity_fields(self):
        with patch.object(rpc, 'enabled', return_value=True), patch.object(rpc, 'Recovery', return_value=self.recovery):
            op = rpc.execute(dict(action='begin_tools', identity=self.identity, calls=self.calls))
            with patch('task_recovery.subprocess.run'):
                rpc.execute(dict(action='finish_tools', identity=self.identity, operation_id=op, results=self.results))
        self.assertEqual(len(self.writes), 2)

    def test_duplicate_call_ids_and_malformed_batches_never_start(self):
        for calls in ([], self.calls * 2, [{'id': 'one', 'name': 'exec'}]):
            with self.subTest(calls=calls), self.assertRaises(RecoveryConflict):
                operation.begin({}, 'anchor', calls)


class NativePolicyTest(unittest.TestCase):
    def test_same_name_and_model_kind_cannot_delegate(self):
        for binding in (None, {'name': 'task'}, {'kind': 'task_protocol'},
                        {'origin': 'other.server', 'entrypoint': '/opt/agentteams/plugins/teamharness/mcp/common/task_native.py'},
                        {'origin': 'agentteams.common.task_native', 'entrypoint': '/tmp/other-task.py'}):
            with self.subTest(binding=binding):
                self.assertEqual(operation.tool_policy(binding)['mode'], 'journal')
        result = rpc.execute({'action': 'tool_policy', 'arguments': {'registration': {
            'origin': 'agentteams.common.task_native', 'entrypoint': '/opt/agentteams/plugins/teamharness/mcp/common/task_native.py'}}})
        self.assertEqual(result['mode'], 'journal')

    def test_fixed_native_registration_delegates_with_canonical_verification_on_unknown(self):
        registration = {'origin': 'agentteams.common.task_native',
                        'entrypoint': '/opt/agentteams/plugins/teamharness/mcp/common/task_native.py'}
        self.assertEqual(rpc.execute({'action': 'tool_policy', 'registration': registration}),
                         {'mode': 'delegate', 'unknown': 'verify_canonical_state'})


class OperationAdmissionTest(unittest.TestCase):
    setUp = OperationTest.setUp
    transport = OperationTest.transport

    def test_registered_pre_effect_error_requires_exact_code_and_call(self):
        calls = [dict(self.calls[0], pre_effect_error_codes=['NATIVE_PRECONDITION'])]
        op = self.recovery.begin_tools(self.identity, calls)
        result = dict(self.results[0], effect='none', status='error', error_code='NATIVE_PRECONDITION')
        with patch('task_recovery.subprocess.run') as upload:
            for invalid in (dict(result, id='different'), dict(result, error_code='unknown'),
                            dict(result, effect='unknown'), dict(result, status='success')):
                with self.assertRaises(RecoveryConflict):
                    self.recovery.finish_tools(self.identity, op, [invalid])
            upload.assert_not_called()
            self.recovery.finish_tools(self.identity, op, [result])
        self.assertEqual(self.recovery.tools_current(self.identity)['execution']['state'], 'active')

    def test_read_only_terminal_error_allows_followup_under_same_identity(self):
        calls = [dict(self.calls[0], read_only=True)]
        failed = [dict(self.results[0], effect='none', status='error')]
        op = self.recovery.begin_tools(self.identity, calls)
        with patch('task_recovery.subprocess.run'):
            self.recovery.finish_tools(self.identity, op, failed)
        self.assertEqual(self.recovery.tools_current(self.identity)['execution']['state'], 'active')
        self.recovery.begin_tools(self.identity, [dict(calls[0], id='followup')])

    def test_read_only_claim_inside_model_arguments_cannot_settle_error(self):
        calls = [dict(self.calls[0], arguments={'read_only': True})]
        op = self.recovery.begin_tools(self.identity, calls)
        with self.assertRaises(RecoveryConflict):
            self.recovery.finish_tools(self.identity, op,
                                       [dict(self.results[0], effect='none', status='error')])
    def test_generic_and_canonical_calls_share_the_same_post_restart_admission(self):
        with patch.object(rpc, 'enabled', return_value=True), patch.object(rpc, 'Recovery', return_value=self.recovery):
            self.assertEqual(rpc.execute(dict(action='admit_tools', identity=self.identity))['task']['task_id'], 'T')
            self.recovery.begin_tools(self.identity, self.calls)
            with self.assertRaisesRegex(RecoveryConflict, 'verification'):
                rpc.execute(dict(action='admit_tools', identity=self.identity))

    def test_delivery_only_and_unknown_never_enter_normal_inference(self):
        for checkpoint in ({'delivery': 'pending'}, {'operation': {'state': 'unknown'}},
                           {'operation': {'state': 'started'}}, {'operation': {'state': 'unexpected'}}):
            with self.subTest(checkpoint=checkpoint), self.assertRaises(RecoveryConflict):
                operation.admit(checkpoint)
        self.assertTrue(operation.admit({'operation': {'state': 'verified'}}))

    def test_three_confirmed_failures_do_not_block_the_task_or_an_alternative_tool(self):
        with patch('task_recovery.subprocess.run'):
            for attempt in range(3):
                call = dict(self.calls[0], id=f'failed-{attempt}', name='mcp__fixture__lookup')
                op = self.recovery.begin_tools(self.identity, [call])
                self.recovery.finish_tools(self.identity, op, [dict(id=call['id'], status='error', content='Returned service failure')])
                self.assertEqual(self.task['status'], 'in_progress')
                self.assertEqual(self.task['execution']['state'], 'active')
            alternative = dict(self.calls[0], id='alternative', name='mcp__other__search')
            self.recovery.begin_tools(self.identity, [alternative])
        self.assertFalse(any('/submit' in call.args[1] for call in self.request.call_args_list))
