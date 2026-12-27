"""Private per-Worker ChatGPT broker. Only the local admin socket handles OAuth."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import signal
import socket
import socketserver
import subprocess
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlencode
import uuid

import httpx
import jwt

from chatgpt_session import WorkerSession, AuthorizationError, RESOURCE, ACCOUNTS, DIRECT

ISSUER = "https://auth.openai.com"
AUTHORIZE = ISSUER + "/api/accounts/authorize"
SOCKET = "/run/agentteams-oauth.sock"
PORT = 16487
UID = 10302
RUNTIMES = {"qwenpaw-chatgpt": "qwenpaw", "deepseek-harness-chatgpt": "deepseek-harness"}


def write_private(path, data):
    temp = path.with_suffix(".tmp")
    with temp.open("w") as out:
        os.fchmod(out.fileno(), 0o600)
        json.dump(data, out)
        out.flush()
        os.fsync(out.fileno())
    os.replace(temp, path)


class Broker:
    def __init__(self, root, http):
        self.root = root
        self.http = http
        self.pending = self.session = None
        self.credential = root / "session.json"
        self.disabled = root / "disabled"
        self.profile = root / "registration.json"
        self.stop_turns = lambda: None
        if not self.profile.exists():
            write_private(self.profile, {"host": uuid.uuid4().urn})
        self.registration = json.loads(self.profile.read_text())
        # A restored QwenPaw workspace can start accepting messages before
        # its provider is reloaded. Keep the loopback-only key stable per UID.
        if not self.registration.get("loopback"):
            self.registration["loopback"] = secrets.token_urlsafe(32)
            write_private(self.profile, self.registration)
        self.local_key = self.registration["loopback"]
        if self.credential.exists():
            tokens = json.loads(self.credential.read_text())
            self.session = self.load(tokens, time.time() - self.credential.stat().st_mtime)

    def load(self, tokens, elapsed=0):
        return WorkerSession(self.registration["client"], tokens, self.http, elapsed=elapsed,
                             persist=lambda value: write_private(self.credential, value))

    @property
    def active(self):
        return self.session is not None and self.session.active and not self.disabled.exists()

    def start(self, ticket, port):
        if self.pending or self.session or not re.fullmatch(r"[0-9]{1,5}(/dashboard)?", port):
            raise ValueError()
        if not 1 <= int(port.split("/")[0]) <= 65535:
            raise ValueError()
        verifier = secrets.token_urlsafe(48)
        challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("=")
        params = dict(client_id=self.registration.get("client", "dynamic_agent_client"),
                      ext_agent_host_id=self.registration["host"], agent_name_hint="AgentTeams",
                      response_type="code", redirect_uri=f"http://127.0.0.1:{port}/subscription-callback.html",
                      scope="openid profile email offline_access resource.invoke " + DIRECT, resource=RESOURCE,
                      state=secrets.token_urlsafe(32), nonce=secrets.token_urlsafe(32),
                      code_challenge_method="S256", code_challenge=challenge)
        self.pending = (ticket, time.monotonic() + 600, verifier, params)
        return {"url": AUTHORIZE + "?" + urlencode(params)}

    def finish(self, ticket, query):
        if not self.pending or self.pending[0] != ticket:
            raise ValueError()
        _, _, verifier, params = self.pending
        values = parse_qs(query, max_num_fields=16)
        if any(len(v) != 1 for v in values.values()) or values.get("state") != [params["state"]]:
            raise ValueError()
        self.pending = None
        if "error" in values or "code" not in values:
            raise ValueError()
        client = values.get("client_id", [params["client_id"]])[0]
        if client == "dynamic_agent_client" or self.registration.get("client", client) != client:
            raise ValueError()
        result = self.http.post(ACCOUNTS + "/token", timeout=15, data=dict(
            grant_type="authorization_code", client_id=client, code=values["code"][0],
            code_verifier=verifier, redirect_uri=params["redirect_uri"], resource=RESOURCE))
        result.raise_for_status()
        tokens = result.json()
        try:
            key = jwt.PyJWKClient(ISSUER + "/.well-known/jwks.json", timeout=10).get_signing_key_from_jwt(tokens["id_token"])
            identity = jwt.decode(tokens["id_token"], key.key, algorithms=["RS256"], audience=client,
                                  issuer=ISSUER, options={"require": ["sub", "exp", "nonce"]})
            if identity["nonce"] != params["nonce"] or self.registration.get("sub", identity["sub"]) != identity["sub"]:
                raise ValueError()
            self.registration.update(client=client, sub=identity["sub"])
            saved = {k: tokens[k] for k in ("refresh_token", "access_token", "expires_in", "scope")}
            session = self.load(saved)
            write_private(self.profile, self.registration)
            write_private(self.credential, saved)
            self.disabled.unlink(missing_ok=True)
            self.session = session
        except Exception:
            if tokens.get("refresh_token"):
                self.http.post(ACCOUNTS + "/revoke", timeout=10, data=dict(
                    token=tokens["refresh_token"], client_id=client, token_type_hint="refresh_token"))
            raise
        return {"authenticated": True}

    def action(self, op, ticket, value):
        if not re.fullmatch("[a-f0-9]{32}", ticket):
            raise ValueError()
        if self.pending and time.monotonic() >= self.pending[1]:
            self.pending = None
        if op == "status":
            return {"authenticated": self.active, "reason": "pending" if self.pending else ""}
        if op == "cancel":
            if self.active:
                raise ValueError()
            if self.pending and self.pending[0] == ticket:
                self.pending = None
            return {}
        if op == "start":
            return self.start(ticket, value)
        if op == "submit":
            return self.finish(ticket, value)
        if op == "models" and self.active:
            return {"models": [{"id": slug, "name": slug, "efforts": []}
                               for slug in self.session.models() if re.fullmatch("[a-z0-9._-]{1,96}", slug)]}
        if op == "logout":
            self.pending = None
            self.disabled.touch(mode=0o600)
            self.stop_turns()
            if self.session:
                self.session.logout()
                self.credential.unlink(missing_ok=True)
                self.session = None
            return {"authenticated": False}
        raise ValueError()


class Control(socketserver.StreamRequestHandler):
    timeout = 5

    def handle(self):
        try:
            args = json.loads(self.rfile.readline(8192))
            result = self.server.broker.action(*args)
            self.wfile.write(json.dumps(result).encode() + b"\n")
        except Exception:
            return


class Responses(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        b = self.server.broker
        if self.path != "/v1/responses" or self.headers.get("Authorization") != "Bearer " + b.local_key:
            return self.send_error(403)
        session = b.session
        if not b.active or session is None:
            return self.send_error(401)
        try:
            size = int(self.headers["Content-Length"])
            if not 0 < size <= 16 * 1024 * 1024:
                return self.send_error(413)
            body = json.loads(self.rfile.read(size))
            if isinstance(body.get("input"), str):
                body["input"] = [{"role": "user", "content": body["input"]}]
            for item in body["input"]:
                if isinstance(item, dict) and item.get("role") == "system":
                    item["role"] = "developer"
            body.setdefault("instructions", "Follow the user's instructions.")
            if not body.get("tools"):
                body.pop("tool_choice", None)
            events = session.events(body)
            first = next(events)
        except AuthorizationError as e:
            print("Subscription request failed:", str(e), file=sys.stderr, flush=True)
            return self.send_error(429 if str(e).endswith("429") else 401 if not session.active else 502)
        except Exception as e:
            print("Subscription request failed:", type(e).__name__, file=sys.stderr, flush=True)
            return self.send_error(502)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        try:
            self.wfile.write((first + "\n").encode())
            for line in events:
                self.wfile.write((line + "\n").encode())
        finally:
            events.close()


class QuietServer(ThreadingHTTPServer):
    def handle_error(self, *args):
        pass


def stop_runtime(child):
    if child is None:
        return
    if child.poll() is None:
        try:
            os.killpg(child.pid, signal.SIGTERM)
            child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()
        except ProcessLookupError:
            child.wait()
    # The runtime supervisor, native tools and MCP can each create a new
    # session. Reap orphaned descendants adopted by the container init.
    if os.getpid() != 1:
        return
    deadline = time.monotonic() + 3
    while True:
        try:
            while os.waitpid(-1, os.WNOHANG)[0]:
                pass
        except ChildProcessError:
            return
        if time.monotonic() >= deadline:
            raise RuntimeError("runtime shutdown incomplete")
        for entry in Path("/proc").glob("[0-9]*"):
            try:
                if entry.stat().st_uid == UID:
                    os.kill(int(entry.name), signal.SIGKILL)
            except ProcessLookupError:
                pass
            except FileNotFoundError:
                pass
        time.sleep(0.05)


def serve(runtime):
    root = Path("/var/lib") / runtime
    if os.getuid() or not root.is_mount() or root.stat().st_uid != 0:
        raise ValueError()
    os.umask(0o077)
    root.chmod(0o700)
    broker = Broker(root, httpx.Client(trust_env=False))
    Path(SOCKET).unlink(missing_ok=True)
    with socketserver.UnixStreamServer(SOCKET, Control) as ctl, QuietServer(("127.0.0.1", PORT), Responses) as api:
        ctl.broker = api.broker = broker
        ctl.timeout = 0.4
        threading.Thread(target=api.serve_forever, daemon=True).start()
        home = "/home/member"
        env = dict(os.environ, HOME=home, AGENTTEAMS_WORKER_GATEWAY_KEY=broker.local_key,
                   DEEPSEEK_BASE_URL=f"http://127.0.0.1:{PORT}/v1", DEEPSEEK_API_KEY=broker.local_key,
                   DSH_MODEL_API="openai-responses")
        if runtime == "deepseek-harness-chatgpt":
            env["MC_CONFIG_DIR"] = home + "/.mc"
        entry = "/opt/agentteams/scripts/" + RUNTIMES[runtime] + "-worker-entrypoint.sh"
        child = None
        stopping = False

        def stop():
            nonlocal child
            stop_runtime(child)
            child = None

        def terminate(*_):
            nonlocal stopping
            stopping = True

        broker.stop_turns = stop
        signal.signal(signal.SIGTERM, terminate)
        signal.signal(signal.SIGINT, terminate)
        try:
            while not stopping:
                if child and not broker.active:
                    stop()
                if broker.active and child is None:
                    child = subprocess.Popen(["/bin/bash", entry], cwd=home, env=env, user=UID, group=UID,
                                             extra_groups=[], start_new_session=True, umask=0o022)
                if child and child.poll() is not None:
                    if broker.active:
                        return child.returncode or 1
                    child = None
                ctl.handle_request()
        finally:
            stop()


def main():
    runtime = os.environ["AGENTTEAMS_BROWSER_SUBSCRIPTION"]
    if runtime not in RUNTIMES:
        raise ValueError()
    if sys.argv[1:] == ["serve"]:
        return serve(runtime)
    op, ticket = sys.argv[1:]
    value = sys.stdin.readline(4098).rstrip("\n") if op in ("start", "submit") else ""
    with socket.socket(socket.AF_UNIX) as peer:
        peer.settimeout(45)
        peer.connect(SOCKET)
        peer.sendall(json.dumps([op, ticket, value]).encode() + b"\n")
        print(json.dumps(json.loads(peer.makefile().readline(65536))))


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception:
        sys.exit(1)
