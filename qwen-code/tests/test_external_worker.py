import importlib.util
import json
import pathlib
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, unquote, urlparse

ROOT = pathlib.Path(__file__).resolve().parents[2]
SPEC = importlib.util.spec_from_file_location(
    "external_worker", ROOT / "qwen-code" / "external_worker.py"
)
worker = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = worker
SPEC.loader.exec_module(worker)


class BridgeState:
    def __init__(self):
        self.requests = []
        self.claims = 0
        self.renewals = 0
        self.progress = 0
        self.submissions = []
        self.joined = []
        self.tasks = []


class Handler(BaseHTTPRequestHandler):
    state: BridgeState

    def log_message(self, *args):
        pass

    def _json(self, payload, status=200):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _record(self, body=None):
        parsed = urlparse(self.path)
        entry = {"method": self.command, "path": parsed.path, "query": parse_qs(parsed.query), "body": body}
        self.state.requests.append(entry)
        return entry

    def do_GET(self):
        self._record()
        parsed = urlparse(self.path)
        if parsed.path == "/api/v1/tasks":
            query = parse_qs(parsed.query)
            tasks = self.state.tasks if query.get("assignee_id") == ["w1"] else []
            self._json({"tasks": tasks})
            return
        if parsed.path == "/_matrix/client/v3/sync":
            self._json({"next_batch": "s1", "rooms": {"invite": {"!room:test": {}}}})
            return
        self._json({"error": "not found"}, status=404)

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b""
        body = json.loads(raw) if raw else None
        entry = self._record(body)
        path = entry["path"]
        if path.endswith("/claim"):
            self.state.claims += 1
            self._json({"id": "exec-1", "status": "in_progress"})
            return
        if path.endswith("/progress"):
            self.state.progress += 1
            self._json({"recorded": True})
            return
        if path.endswith("/renew"):
            self.state.renewals += 1
            self._json({"id": "exec-1", "status": "in_progress"})
            return
        if path.endswith("/submit"):
            self.state.submissions.append(body)
            self._json({"id": "exec-1", "status": "submitted"})
            return
        if path.startswith("/_matrix/client/v3/join/"):
            self.state.joined.append(unquote(path.rsplit("/", 1)[-1]))
            self._json({"room_id": unquote(path.rsplit("/", 1)[-1])})
            return
        self._json({"error": "not found"}, status=404)


class QwenCodeExternalWorkerTests(unittest.TestCase):
    def setUp(self):
        self.state = BridgeState()
        handler = type("TestHandler", (Handler,), {"state": self.state})
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base = f"http://127.0.0.1:{self.server.server_port}"
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.thread.join)
        self.addCleanup(self.server.shutdown)
        self.workspace = pathlib.Path(self.temp.name) / "workspace"
        self.workspace.mkdir()
        self.binding_path = pathlib.Path(self.temp.name) / "binding.json"
        self.binding_path.write_text(
            json.dumps(
                {
                    "agent": {"name": "w1", "role": "worker"},
                    "bindingToken": "bt-test",
                    "matrix": {
                        "homeserverUrl": self.base,
                        "accessToken": "matrix-test",
                        "userId": "@w1:test",
                    },
                    "expiresAt": "2099-01-01T00:00:00Z",
                }
            ),
            encoding="utf-8",
        )
        self.state.tasks = [
            {
                "id": "exec-1",
                "title": "Create a file",
                "description": "Create hello.txt in the workspace.",
                "status": "assigned",
                "assignee_id": "w1",
            }
        ]

    def _script(self, body: str) -> pathlib.Path:
        path = pathlib.Path(self.temp.name) / "fake-qwen"
        path.write_text("#!/bin/sh\n" + body + "\n", encoding="utf-8")
        path.chmod(0o755)
        return path

    def _run(self, qwen_script: pathlib.Path):
        return worker.main(
            [
                "--binding",
                str(self.binding_path),
                "--api-base",
                self.base,
                "--workspace",
                str(self.workspace),
                "--qwen-bin",
                str(qwen_script),
                "--claim-ttl",
                "3600",
                "--once",
                "--poll-seconds",
                "0",
            ]
        )

    def test_claims_runs_and_submits_success(self):
        script = self._script("printf 'QWEN_CODE_OK\\n'\nexit 0")
        self.assertEqual(self._run(script), 0)
        claim = next(r for r in self.state.requests if r["path"].endswith("/claim"))
        self.assertEqual(claim["body"]["holder_type"], "external")
        self.assertEqual(claim["body"]["holder_id"], "w1")
        self.assertEqual(self.state.progress, 1)
        self.assertEqual(len(self.state.submissions), 1)
        submission = self.state.submissions[0]
        self.assertEqual(submission["result_status"], "SUCCESS")
        self.assertIn("QWEN_CODE_OK", submission["result"]["output"])
        self.assertEqual(self.state.joined, ["!room:test"])
        task_list = next(r for r in self.state.requests if r["path"] == "/api/v1/tasks")
        self.assertEqual(task_list["query"]["assignee_id"], ["w1"])
        self.assertEqual(task_list["query"]["status"], ["assigned"])

    def test_failed_qwen_run_is_submitted_as_revision_needed(self):
        script = self._script("echo boom >&2\nexit 7")
        self.assertEqual(self._run(script), 0)
        self.assertEqual(len(self.state.submissions), 1)
        submission = self.state.submissions[0]
        self.assertEqual(submission["result_status"], "REVISION_NEEDED")
        self.assertEqual(submission["result"]["exit_code"], 7)
        self.assertIn("boom", submission["result"]["error"])

    def test_binding_requires_worker_role(self):
        data = json.loads(self.binding_path.read_text(encoding="utf-8"))
        data["agent"]["role"] = "assistant"
        path = pathlib.Path(self.temp.name) / "assistant.json"
        path.write_text(json.dumps(data), encoding="utf-8")
        with self.assertRaises(worker.BridgeError):
            worker.load_binding(path)

    def test_rejects_expired_binding(self):
        data = json.loads(self.binding_path.read_text(encoding="utf-8"))
        data["expiresAt"] = "2000-01-01T00:00:00Z"
        path = pathlib.Path(self.temp.name) / "expired.json"
        path.write_text(json.dumps(data), encoding="utf-8")
        binding = worker.load_binding(path)
        self.assertTrue(worker.binding_is_expired(binding))


if __name__ == "__main__":
    unittest.main()
