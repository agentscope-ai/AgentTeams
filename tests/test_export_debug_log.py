import importlib.util
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch


ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('export_debug_log', ROOT / 'scripts/export-debug-log.py')
exporter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(exporter)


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
