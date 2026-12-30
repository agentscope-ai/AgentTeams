"""Run in the QwenPaw image with --network none for the real SDK test."""
import json
import os
from pathlib import Path
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_api_qwenpaw as api


class QwenPawAPI(unittest.TestCase):
    def test_protected_worker(self):
        with patch.dict(os.environ, {"AGENTTEAMS_QWENPAW_PROMPT_ORIGIN_SIGNER": "protected"}):
            self.assertIsNone(api.adapter())

    @patch("worker_api_adapters.provider", return_value={
        "baseUrl": "http://fixture/v1", "models": [{"id": "test"}], "apiKey": "provider-only",
    })
    @patch("worker_api_adapters.run", return_value='"ok"')
    def test_isolated_process(self, run, provider):
        with patch.dict(os.environ, {"AGENTTEAMS_WORKER_NAME": "demo", "PRIVATE_TOKEN": "secret"}):
            self.assertEqual(api._invoke([{"role": "user", "content": "hello"}]), "ok")
        provider.assert_called_once_with("qwenpaw")
        argv, data, env, cwd = run.call_args.args
        self.assertIn("-I", argv)
        self.assertEqual(json.loads(data)["prompt"], "hello")
        self.assertNotIn("provider-only", str((argv, env)))
        self.assertNotIn("PRIVATE_TOKEN", env)
        self.assertFalse(Path(cwd).exists())

    @unittest.skipUnless(api.adapter(), "requires QwenPaw + AgentScope")
    def test_native_agent(self):
        requests = []

        class Model(BaseHTTPRequestHandler):
            def do_POST(self):
                requests.append((self.path, self.headers["Authorization"],
                                 json.loads(self.rfile.read(int(self.headers["Content-Length"])))))
                result = dict(id="chatcmpl-test", created=1, model="test", object="chat.completion",
                              choices=[dict(index=0, finish_reason="stop",
                                            message=dict(role="assistant", content="worker-api-ok"))],
                              usage=dict(prompt_tokens=1, completion_tokens=2, total_tokens=3))
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps(result).encode())

        server = HTTPServer(("127.0.0.1", 0), Model)
        Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        p = dict(baseUrl=f"http://127.0.0.1:{server.server_port}/v1", models=[{"id": "test"}],
                 apiKey="fixture-only")
        with patch("worker_api_adapters.provider", return_value=p), patch.dict(
                os.environ, {"AGENTTEAMS_WORKER_NAME": "demo"}):
            self.assertEqual(api.adapter()([dict(role="user", content="hello")]), "worker-api-ok")
        (path, auth, body), = requests
        self.assertEqual((path, auth, body["model"]), ("/v1/chat/completions", "Bearer fixture-only", "test"))
        self.assertFalse(body.get("tools"))
        self.assertIn("hello", str(body["messages"]))
        self.assertNotIn("fixture-only", str(body["messages"]))


if __name__ == "__main__":
    unittest.main()
