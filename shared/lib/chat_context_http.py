"""On-demand room context endpoint for Python Harness HTTP servers."""
from contextlib import contextmanager
import hmac
import threading
import json
from urllib.parse import parse_qs, urlsplit

PATH = "/api/v1/chat/context"


def context_handler(base_class, token_callable, request_callable, *, allow_topic_purge=False):
    """Extend a Harness handler without changing its health or SDK routes.

    request_callable(room_id, action) owns the room -> native thread binding.
    A usage-only adapter must not accept mutations and returns read_only=True.
    """
    class ContextHandler(base_class):
        def do_GET(self):
            url = urlsplit(self.path)
            if url.path == PATH:
                self._context("get", url)
            else:
                super().do_GET()

        def do_POST(self):
            url = urlsplit(self.path)
            if allow_topic_purge and url.path == PATH + "/purge":
                self._context("purge", url)
            elif url.path in (PATH + "/compact", PATH + "/cancel"):
                self._context(url.path.rsplit("/", 1)[1], url)
            elif hasattr(super(), "do_POST"):
                super().do_POST()
            else:
                self.send_error(404)

        def _context(self, action, url):
            token = token_callable()
            if not token or (action != "purge" and not hmac.compare_digest(
                self.headers.get("Authorization", "").encode(),
                b"Bearer " + hmac.digest(token.encode(), b"agentteams:chat-context:v1", "sha256").hex().encode(),
            )):
                return self._context_reply(401, {})
            try:
                if action == "get":
                    room, = parse_qs(url.query)["room_id"]
                else:
                    n = int(self.headers.get("Content-Length", "0"))
                    if not 0 < n <= 4096:
                        return self._context_reply(400, {})
                    self.connection.settimeout(5)
                    room = json.loads(self.rfile.read(n))["room_id"]
                if not isinstance(room, str) or not room.startswith("!") or len(room) > 255:
                    return self._context_reply(400, {})
            except (KeyError, TypeError, ValueError, OSError, RecursionError):
                return self._context_reply(400, {})
            if action == "purge":
                # A read/compact token cannot authorize deletion, even in the same room.
                scope = ("agentteams:topic-purge:v1:" + room).encode()
                expected = "Bearer " + hmac.digest(token.encode(), scope, "sha256").hex()
                if not hmac.compare_digest(self.headers.get("Authorization", "").encode(), expected.encode()):
                    return self._context_reply(401, {})
            try:
                result = request_callable(room, action)
            except Exception:
                return self._context_reply(503, {"status": "unavailable"})
            if action == "purge":
                ok = isinstance(result, dict) and result.get("purged") is True
                return self._context_reply(200 if ok else 409, {"purged": ok})
            self._context_reply(200, result)

        def _context_reply(self, status, result):
            data = json.dumps(result).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    return ContextHandler


class RoomContextControl:
    """Serialize native maintenance with regular turns in each room.

    read(room) returns (opaque session identity, public counts). compact(room,
    identity) must complete native persistence or raise. No process-wide poller.
    """

    def __init__(self, read, compact):
        self.read, self.compact = read, compact
        self.condition = threading.Condition()
        self.busy = set()
        self.jobs = {}
        self.finished = {}

    @contextmanager
    def turn(self, room):
        with self.condition:
            self.condition.wait_for(lambda: room not in self.jobs and room not in self.busy)
            self.busy.add(room)
            self.finished.pop(room, None)
        success = False
        try:
            yield
            success = True
        finally:
            with self.condition:
                self.busy.remove(room)
                if room in self.jobs:
                    if success:
                        self._start(room)
                    else:
                        self.finished[room] = (self.jobs.pop(room), "failed")
                self.condition.notify_all()

    def request(self, room, action):
        with self.condition:
            session, usage = self.read(room)
            busy = room in self.busy
            if action == "cancel" and busy:
                self.jobs.pop(room, None)
            if room in self.jobs:
                return {**usage, "status": "queued" if busy else "compacting"}
            if not session:
                return {"status": "unavailable"}
            completed, result = self.finished.get(room, (None, None))
            if completed != session:
                result = None
            if action == "compact" and result != "ready":
                if usage.get("read_only"):
                    return {"status": "unsupported", "read_only": True}
                self.jobs[room] = session
                if not busy:
                    self._start(room)
                return {**usage, "status": "queued" if busy else "compacting"}
            status = "busy" if busy else result or "ready"
            if status == "ready" and "used_tokens" not in usage:
                status = "unavailable"
            return {**usage, "status": status}

    def _start(self, room):
        session = self.jobs[room]

        def worker():
            status = "failed"
            try:
                current, usage = self.read(room)
                if current == session and not usage.get("read_only"):
                    self.compact(room, session)
                    status = "ready"
            except Exception as error:
                print(f"Context optimization failed: {type(error).__name__}", flush=True)
            finally:
                with self.condition:
                    self.finished[room] = (self.jobs.pop(room), status)
                    self.condition.notify_all()

        try:
            threading.Thread(target=worker, daemon=True).start()
        except RuntimeError:
            self.finished[room] = (self.jobs.pop(room), "failed")
            self.condition.notify_all()
