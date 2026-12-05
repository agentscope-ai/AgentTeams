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
    # A Manager receives a native config alongside its runtime record from the Controller.
    native = {
        "models": {"providers": {"agentteams-gateway": {
            "baseUrl": f"http://127.0.0.1:{gateway.server_port}/v1", "apiKey": "synthetic-caller-owned-key",
            "models": [{"id": "fixture-model"}]}}},
        "agents": {"defaults": {"model": {"primary": "agentteams-gateway/fixture-model"}}},
        "channels": {"matrix": {"homeserver": "http://matrix.invalid", "accessToken": "synthetic-matrix",
            "userId": "@manager:test", "homeRoomId": "!home:test"}}
    }
    (Path(tmp) / "openclaw.json").write_text(json.dumps(native))
    env, workspace, actions = configure(Path(tmp), f'http://127.0.0.1:{gateway.server_port}', managed=True)
    assert env['AGENTTEAMS_AGENT_ROLE'] == 'manager'
    result = chat(env)
    gateway.shutdown()
    assert result.returncode == 0, result.stderr[-450:]
    assert (actions / 'io.txt').read_text() == MARKER
    messages = Gateway.accepted[-1]['messages']
    assert any(m.get('role') == 'tool' and str(actions) in str(m.get('content')) for m in messages)
