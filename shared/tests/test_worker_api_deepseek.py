import json
import os
from pathlib import Path
import shutil
import sys
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from tempfile import TemporaryDirectory
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_api_deepseek as dsh


class DeepSeekTest(unittest.TestCase):
    def test_protected_or_unknown_profile(self):
        with patch.dict(os.environ, {"AGENTTEAMS_DSH_PROMPT_ORIGIN_SIGNER": "protected"}):
            self.assertIsNone(dsh.adapter())
        with TemporaryDirectory() as directory:
            Path(directory, "package.json").write_text('{"name":"@deepseek-ai/dsh","version":"unknown"}')
            with patch.object(shutil, "which", return_value=directory + "/lib/bin.js"):
                self.assertIsNone(dsh.adapter())

    def test_gateway_protocol(self):
        for model, expected in (("a/gpt-5", "openai-responses"), ("deepseek", "openai-completions")):
            route = dsh._patches(model, "local")[-1]["config"]["providers"]["agentteams-gateway"]
            self.assertEqual(route["api"], expected)
            self.assertEqual(route["models"][0]["id"], model)

    @unittest.skipUnless(shutil.which("dsh"), "requires the pinned native DSH CLI")
    def test_native_text_only(self):
        calls = []

        class Model(BaseHTTPRequestHandler):
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                calls.append((self.path, self.headers.get("Authorization"), body))
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                chunk = dict(id="chatcmpl-test", object="chat.completion.chunk", created=1,
                             model="demo", choices=[dict(index=0, finish_reason="stop",
                                                        delta=dict(role="assistant", content="native-ok"))])
                self.wfile.write(("data: " + json.dumps(chunk) + "\n\ndata: [DONE]\n\n").encode())

        with HTTPServer(("127.0.0.1", 0), Model) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            cfg = {"models": [{"id": "demo"}], "apiKey": "fixture",
                   "baseUrl": f"http://127.0.0.1:{server.server_port}/v1"}
            try:
                with patch.object(dsh, "provider", return_value=cfg):
                    invoke = dsh.adapter()
                    self.assertIsNotNone(invoke)
                    self.assertEqual(invoke([{"role": "user", "content": "hello"}]), "native-ok")
            finally:
                server.shutdown()
        self.assertEqual(len(calls), 1)
        path, auth, request = calls[0]
        self.assertEqual(path, "/v1/chat/completions")
        self.assertEqual(auth, "Bearer fixture")
        self.assertEqual(request["model"], "demo")
        self.assertFalse(request.get("tools"))
        self.assertIn("hello", json.dumps(request["messages"]))
