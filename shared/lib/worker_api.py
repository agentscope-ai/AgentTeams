"""Worker-owned HTTP entry. No Controller or Matrix request path."""
import hashlib
import ipaddress
import json
import os
import re
import socket
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

PORT = 18961
LIMIT = 128 * 1024
PATH = "/v1/chat/completions"


def trusted_peer(peer, gateway):
    try:
        addr = ipaddress.ip_address(peer)
        return (addr.is_private and not addr.is_loopback and
                any(row[4][0] == peer for row in socket.getaddrinfo(
                    gateway, None, socket.AF_INET, socket.SOCK_STREAM)))
    except (ValueError, OSError):
        return False


def read_body(handler):
    # Envoy normally sends chunked bodies, including for small requests.
    lengths = handler.headers.get_all("Content-Length", [])
    encodings = handler.headers.get_all("Transfer-Encoding", [])
    if not encodings and len(lengths) == 1:
        size = int(lengths[0])
        if 0 < size <= LIMIT:
            data = handler.rfile.read(size)
            if len(data) == size:
                return data
    if lengths or [x.lower() for x in encodings] != ["chunked"]:
        raise ValueError()
    data = bytearray()
    for _ in range(4096):
        line = handler.rfile.readline(32)
        if not re.fullmatch(rb"[0-9a-fA-F]+\r\n", line):
            raise ValueError()
        size = int(line, 16)
        if len(data) + size > LIMIT:
            raise ValueError()
        data.extend(handler.rfile.read(size))
        if handler.rfile.read(2) != b"\r\n":
            raise ValueError()
        if not size:
            return data
    raise ValueError()


def validate(body, name):
    if (not isinstance(body, dict) or set(body) - {"model", "messages", "stream"}
            or body.get("model") != name or type(body.get("stream", False)) is not bool):
        raise ValueError()
    messages = body.get("messages")
    if not isinstance(messages, list) or not 1 <= len(messages) <= 64:
        raise ValueError()
    for m in messages:
        if (not isinstance(m, dict) or set(m) != {"role", "content"}
                or m["role"] not in ("developer", "system", "user", "assistant")
                or not isinstance(m["content"], str) or not m["content"].strip()):
            raise ValueError()
    if messages[-1]["role"] != "user":
        raise ValueError()
    return messages


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def setup(self):
        self.request.settimeout(12)
        super().setup()

    def send_json(self, code, obj):
        data = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def fail(self, code, kind, message):
        self.send_json(code, {"error": {"type": kind, "code": kind, "message": message}})

    def do_GET(self):
        if self.path == "/_agentteams/ready" and trusted_peer(self.client_address[0], self.server.gateway):
            return self.send_json(200, {"worker": self.server.worker, "version": 1})
        return self.send_json(404, {})

    def do_POST(self):
        srv = self.server
        if self.path != PATH:
            return self.fail(404, "not_found", "Unknown endpoint")
        # Never trust X-Forwarded-For. Require both the gateway socket peer and
        # the consumer identity assigned by the route-specific key-auth plugin.
        ids = self.headers.get_all("x-mse-consumer", [])
        if (not trusted_peer(self.client_address[0], srv.gateway) or len(ids) != 1
                or self.headers.get("Host", "").split(":")[0].split(".")[0] != srv.worker
                or not re.fullmatch(srv.prefix + r"[a-f0-9]{24}", ids[0])):
            return self.fail(403, "forbidden", "Higress authentication required")
        try:
            body = json.loads(read_body(self))
            messages = validate(body, srv.worker)
        except (ValueError, OSError, RecursionError):
            return self.fail(400, "invalid_request_error", "Expected this Worker model, text messages and optional stream")
        if not srv.slot.acquire(False):
            return self.fail(429, "rate_limit_error", "Worker API busy")
        try:
            answer = srv.adapter(messages)
            if not isinstance(answer, str) or not answer.strip():
                raise ValueError()
        except TimeoutError:
            return self.fail(504, "timeout", "Worker timed out")
        except Exception:
            return self.fail(502, "worker_error", "Native Harness invocation failed")
        finally:
            srv.slot.release()
        result = dict(id="chatcmpl-" + uuid.uuid4().hex, created=int(time.time()), model=srv.worker)
        msg = {"role": "assistant", "content": answer}
        if not body.get("stream"):
            return self.send_json(200, dict(result, object="chat.completion",
                                           choices=[dict(index=0, message=msg, finish_reason="stop")]))
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        # Final-answer SSE. Never forward reasoning, tool events or diagnostics.
        for delta, stop in ((msg, None), ({}, "stop")):
            event = dict(result, object="chat.completion.chunk",
                         choices=[dict(index=0, delta=delta, finish_reason=stop)])
            self.wfile.write(b"data: " + json.dumps(event).encode() + b"\n\n")
        self.wfile.write(b"data: [DONE]\n\n")


def server(address, worker, gateway, adapter):
    http = ThreadingHTTPServer(address, Handler)
    http.worker = worker
    http.gateway = gateway
    http.slot = threading.Lock()
    http.prefix = "wi-" + hashlib.sha256(worker.encode()).hexdigest()[:16] + "-"
    http.adapter = adapter
    return http


def listener(runtime):
    from worker_api_adapters import adapter_for
    name = os.environ.get("AGENTTEAMS_WORKER_CR_NAME")
    gateway = urlsplit(os.environ.get("AGENTTEAMS_AI_GATEWAY_URL", "")).hostname
    adapter = adapter_for(runtime)
    if not name or not gateway or not adapter:
        return None
    return server(("0.0.0.0", PORT), name, gateway, adapter)


if __name__ == "__main__":
    import sys
    http = listener(sys.argv[1])
    if http:
        http.serve_forever()
