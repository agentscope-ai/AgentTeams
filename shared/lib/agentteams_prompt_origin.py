"""Bind a prompt edit to the Matrix input of an isolated native turn."""

import base64
from collections import OrderedDict
from contextlib import contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import socket
import stat
import struct
import subprocess
import tempfile
from threading import Lock, Thread
import time


def _b64(value):
    return base64.urlsafe_b64encode(value).rstrip(b"=").decode("ascii")


def _sign(key, claims):
    payload = _b64(json.dumps(claims, separators=(",", ":")).encode())
    if stat.S_ISSOCK(key.stat().st_mode):
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as signer:
            signer.settimeout(2)
            signer.connect(str(key))
            signer.sendall(payload.encode("ascii") + b"\n")
            encoded = signer.makefile("rb").readline(129).strip()
        if len(encoded) != 86 or len(base64.urlsafe_b64decode(encoded + b"==")) != 64:
            raise ValueError("Expected a valid Ed25519 signature from the protected signer")
        return payload + "." + encoded.decode("ascii")
    with os.fdopen(os.memfd_create("agentteams-prompt-origin"), "w+b") as message:
        message.write(payload.encode("ascii"))
        message.flush()
        message.seek(0)
        signature = subprocess.run(
            ["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", str(key),
             "-in", f"/proc/self/fd/{message.fileno()}"],
            pass_fds=(message.fileno(),), capture_output=True, check=True, timeout=2,
        ).stdout
    if len(signature) != 64:
        raise ValueError("Expected an Ed25519 signature")
    return payload + "." + _b64(signature)


def _claims(request, agent, event_id):
    if not isinstance(request, dict) or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?",
                                                        str(request.get("target", ""))):
        raise ValueError("Invalid prompt target")
    claims = {"target": request["target"], "method": request.get("method")}
    if claims["method"] == "PUT":
        etag = request.get("etag")
        digest = request.get("contentSha256")
        if (not isinstance(etag, str) or not 0 < len(etag) <= 256
                or not isinstance(digest, str) or not re.fullmatch(r"[a-f0-9]{64}", digest)):
            raise ValueError("Invalid prompt revision")
        claims.update(etag=etag, contentSha256=digest)
    elif claims["method"] != "GET":
        raise ValueError("Invalid prompt method")
    now = int(time.time())
    return dict(claims, sourceEventId=event_id, leader=agent, nonce=_b64(secrets.token_bytes(16)),
                issuedAt=now, expiresAt=now + 45)


@contextmanager
def prompt_origin_relay(key, agent, source_event, tool_uid, *, active=lambda: True):
    """Expose a short-lived socket to an OS principal reserved for this one turn."""
    key = Path(key)
    info = key.stat()
    if (os.geteuid() != 0 or tool_uid <= 0 or not (stat.S_ISREG(info.st_mode) or stat.S_ISSOCK(info.st_mode))
            or info.st_uid != 0 or info.st_mode & 0o077):
        raise ValueError("Prompt delegation requires a protected key and isolated tool user")
    if not source_event.startswith("$") or len(source_event) > 512:
        raise ValueError("Prompt delegation requires a Matrix source event")

    with tempfile.TemporaryDirectory(prefix="at-prompt-origin-", dir="/tmp") as directory:
        os.chmod(directory, 0o711)
        path = str(Path(directory) / "relay")
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as server:
            server.bind(path)
            os.chown(path, tool_uid, -1)
            os.chmod(path, 0o600)
            server.listen(4)

            def serve():
                while True:
                    try:
                        connection, _ = server.accept()
                    except OSError:
                        return
                    with connection, connection.makefile("rb") as stream:
                        connection.settimeout(2)
                        try:
                            _, uid, _ = struct.unpack("3i", connection.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
                            if uid != tool_uid or not active():
                                raise ValueError("Prompt request belongs to another turn")
                            raw = stream.readline(4097)
                            if len(raw) > 4096 or not raw.endswith(b"\n"):
                                raise ValueError("Invalid prompt origin request")
                            token = _sign(key, _claims(json.loads(raw), agent, source_event))
                            if active():
                                connection.sendall(json.dumps(token).encode() + b"\n")
                        except (OSError, ValueError, subprocess.SubprocessError):
                            continue

            worker = Thread(target=serve, daemon=True)
            worker.start()
            try:
                yield path
            finally:
                server.shutdown(socket.SHUT_RDWR)
                worker.join(timeout=5)


class PromptInputs:
    def __init__(self):
        self._next = None
        self._inputs = OrderedDict()
        self._lock = Lock()

    def observe(self, since, payload, team_room):
        """Accept live events only from contiguous Matrix sync responses."""
        with self._lock:
            next_batch = payload.get("next_batch")
            contiguous = bool(since and since == self._next)
            self._next = next_batch if isinstance(next_batch, str) else None
            if not contiguous:
                return
            timeline = payload.get("rooms", {}).get("join", {}).get(team_room, {}).get("timeline", {})
            if timeline.get("limited"):
                return
            for event in timeline.get("events", []):
                event_id = event.get("event_id")
                sender = event.get("sender")
                content = event.get("content") or {}
                body = content.get("body")
                if (event.get("type") != "m.room.message" or content.get("msgtype") != "m.text"
                        or event.get("unsigned", {}).get("redacted_because")
                        or not isinstance(event_id, str) or not event_id.startswith("$")
                        or not isinstance(sender, str) or not sender.startswith("@")
                        or not isinstance(body, str) or not body.strip()):
                    continue
                digest = hashlib.sha256(body.strip().encode()).digest()
                self._inputs.setdefault(event_id, (team_room, sender, digest))
                if len(self._inputs) > 512:
                    self._inputs.popitem(last=False)

    def take(self, event):
        """Claim the live input when the native turn begins."""
        body = event.get("body")
        if not isinstance(body, str):
            return ""
        with self._lock:
            event_id = event["event_id"]
            digest = hashlib.sha256(body.strip().encode()).digest()
            if self._inputs.get(event_id) == (event["room_id"], event["sender"], digest):
                self._inputs[event_id] = None
                return event_id
            return ""
