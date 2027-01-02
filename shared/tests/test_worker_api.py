import http.client
import json
import sys
import threading
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import worker_api
from worker_api_adapters import adapter_for


class WorkerAPITest(unittest.TestCase):
    def setUp(self):
        self.adapter = Mock(return_value="ok")
        self.server = worker_api.server(("127.0.0.1", 0), "demo", "unused", self.adapter)
        threading.Thread(target=self.server.serve_forever, args=(.01,), daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def call(self, host="demo.localhost", identity=None, **options):
        conn = http.client.HTTPConnection(*self.server.server_address, timeout=2)
        self.addCleanup(conn.close)
        headers = {"Host": host, "X-Mse-Consumer": identity or self.server.prefix + "0"*24}
        body = dict(model="demo", messages=[dict(role="user", content="hello")])
        body.update(options)
        raw = json.dumps(body).encode()
        conn.request("POST", worker_api.PATH, iter([raw[:2], raw[2:]]), headers, encode_chunked=True)
        res = conn.getresponse()
        return res.status, res.read()

    def test_spoofed_identity(self):
        self.assertEqual(self.call()[0], 403)
        self.adapter.assert_not_called()

    @patch("worker_api.trusted_peer", return_value=True)
    def test_scope(self, _):
        self.assertEqual(self.call(host="other.localhost")[0], 403)
        self.assertEqual(self.call(identity="other")[0], 403)
        self.assertEqual(self.call(model="other")[0], 400)
        self.assertEqual(self.call(tools=[])[0], 400)
        self.assertEqual(self.call(stream="false")[0], 400)
        self.adapter.assert_not_called()

    @patch("worker_api.trusted_peer", return_value=True)
    def test_response(self, _):
        status, data = self.call()
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(data)["choices"][0]["message"]["content"], "ok")
        self.assertTrue(self.call(stream=True)[1].endswith(b"data: [DONE]\n\n"))
        self.adapter.side_effect = RuntimeError("sensitive")
        status, data = self.call()
        self.assertEqual(status, 502)
        self.assertNotIn(b"sensitive", data)
        with self.server.slot:
            self.assertEqual(self.call()[0], 429)

    def test_unsupported(self):
        self.assertIsNone(adapter_for("unknown"))
        with patch.dict("os.environ", {"AGENTTEAMS_CODEX_PROMPT_ORIGIN_SIGNER": "protected"}):
            self.assertIsNone(adapter_for("codex"))
