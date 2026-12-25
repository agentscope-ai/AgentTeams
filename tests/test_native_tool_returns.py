"""Confirmed return staging never re-executes native tools or grants ownership."""
import json
import os
from pathlib import Path
import sys
import tempfile
import subprocess
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'shared/lib'))
from task_recovery import RecoveryConflict
from native_tool_returns import stage, load
from secret_redaction import redact_results, redact_text


class NativeReturnsTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.enterContext(patch.dict(os.environ, TEAMHARNESS_RUNTIME_CONFIG=self.directory.name + '/runtime.yaml'))
        self.identity = {'task_id':'task', 'team_id':'team', 'generation':2,
                         'process_id':'owner', 'instance_id':'instance'}
        self.operation = 'tools:' + 'a' * 64
        self.results = [{'id':'call', 'content':[{'type':'text', 'text':'original return'}]}]

    def test_committed_bytes_survive_reopen_and_cannot_be_replaced(self):
        stage(self.identity, self.operation, self.results, artifacts=[])
        record = load(self.identity, self.operation)
        self.assertEqual(record['results'], self.results)
        stage(self.identity, self.operation, self.results, artifacts=[])
        with self.assertRaisesRegex(RecoveryConflict, 'different'):
            stage(self.identity, self.operation, [{'id':'call','content':'changed'}], artifacts=[])
        self.assertEqual(load(self.identity, self.operation), record)
        path = next(Path(self.directory.name).rglob('*.json'))
        if os.name == 'posix':
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_current_owner_can_use_prior_return_only_for_the_same_scope_operation(self):
        stage(self.identity, self.operation, self.results, artifacts=[])
        new_owner = {**self.identity, 'generation':3, 'process_id':'replacement'}
        self.assertEqual(load(new_owner, self.operation)['results'], self.results)
        for change in [{'team_id':'foreign'}, {'task_id':'foreign'}, {'event_key':'foreign'}]:
            self.assertIsNone(load({**self.identity, **change}, self.operation))
        self.assertIsNone(load(self.identity, 'tools:' + 'b' * 64))
        with self.assertRaisesRegex(RecoveryConflict, 'generation'):
            load({**self.identity, 'generation':1}, self.operation)

    def test_message_scope_and_delivery_flag_are_retained(self):
        identity = {'event_key':'event', 'generation':1, 'instance_id':'i', 'process_id':'p'}
        stage(identity, self.operation, self.results, deliver_result=True)
        self.assertIs(load(identity, self.operation)['deliver_result'], True)
        self.assertIsNone(load({**identity,'event_key':'other'}, self.operation))

    def test_old_message_return_can_be_recovered_with_delivery_disabled(self):
        identity = {'event_key':'event', 'generation':1, 'instance_id':'i', 'process_id':'p'}
        stage(identity, self.operation, self.results)
        original = load(identity, self.operation)
        current = {**identity, 'generation':2, 'process_id':'replacement'}
        stage(current, self.operation, self.results, deliver_result=False)
        self.assertEqual(load(current, self.operation), original)
        with self.assertRaisesRegex(RecoveryConflict, 'different'):
            stage(current, self.operation, self.results, deliver_result=True)

    def test_old_task_return_without_artifacts_matches_an_empty_artifact_list(self):
        stage(self.identity, self.operation, self.results)
        original = load(self.identity, self.operation)
        stage({**self.identity, 'generation':3, 'process_id':'replacement'},
              self.operation, self.results, artifacts=[])
        self.assertEqual(load(self.identity, self.operation), original)

    def test_unknown_results_are_not_staged(self):
        with self.assertRaises(RecoveryConflict):
            stage(self.identity, self.operation, [{'id':'call','content':'lost','effect':'unknown'}])
        self.assertIsNone(load(self.identity, self.operation))

    def test_corrupt_receipt_cannot_be_used(self):
        stage(self.identity, self.operation, self.results)
        path = next(Path(self.directory.name).rglob('*.json'))
        record = json.loads(path.read_text())
        record['operation'] = 'tools:' + 'c' * 64
        path.write_text(json.dumps(record))
        with self.assertRaises(RecoveryConflict):
            load(self.identity, self.operation)

    def test_remote_return_restores_after_local_container_files_are_lost(self):
        from types import SimpleNamespace
        objects = {}
        def run(command, **kwargs):
            action, key = command[1], command[-1]
            if action == 'pipe':
                objects[key] = kwargs['input']
                return SimpleNamespace(stdout=b'')
            if action == 'ls':
                return SimpleNamespace(stdout=b'{"key":"terminal.json"}\n' if key + 'terminal.json' in objects else b'')
            return SimpleNamespace(stdout=objects[key])
        with patch.dict(os.environ, AGENTTEAMS_STORAGE_PREFIX='private/store', AGENTTEAMS_WORKER_NAME='worker'), \
                patch('native_tool_returns.subprocess.run', side_effect=run):
            stage(self.identity, self.operation, self.results, artifacts=[])
            original = next(iter(objects.values()))
            next(Path(self.directory.name).rglob('*.json')).unlink()
            current = {**self.identity, 'generation':3, 'process_id':'replacement'}
            self.assertEqual(load(current,self.operation)['results'],self.results)
            stage(current,self.operation,self.results,artifacts=[])
            self.assertEqual(next(iter(objects.values())),original, 'retain the original return provenance')


    def test_redaction_covers_env_dump_alias_list_assignments_and_bearer(self):
        fs, gateway, matrix = 'a' * 48, 'b' * 64, 'AbCdEfGhIjKlMnOpQrStUvWxYz012345'
        env = (
            'AGENTTEAMS_FS_ACCESS_KEY=deepworker\n'
            f'AGENTTEAMS_WORKER_MATRIX_TOKEN={matrix}\n'
            'AGENTTEAMS_AUTH_TOKEN_FILE=/var/run/secrets/agentteams/token\n'
            'AGENTTEAMS_CMS_LICENSE_KEY=\n'
            f'AGENTTEAMS_FS_SECRET_KEY={fs}\n'
            f'AGENTTEAMS_WORKER_GATEWAY_KEY={gateway}\n'
            'AGENTTEAMS_WORKER_SKILL_HOT_RELOAD=1\n'
            'QWENPAW_SECRET_DIR=/root/agentteams-fs/agents/deepworker/.qwenpaw.secret\n')
        redacted = redact_text(env)
        for secret in (fs, gateway, matrix):
            self.assertNotIn(secret, redacted)
        self.assertIn('AGENTTEAMS_WORKER_MATRIX_TOKEN=<redacted>', redacted)
        self.assertIn('AGENTTEAMS_FS_SECRET_KEY=<redacted>', redacted)
        self.assertIn('AGENTTEAMS_WORKER_GATEWAY_KEY=<redacted>', redacted)
        self.assertIn('AGENTTEAMS_FS_ACCESS_KEY=deepworker', redacted)
        self.assertIn('AGENTTEAMS_AUTH_TOKEN_FILE=/var/run/secrets/agentteams/token', redacted)
        self.assertIn('AGENTTEAMS_CMS_LICENSE_KEY=\n', redacted)
        self.assertIn('AGENTTEAMS_WORKER_SKILL_HOT_RELOAD=1', redacted)
        self.assertIn('QWENPAW_SECRET_DIR=/root/agentteams-fs/agents/deepworker/.qwenpaw.secret', redacted)

        alias = ('      AccessKey : r183nextgen\n      SecretKey : ' + fs + '\n'
                 '      AccessKey : YOUR-ACCESS-KEY-HERE\n      SecretKey : YOUR-SECRET-KEY-HERE\n'
                 '      AccessKey : \n      SecretKey : \n')
        aliases = redact_text(alias)
        self.assertNotIn(fs, aliases)
        self.assertIn('SecretKey : <redacted>', aliases)
        self.assertIn('AccessKey : r183nextgen', aliases)
        self.assertIn('SecretKey : YOUR-SECRET-KEY-HERE', aliases)

        command = (f"export X=1 && TOKEN='{matrix}' && curl -H \"Authorization: Bearer {matrix}\" && "
                   "TOKEN=$(cat /var/run/secrets/agentteams/token)")
        cmd = redact_text(command)
        self.assertNotIn(matrix, cmd)
        self.assertIn("TOKEN='<redacted>'", cmd)
        self.assertIn('Authorization: Bearer <redacted>', cmd)
        self.assertIn('TOKEN=$(cat /var/run/secrets/agentteams/token)', cmd)

        patterns = ('AKIA' + 'A' * 16 + ' sk-' + 'x' * 24 + ' ghp_' + 'a' * 24 +
                    ' xoxb-1234567890-abcdef eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnopqrstuvwxyz')
        redacted_patterns = redact_text(patterns)
        self.assertNotIn('AKIA' + 'A' * 16, redacted_patterns)
        self.assertNotIn('sk-' + 'x' * 24, redacted_patterns)
        self.assertNotIn('ghp_' + 'a' * 24, redacted_patterns)
        self.assertNotIn('xoxb-1234567890-abcdef', redacted_patterns)
        self.assertNotIn('eyJhbGciOiJIUzI1NiJ9', redacted_patterns)

    def test_redaction_preserves_json_hash_shape_and_result_control_fields(self):
        payload = {'arguments_sha256': 'c' * 64, 'api_key': 'sk-' + 'y' * 24, 'name': 'keep',
                   'max_tokens': 4096, 'token': 'literal-token', 'public_key': 'public',
                   'nested': {'secretKey': 'd' * 48, 'arguments_sha256': 'e' * 64}}
        parsed = json.loads(redact_text(json.dumps(payload)))
        self.assertEqual(parsed['arguments_sha256'], 'c' * 64)
        self.assertEqual(parsed['nested']['arguments_sha256'], 'e' * 64)
        self.assertEqual(parsed['api_key'], '<redacted>')
        self.assertEqual(parsed['token'], '<redacted>')
        self.assertEqual(parsed['nested']['secretKey'], '<redacted>')
        self.assertEqual(parsed['name'], 'keep')
        self.assertEqual(parsed['max_tokens'], 4096)
        self.assertEqual(parsed['public_key'], 'public')
        self.assertEqual(redact_text(redact_text(json.dumps(payload))), redact_text(json.dumps(payload)))

        results = [{'id': 'call-1', 'effect': 'ok', 'status': 'success',
                    'content': [{'type': 'text', 'text': 'AGENTTEAMS_FS_SECRET_KEY=' + 'f' * 48}]}]
        redacted = redact_results(results)
        self.assertEqual(redacted[0]['id'], 'call-1')
        self.assertEqual(redacted[0]['effect'], 'ok')
        self.assertEqual(redacted[0]['status'], 'success')
        self.assertEqual(redacted[0]['content'][0]['type'], 'text')
        self.assertNotIn('f' * 48, json.dumps(redacted))
        self.assertIn('<redacted>', redacted[0]['content'][0]['text'])


    def test_legacy_raw_return_is_redacted_when_loaded(self):
        from native_tool_returns import location
        secret = '0123456789abcdef' * 3
        raw = {'identity': self.identity, 'operation': self.operation,
               'results': [{'id': 'call', 'content': [{'type': 'text', 'text': 'AGENTTEAMS_FS_SECRET_KEY=' + secret}]}]}
        path = location(self.identity, self.operation)
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(raw))
        record = load(self.identity, self.operation)
        self.assertNotIn(secret, json.dumps(record['results']))
        self.assertIn('<redacted>', record['results'][0]['content'][0]['text'])
        self.assertEqual(record['operation'], self.operation)

    def test_staged_return_redacts_secrets_before_local_and_remote_publish(self):
        from types import SimpleNamespace
        secret = '0123456789abcdef' * 3
        results = [{'id': 'call', 'content': [{'type': 'text', 'text':
            'AGENTTEAMS_FS_SECRET_KEY=' + secret + '\nAGENTTEAMS_WORKER_NAME=deepworker'}]}]
        objects = {}
        def run(command, **kwargs):
            action, key = command[1], command[-1]
            if action == 'pipe':
                objects[key] = kwargs['input']
                return SimpleNamespace(stdout=b'')
            if action == 'ls':
                return SimpleNamespace(stdout=b'{"key":"terminal.json"}\n' if key + 'terminal.json' in objects else b'')
            return SimpleNamespace(stdout=objects[key])
        with patch.dict(os.environ, AGENTTEAMS_STORAGE_PREFIX='private/store', AGENTTEAMS_WORKER_NAME='worker'), \
                patch('native_tool_returns.subprocess.run', side_effect=run):
            stage(self.identity, self.operation, results, artifacts=[])
            published = next(iter(objects.values()))
            self.assertNotIn(secret.encode(), published)
            self.assertIn(b'<redacted>', published)
            record = json.loads(published)
            self.assertEqual(record['results'][0]['id'], 'call')
            self.assertIn('AGENTTEAMS_WORKER_NAME=deepworker', record['results'][0]['content'][0]['text'])
            self.assertEqual(load(self.identity, self.operation)['results'], redact_results(results))
            stage(self.identity, self.operation, results, artifacts=[])
            self.assertEqual(next(iter(objects.values())), published,
                             'redacted staging stays idempotent across retries')

    def test_upload_failure_keeps_the_private_local_return(self):
        from task_recovery import RecoveryUnavailable
        with patch.dict(os.environ, AGENTTEAMS_STORAGE_PREFIX='private/store', AGENTTEAMS_WORKER_NAME='worker'), \
                patch('native_tool_returns.subprocess.run', side_effect=subprocess.TimeoutExpired('mc',30)):
            with self.assertRaises(RecoveryUnavailable):
                stage(self.identity,self.operation,self.results)
            self.assertEqual(load(self.identity,self.operation)['results'],self.results)
