import hmac
import json
import sys
import threading
import unittest
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
from chat_context_http import PATH, context_handler


class Health(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(204)
        self.end_headers()

    def log_message(self, *args):
        pass


class TestContextHTTP(unittest.TestCase):
    def test_authorization_and_routing(self):
        seen = []

        def query(room, action):
            seen.append((room, action))
            return {"status": "queued"}

        with ThreadingHTTPServer(("127.0.0.1", 0), context_handler(Health, lambda: "agent", query)) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                def send(method, path, auth="", body=None):
                    client = HTTPConnection(*server.server_address, timeout=2)
                    client.request(method, path, body, headers={"Authorization": auth})
                    res = client.getresponse()
                    data = res.read()
                    client.close()
                    if res.status == 200:
                        self.assertEqual(json.loads(data), {"status": "queued"})
                    return res.status

                key = "Bearer " + hmac.digest(b"agent", b"agentteams:chat-context:v1", "sha256").hex()
                body = '{"room_id":"!dm:test"}'
                self.assertEqual(send("GET", "/healthz"), 204)
                self.assertEqual(send("GET", PATH), 401)
                self.assertEqual(send("POST", PATH+"/compact", "Bearer agent", body), 401)
                self.assertEqual(send("POST", PATH+"/compact", key, "[]"), 400)
                self.assertEqual(send("GET", PATH+"?room_id=%21dm%3Atest", key), 200)
                for op in ("compact", "cancel"):
                    self.assertEqual(send("POST", PATH+"/"+op, key, body), 200)
                self.assertEqual(seen, [("!dm:test", a) for a in ("get", "compact", "cancel")])
            finally:
                server.shutdown()

    def test_purge_is_room_bound_and_requires_opt_in(self):
        seen = []
        def dispatch(room, action):
            seen.append((room, action))
            return {"purged": len(seen) > 1}
        for enabled in (False, True):
            handler = context_handler(Health, lambda: "agent", dispatch, allow_topic_purge=enabled)
            with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
                threading.Thread(target=server.serve_forever, daemon=True).start()
                try:
                    def send(scope):
                        auth = "Bearer " + hmac.digest(b"agent", scope, "sha256").hex()
                        client = HTTPConnection(*server.server_address, timeout=2)
                        client.request("POST", PATH + "/purge", '{"room_id":"!a:test"}', {"Authorization": auth})
                        response = client.getresponse()
                        response.read()
                        client.close()
                        return response.status
                    valid = b"agentteams:topic-purge:v1:!a:test"
                    if not enabled:
                        self.assertEqual(send(valid), 404)
                        continue
                    self.assertEqual(send(b"agentteams:chat-context:v1"), 401)
                    self.assertEqual(send(b"agentteams:topic-purge:v1:!b:test"), 401)
                    self.assertEqual(send(valid), 409)
                    self.assertEqual(send(valid), 200)
                finally:
                    server.shutdown()
        self.assertEqual(seen, [("!a:test", "purge")] * 2)
