"""Observe accepted public Tasks and real original-room delivery, not legacy prose."""
import copy
import json
import os
from pathlib import Path
import subprocess
import unittest

ROOT = Path(__file__).resolve().parents[1]


class ManagerRoomReadinessTests(unittest.TestCase):
    def test_only_the_configured_joined_manager_is_ready(self):
        script = """
            source tests/lib/test-helpers.sh
            exec_in_agent() { echo '{"ready":true}'; }
            docker() { printf '%s\\n' "$MEMBERS"; }
            sleep() { :; }
            wait_for_manager_agent_ready 1 '!dm:test' test-token
        """
        for localpart, member, membership, ready in (
            ('', '@teami:test', 'join', True),
            ('manager', '@manager:test', 'join', True),
            ('manager', '@teami:test', 'join', False),
            ('', '@teami:test', 'invite', False),
            ('', '@teami:test-other', 'join', False),
        ):
            with self.subTest(localpart=localpart, member=member, membership=membership):
                members = {'chunk': [{'state_key': member, 'content': {'membership': membership}}]}
                result = subprocess.run(['bash', '-c', script], cwd=ROOT, capture_output=True,
                    text=True, env={**os.environ, 'TEST_MANAGER_LOCALPART': localpart,
                        'TEST_MATRIX_DOMAIN': 'test', 'TEST_CONTROLLER_CONTAINER': 'controller',
                        'TEST_AGENT_CONTAINER': 'agent', 'MEMBERS': json.dumps(members)})
                self.assertEqual(result.returncode, 0 if ready else 1, result.stdout + result.stderr)


class PublicTaskObservationTests(unittest.TestCase):
    def call(self, function, payload, manager="teami"):
        script = (ROOT / 'tests/test-26-qwenpaw-teamharness-plugin-mode.sh').read_text()
        start = script.index('_task_check_succeeded()')
        end = script.index('SOURCE_ROOM=', start)
        return subprocess.run(['bash', '-c', script[start:end] + '\n' + function],
            input=json.dumps(payload), capture_output=True, text=True, env={**os.environ,
                'TEST_MANAGER_LOCALPART': manager, 'TASK_ID': 'main', 'TEST_TEAM': 'team', 'TEST_WORKER': 'worker',
                'TEST_LEADER': 'leader', 'LEADER_MXID': '@leader:test', 'TEST_MATRIX_DOMAIN': 'test', 'MARKER': 'CURRENT',
                'ARTIFACT_ID': 'a1', 'ARTIFACT_VERSION': 'v1', 'DELIVERABLE_NAME': 'readiness.txt'})

    def task(self):
        artifact = {'taskId': 'execution', 'artifactId': 'a1', 'version': 'v1', 'name': 'readiness.txt'}
        return {'task': {'id': 'main', 'team': 'team', 'kind': 'main',
            'status': 'completed', 'assignedTo': '@leader:test', 'completionId': 'completion',
            'acceptedResults': [{'assignedTo': 'worker', 'status': 'completed',
                'resultStatus': 'SUCCESS', 'submissionId': 's1',
                'review': {'accepted': True, 'status': 'completed', 'submissionId': 's1'},
                'candidate': {'id': 's1', 'summary': 'Readiness note written', 'artifacts': [artifact]}}],
            'artifacts': [artifact]}}

    def test_exact_accepted_candidate_and_final_artifact_required(self):
        task = self.task()
        self.assertEqual(self.call('_task_check_succeeded', task).returncode, 0)
        for label in ('project', 'unaccepted', 'wrong-candidate', 'wrong-worker', 'stale-file', 'pending'):
            changed = copy.deepcopy(task)
            main = changed['task']
            child = main['acceptedResults'][0]
            if label == 'project': main['projectId'] = 'legacy-project'
            if label == 'unaccepted': child['review']['accepted'] = False
            if label == 'wrong-candidate': child['review']['submissionId'] = 's0'
            if label == 'wrong-worker': child['assignedTo'] = 'leader'
            if label == 'stale-file': main['artifacts'] = [{'artifactId': 'a1', 'version': 'v0'}]
            if label == 'pending': main['status'] = 'in_progress'
            with self.subTest(label=label):
                self.assertNotEqual(self.call('_task_check_succeeded', changed).returncode, 0)

    def test_frozen_worker_handoff_requires_exact_identity_and_leader_closure(self):
        task = self.task()
        child = task['task']['acceptedResults'][0]
        child.pop('review')
        child['handoff'] = {'submissionId': 's1', 'actorName': 'worker', 'actorRole': 'worker'}
        self.assertEqual(self.call('_task_check_succeeded', task).returncode, 0)
        for label in ('wrong-submission', 'wrong-worker', 'wrong-role', 'no-receipt',
                      'wrong-leader', 'resource-name', 'no-completion', 'pending', 'wrong-candidate', 'stale-file'):
            changed = copy.deepcopy(task)
            main = changed['task']
            child = main['acceptedResults'][0]
            if label == 'wrong-submission': child['handoff']['submissionId'] = 's0'
            if label == 'wrong-worker': child['handoff']['actorName'] = 'other'
            if label == 'wrong-role': child['handoff']['actorRole'] = 'manager'
            if label == 'no-receipt': child.pop('handoff')
            if label == 'wrong-leader': main['assignedTo'] = '@other:test'
            if label == 'resource-name': main['assignedTo'] = 'leader'
            if label == 'no-completion': main['completionId'] = ''
            if label == 'pending': main['status'] = 'in_progress'
            if label == 'wrong-candidate': child['candidate']['id'] = 's0'
            if label == 'stale-file': main['artifacts'] = [{'artifactId': 'a1', 'version': 'v0'}]
            with self.subTest(label=label):
                self.assertNotEqual(self.call('_task_check_succeeded', changed).returncode, 0)

    def delivery(self):
        return {'chunk': [
            {'type': 'm.room.message', 'sender': '@teami:test', 'event_id': '$delivery',
                'content': {'msgtype': 'm.file', 'body': 'Final CURRENT', 'filename': 'readiness.txt',
                    'url': 'mxc://test/media',
                    'org.agentteams.task_artifact': {'artifactId': 'a1', 'version': 'v1'}}}]}

    def test_upgraded_manager_delivery_uses_persisted_id(self):
        messages = self.delivery()
        messages['chunk'][0]['sender'] = '@manager:test'
        self.assertNotEqual(self.call('_delivered_result', messages).returncode, 0)
        self.assertEqual(self.call('_delivered_result', messages, manager='manager').returncode, 0)

    def test_delivery_requires_one_native_file_with_the_report_and_matching_version(self):
        messages = self.delivery()
        result = json.loads(self.call('_delivered_result', messages).stdout)
        self.assertEqual(result, {'file': 'mxc://test/media', 'report': 'Final CURRENT'})
        for label in ('no-file', 'duplicate-file', 'wrong-version', 'wrong-filename',
                      'wrong-sender', 'stale-report', 'separate-report', 'wrong-uri'):
            changed = copy.deepcopy(messages)
            file = changed['chunk'][0]
            if label == 'no-file': changed['chunk'].pop()
            if label == 'duplicate-file': changed['chunk'].append({**file, 'event_id': '$duplicate'})
            if label == 'wrong-version': file['content']['org.agentteams.task_artifact']['version'] = 'v0'
            if label == 'wrong-filename': file['content']['filename'] = 'other.txt'
            if label == 'wrong-sender': file['sender'] = '@worker:test'
            if label == 'stale-report': file['content']['body'] = 'OLD'
            if label == 'separate-report':
                file['content'].update({'body': 'readiness.txt', 'm.relates_to': {'event_id': '$report'}})
                changed['chunk'].append({'type': 'm.room.message', 'sender': '@teami:test', 'event_id': '$report',
                    'content': {'msgtype': 'm.text', 'body': 'Final CURRENT'}})
            if label == 'wrong-uri': file['content']['url'] = 'https://example.test/download'
            with self.subTest(label=label):
                self.assertNotEqual(self.call('_delivered_result', changed).returncode, 0)


    def test_invalid_terminal_task_does_not_poll_again(self):
        source = (ROOT / 'tests/test-26-qwenpaw-teamharness-plugin-mode.sh').read_text()
        start = source.index('TASK_CHECK="{}"')
        end = source.index('\nif echo "${TASK_CHECK}" | _task_check_succeeded;', start)
        block = source[start:end]
        for status in ('completed', 'cancelled', 'blocked', 'revision', 'failed'):
            with self.subTest(status=status):
                run = subprocess.run(['bash', '-c', r'''
date() { echo 0; }
exec_in_agent() { printf '{"task":{"status":"%s"}}' "$STATUS_FIXTURE"; }
_task_check_succeeded() { return 1; }
sleep() { echo UNNECESSARY_WAIT; }
''' + block], env={**os.environ, 'STATUS_FIXTURE': status},
                    capture_output=True, text=True, timeout=2, check=True)
                self.assertNotIn('UNNECESSARY_WAIT', run.stdout)


if __name__ == '__main__':
    unittest.main()
