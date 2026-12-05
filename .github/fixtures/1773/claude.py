import asyncio
import json
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from turn import run_turn

class Model(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        results = [item for msg in request['messages'] if isinstance(msg['content'], list)
                   for item in msg['content'] if item.get('type') == 'tool_result']
        if results:
            self.server.proved = 'agt-pass-1773' in json.dumps(results)
        usage = {'input_tokens': 1, 'output_tokens': 4}
        tool = {'id': 'toolu_probe', 'type': 'tool_use', 'name': 'Bash', 'input': {}}
        command = "agt get workers -o json >/dev/null && printf 'agt-pass-%s' 1773"
        frames = [
            ('message_start', {'message': {'id': 'msg_probe', 'type': 'message', 'role': 'assistant',
                'model': request['model'], 'content': [], 'stop_reason': None, 'usage': usage}}),
            ('content_block_start', {'index': 0, 'content_block': {'type':'text','text':''} if results else tool}),
            ('content_block_delta', {'index': 0, 'delta': {'type':'text_delta','text':'done'} if results else
                {'type':'input_json_delta','partial_json':json.dumps({'command':command})}}),
            ('content_block_stop', {'index':0}),
            ('message_delta', {'delta': {'stop_reason':'end_turn' if results else 'tool_use','stop_sequence':None},'usage':usage}),
            ('message_stop', {})]
        self.send_response(200)
        self.send_header('Content-Type','text/event-stream')
        self.end_headers()
        for kind, fields in frames:
            self.wfile.write(f"event: {kind}\ndata: {json.dumps(dict(type=kind, **fields))}\n\n".encode())

with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(('127.0.0.1',0), Model) as server:
    server.proved = False
    threading.Thread(target=server.serve_forever, daemon=True).start()
    asyncio.run(run_turn({'member':{'role':'manager','matrixUserId':'@manager:test'},'desired':{'approvalMode':'allow'}},
        {'models':[{'id':'claude-sonnet-4-6'}], 'baseUrl':f'http://127.0.0.1:{server.server_port}/route','apiKey':'fixture'},
        Path(tmp),'Check the worker inventory.',None,{},Path('/opt/agentteams/plugins/teamharness')))
    server.shutdown()
    assert server.proved, 'Missing native Bash result from the Manager turn'
