import contextlib
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import call, patch


ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('export_debug_log', ROOT / 'scripts/export-debug-log.py')
exporter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(exporter)


class ExportCommandTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.enterContext(contextlib.chdir(tmp.name))

    def run_export(self, *args):
        argv = ['export-debug-log.py', '--range', '1h', *args]
        with patch('sys.argv', argv), contextlib.redirect_stdout(io.StringIO()):
            exporter.main()
        return next(Path('debug-log').glob('*/summary.txt'))

    @patch.object(exporter.subprocess, 'run', side_effect=AssertionError('unexpected Docker call'))
    @patch.object(exporter, 'matrix_api')
    def test_matrix_only_exports_filtered_messages_without_docker(self, api, run):
        now = int(exporter.time.time() * 1000)
        api.side_effect = [
            {'joined_rooms': ['!one:hs', '!two:hs']},
            {'name': 'alpha'},
            {'chunk': [
                {'type': 'm.room.member', 'origin_server_ts': now},
                {'type': 'm.room.message', 'origin_server_ts': now,
                 'content': {'body': 'user@example.org'}},
            ]},
            {'name': 'beta'},
        ]
        summary = self.run_export('--matrix-only', '--messages-only', '--room', 'alpha',
                                  '--env-file', 'unused.env', '--homeserver', 'http://hs', '--token', 'test')
        run.assert_not_called()
        self.assertEqual({p.name for p in summary.parent.iterdir()}, {'matrix-messages', 'summary.txt'})
        log, = (summary.parent / 'matrix-messages').glob('*.jsonl')
        self.assertEqual(json.loads(log.read_text(encoding='utf-8'))['body'], '****')
        text = summary.read_text()
        self.assertIn('Matrix messages: 1 messages from 1 rooms', text)
        self.assertIn('Agent sessions: skipped', text)
        self.assertIn('Container diagnostics: skipped', text)

    @patch.object(exporter.subprocess, 'run', side_effect=AssertionError('unexpected Docker call'))
    @patch.object(exporter, 'matrix_api', return_value={'joined_rooms': []})
    def test_matrix_only_keeps_summary_for_empty_export(self, api, run):
        summary = self.run_export('--matrix-only', '--env-file', 'unused.env',
                                  '--homeserver', 'http://hs', '--token', 'test')
        run.assert_not_called()
        api.assert_called_once_with('http://hs', 'test', 'joined_rooms')
        self.assertFalse((summary.parent / 'matrix-messages').exists())
        self.assertIn('Matrix messages: 0 messages from 0 rooms', summary.read_text())

    @patch.object(exporter, 'export_container_logs', return_value=4)
    @patch.object(exporter, 'export_agent_sessions', return_value=(2, 3))
    @patch.object(exporter, 'export_matrix_messages', return_value=(0, 0))
    def test_messages_only_still_exports_sessions_and_diagnostics(self, matrix, sessions, logs):
        summary = self.run_export('--messages-only', '-c', 'alice').read_text()
        self.assertTrue(matrix.call_args.kwargs['messages_only'])
        self.assertEqual(sessions.call_args.kwargs['container_filter'], 'alice')
        self.assertEqual(logs.call_args.kwargs['container_filter'], 'alice')
        self.assertIn('Agent sessions: 3 events from 2 sessions', summary)
        self.assertIn('Container diagnostics: 4 containers', summary)

    def test_matrix_only_rejects_container_before_export(self):
        with self.assertRaises(SystemExit) as error, contextlib.redirect_stderr(io.StringIO()) as stderr:
            self.run_export('--matrix-only', '--container', 'alice')
        self.assertEqual(error.exception.code, 2)
        self.assertIn('not allowed with argument', stderr.getvalue())
        self.assertFalse(Path('debug-log').exists())


class RoomMessageExportTests(unittest.TestCase):
    @patch.object(exporter, 'matrix_api')
    def test_empty_page_with_end_continues_until_time_boundary(self, api):
        recent = {'origin_server_ts': 2000}
        boundary = {'origin_server_ts': 1000}
        api.side_effect = [
            {'chunk': [recent], 'end': 'first'},
            {'chunk': [], 'end': 'second'},
            {'chunk': [boundary, {'origin_server_ts': 999}], 'end': 'older'},
        ]
        messages = exporter.fetch_room_messages('host', 'token', '!room:hs', 1000)
        self.assertEqual(messages, [boundary, recent])
        self.assertEqual([call.args[3].get('from') for call in api.call_args_list],
                         [None, 'first', 'second'])

    @patch.object(exporter, 'matrix_api')
    def test_empty_pages_stop_on_missing_or_repeated_token(self, api):
        for last_page in [{'chunk': []}, {'chunk': [], 'end': 'same'}]:
            with self.subTest(last_page=last_page):
                api.reset_mock()
                api.side_effect = [{'chunk': [], 'end': 'same'}, last_page]
                self.assertEqual(exporter.fetch_room_messages('host', 'token', '!room:hs', 0), [])
                self.assertEqual(api.call_count, 2)


class SessionExportTests(unittest.TestCase):
    def test_openclaw_keeps_recent_messages_with_an_unreadable_last_line(self):
        path = '/sessions/current.jsonl'
        since = exporter.parse_ts('2026-12-25T10:00:00Z')
        header = {'type': 'session', 'timestamp': '2026-12-25T01:00:00Z'}
        old = {'type': 'message', 'timestamp': '2026-12-25T02:00:00Z'}
        recent = {'type': 'message', 'timestamp': '2026-12-25T11:00:00Z'}
        body = ''.join(json.dumps(row) + '\n' for row in (header, old, recent))
        for tail in ['{"type":"message","timestamp":', '\n', 'null', '{"timestamp":123}']:
            with self.subTest(tail=tail), tempfile.TemporaryDirectory() as directory:
                responses = {
                    "ls '/sessions'/*.jsonl 2>/dev/null": path,
                    f"head -1 '{path}'": json.dumps(header),
                    f"tail -1 '{path}'": tail,
                    f"cat '{path}'": body + tail,
                }
                with patch.object(exporter, 'docker_exec', side_effect=lambda _, cmd: responses.get(cmd, '')):
                    result = exporter.export_openclaw_sessions(
                        'worker', '/sessions', since, Path(directory), True)
                self.assertEqual(result, (1, 1))
                with (Path(directory) / 'current.jsonl').open(encoding='utf-8') as saved:
                    self.assertEqual([json.loads(line) for line in saved], [header, recent])

    def test_openclaw_skips_full_read_when_last_message_is_old(self):
        path = '/sessions/old.jsonl'
        responses = {
            "ls '/sessions'/*.jsonl 2>/dev/null": path,
            f"head -1 '{path}'": '{"type":"session","timestamp":"2026-12-25T01:00:00Z"}',
            f"tail -1 '{path}'": '{"type":"message","timestamp":"2026-12-25T02:00:00Z"}',
        }
        since = exporter.parse_ts('2026-12-25T10:00:00Z')
        with tempfile.TemporaryDirectory() as directory:
            with patch.object(exporter, 'docker_exec',
                              side_effect=lambda _, cmd: responses.get(cmd, '')) as execute:
                result = exporter.export_openclaw_sessions(
                    'worker', '/sessions', since, Path(directory), True)
            self.assertIn(call('worker', f"tail -1 '{path}'"), execute.call_args_list)
            self.assertNotIn(call('worker', f"cat '{path}'"), execute.call_args_list)
            self.assertEqual(result, (0, 0))
            self.assertFalse((Path(directory) / 'old.jsonl').exists())

    def test_jsonl_exports_preserve_unicode_line_separators(self):
        path = '/sessions/current.jsonl'
        message = {'type': 'message', 'role': 'user', 'content': 'a\u0085b\u2028c\u2029d'}
        tail = {'type': 'message', 'role': 'user', 'content': 'tail'}
        for export, header in [
            (exporter.export_openclaw_sessions, {'type': 'session'}),
            (exporter.export_hermes_sessions, {'role': 'session_meta'}),
        ]:
            with self.subTest(export=export.__name__), tempfile.TemporaryDirectory() as directory:
                records = [header, message, tail]
                lines = [json.dumps(record, ensure_ascii=False) for record in records]
                responses = {
                    "ls '/sessions'/*.jsonl 2>/dev/null": path,
                    f"head -1 '{path}'": lines[0],
                    f"tail -1 '{path}'": lines[-1],
                    f"cat '{path}'": '\n'.join(lines) + '\n',
                }
                with patch.object(exporter, 'docker_exec', side_effect=lambda _, cmd: responses.get(cmd, '')):
                    self.assertEqual(export('worker', '/sessions', 0, Path(directory), True), (1, 2))
                with (Path(directory) / 'current.jsonl').open(encoding='utf-8') as saved:
                    self.assertEqual([json.loads(line) for line in saved], records)

    def test_detects_qwenpaw_worker_sessions(self):
        directory = '/root/agentteams-fs/agents/alice/.qwenpaw/workspaces/default/sessions'
        def execute(_container, command):
            if command == 'echo $AGENTTEAMS_WORKER_NAME':
                return 'alice'
            if command.startswith('test -d '):
                return 'yes' if command == f"test -d '{directory}' && echo yes || echo no" else 'no'
            return ''
        with patch.object(exporter, 'docker_exec', side_effect=execute):
            self.assertEqual(exporter.detect_runtime('worker'), ('qwenpaw', directory))

    def test_qwenpaw_state_exports_actual_tool_results_and_filters_old_messages(self):
        result = {'type':'tool_result','name':'teamharness__filesync','state':'success',
            'output':[{'type':'text','text':'{"ok":true,"remotePath":"agentteams/bucket/shared/test/README.md"}'}],
            'created_at':'2026-11-23T21:01:35Z'}
        data = {'agent':{'state':{'summary':'current task', 'context':[
            {'role':'user','timestamp':'2020-01-01T00:00:00Z','content':[]},
            {'role':'assistant','content':[result]},
        ]}}}
        with tempfile.TemporaryDirectory() as directory, patch.object(exporter, 'docker_exec',
                side_effect=['/sessions/current.json', json.dumps(data)]):
            self.assertEqual(exporter.export_copaw_sessions('worker','/sessions',
                exporter.parse_ts('2026-11-23T20:00:00Z'), Path(directory), True,
                runtime='qwenpaw'), (1,1))
            rows = [json.loads(line) for line in (Path(directory)/'current.jsonl').read_text().splitlines()]
        self.assertEqual(rows[0]['runtime'], 'qwenpaw')
        self.assertEqual(rows[0]['compressed_summary'], 'current task')
        self.assertEqual(rows[1]['content'], [result])

    def test_legacy_copaw_memory_format_is_preserved(self):
        data = {'agent':{'name':'legacy','memory':{'content':[[
            {'role':'assistant','timestamp':'2026-11-23T21:01:35Z','content':'legacy reply'}
        ]]}}}
        with tempfile.TemporaryDirectory() as directory, patch.object(exporter, 'docker_exec',
                side_effect=['/sessions/old.json', json.dumps(data)]):
            self.assertEqual(exporter.export_copaw_sessions('worker','/sessions',0,Path(directory),True), (1,1))
            rows = [json.loads(line) for line in (Path(directory)/'old.jsonl').read_text().splitlines()]
        self.assertEqual(rows[0]['runtime'], 'copaw')
        self.assertEqual(rows[1]['content'], 'legacy reply')


if __name__ == '__main__':
    unittest.main()
