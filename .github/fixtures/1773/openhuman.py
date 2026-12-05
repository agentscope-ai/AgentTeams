import json
import os
from pathlib import Path
import tempfile
import threading
from http.server import ThreadingHTTPServer
from upstream_openhuman import Gateway, configure, chat, MARKER

with ThreadingHTTPServer(('127.0.0.1',0), Gateway) as gateway, tempfile.TemporaryDirectory() as tmp:
    threading.Thread(target=gateway.serve_forever, daemon=True).start()
    Gateway.native_tools = True
    env, workspace, actions = configure(Path(tmp), f'http://127.0.0.1:{gateway.server_port}', managed=True)
    assert env['AGENTTEAMS_AGENT_ROLE'] == 'manager'
    result = chat(env)
    gateway.shutdown()
    assert result.returncode == 0, result.stderr[-450:]
    assert (actions / 'io.txt').read_text() == MARKER
    messages = Gateway.accepted[-1]['messages']
    assert any(m.get('role') == 'tool' and str(actions) in str(m.get('content')) for m in messages)
