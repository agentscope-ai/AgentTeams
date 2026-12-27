"""Durable Matrix receipts for committed native input and Manager turn completion."""
from __future__ import annotations

import argparse
from contextlib import closing, contextmanager, nullcontext
import hashlib
import json
import logging
import os
from pathlib import Path
import sqlite3
import subprocess
import threading
from urllib.parse import quote, urlencode
from urllib.request import Request, urlopen

RECEIPT_TYPE = "com.agentteams.session_receipt"

# RPC frames construct fresh Receipts objects for the same durable outbox.
_inbox_lock = threading.Lock()
_inbox_drains: dict[Path, bool] = {}  # True requests one more pass after the current snapshot.


class Receipts:
    def __init__(self, workspace):
        self.workspace = Path(workspace)
        self.path = self.workspace / ".agentteams/message-receipts.sqlite"
        self.path.parent.mkdir(parents=True, exist_ok=True)
        with self.connect() as db:
            db.executescript("""
                CREATE TABLE IF NOT EXISTS receipts (
                    room TEXT NOT NULL, event TEXT NOT NULL, status TEXT NOT NULL,
                    delivered INTEGER NOT NULL DEFAULT 0, trace_context TEXT,
                    PRIMARY KEY(room,event,status));
                CREATE TABLE IF NOT EXISTS direct_runs (
                    agent TEXT NOT NULL, room TEXT NOT NULL, event TEXT NOT NULL, sender TEXT NOT NULL,
                    PRIMARY KEY(agent,room,event));
                CREATE TABLE IF NOT EXISTS committed (event TEXT PRIMARY KEY);
                CREATE TABLE IF NOT EXISTS state (key TEXT PRIMARY KEY, value TEXT);
                CREATE TABLE IF NOT EXISTS sources (
                    anchor TEXT NOT NULL, event TEXT NOT NULL, PRIMARY KEY(anchor,event));
            """)
            db.execute("BEGIN IMMEDIATE")
            if "trace_context" not in {row[1] for row in db.execute("PRAGMA table_info(receipts)")}:
                db.execute("ALTER TABLE receipts ADD COLUMN trace_context TEXT")

    @contextmanager
    def connect(self):
        with closing(sqlite3.connect(self.path, timeout=10)) as db, db:
            yield db

    def enqueue(self, room, event, status="read", *, trace_context=None):
        if not room.startswith("!") or not event.startswith("$") or status not in {"read", "received", "completed"}:
            return
        with self.connect() as db:
            encoded = json.dumps(trace_context) if trace_context else None
            db.execute("""INSERT INTO receipts(room,event,status,trace_context) VALUES(?,?,?,?)
                ON CONFLICT(room,event,status) DO UPDATE
                SET trace_context=COALESCE(receipts.trace_context,excluded.trace_context)""", (room, event, status, encoded))
            if status == "completed":
                db.execute("DELETE FROM direct_runs WHERE room=? AND event=?", (room, event))
            if status == "received" and db.execute("SELECT 1 FROM committed WHERE event=?", (event,)).fetchone():
                db.execute("INSERT OR IGNORE INTO receipts(room,event,status) VALUES(?,?,'read')", (room, event))

    def start_direct(self, agent, room, event, sender):
        """Journal only Matrix references. Re-read the source with current credentials on restart."""
        with self.connect() as db:
            db.execute("""INSERT OR IGNORE INTO direct_runs(agent,room,event,sender)
                SELECT ?,?,?,? WHERE NOT EXISTS (
                    SELECT 1 FROM receipts WHERE room=? AND event=? AND status='completed')""",
                       (agent, room, event, sender, room, event))

    def finish_direct(self, agent, room, event):
        """A stopped or failed turn is terminal without a successful delivery receipt."""
        with self.connect() as db:
            db.execute("DELETE FROM direct_runs WHERE agent=? AND room=? AND event=?", (agent, room, event))

    def pending_direct(self, agent):
        with self.connect() as db:
            return db.execute("SELECT room,event,sender FROM direct_runs WHERE agent=? ORDER BY rowid",
                              (agent,)).fetchall()

    def acknowledge_inbox(self, room, event, *, wake=None):
        """Record a read after the caller has durably saved the input."""
        self.enqueue(room, event, "read")
        if wake is not None:
            wake.set()

    def committed(self, events):
        with self.connect() as db:
            for event in set(events):
                if not isinstance(event, str) or not event.startswith("$"):
                    continue
                db.execute("INSERT OR IGNORE INTO committed VALUES(?)", (event,))
                db.execute("INSERT OR IGNORE INTO committed SELECT event FROM sources WHERE anchor=?", (event,))
            db.execute("""INSERT OR IGNORE INTO receipts(room,event,status)
                SELECT room,event,'read' FROM receipts JOIN committed USING(event)""")

    def link(self, room, anchor, events):
        """Track only history IDs actually retained in this native input."""
        with self.connect() as db:
            db.executemany("INSERT OR IGNORE INTO sources VALUES(?,?)", [(anchor, event) for event in events])
        for event in events:
            self.enqueue(room, event, "received")

    def was_completed(self, room, event):
        """A committed/read input alone never proves its turn completed."""
        with self.connect() as db:
            return db.execute("SELECT 1 FROM receipts WHERE room=? AND event=? AND status='completed'",
                              (room, event)).fetchone() is not None

    def flush_inbox(self, request):
        """Give fast read receipts a short head start without waiting for a backlog."""
        with self.connect() as db:
            if not db.execute("SELECT 1 FROM receipts WHERE delivered=0 AND status='read' LIMIT 1").fetchone():
                return

        def drain():
            try:
                while True:
                    self.flush(request, read_only=True)
                    with _inbox_lock:
                        if not _inbox_drains[self.path]:
                            del _inbox_drains[self.path]
                            return
                        # A commit arrived after the previous SQLite snapshot.
                        _inbox_drains[self.path] = False
            except Exception:
                with _inbox_lock:
                    del _inbox_drains[self.path]
                logging.exception("Worker inbox read receipts deferred")

        with _inbox_lock:
            if self.path in _inbox_drains:
                _inbox_drains[self.path] = True
                return
            worker = threading.Thread(target=drain, name="matrix-inbox-reads", daemon=True)
            _inbox_drains[self.path] = False
            try:
                worker.start()
            except RuntimeError:
                del _inbox_drains[self.path]
                return  # A later commit can retry the durable rows.
        # Short-lived RPC clients can exit after this call. Unconfirmed rows
        # retain their transaction IDs for the next process.
        worker.join(timeout=0.05)

    def flush(self, request, *, read_only=False):
        query = "SELECT room,event,status,trace_context FROM receipts WHERE delivered=0"
        if read_only:
            query += " AND status='read'"
        with self.connect() as db:
            pending = db.execute(query).fetchall()
        for room, event, status, stored in pending:
            txn = hashlib.sha256(json.dumps([room, event, status]).encode()).hexdigest()
            try:
                scope = nullcontext()
                if os.getenv("AGENTTEAMS_OTEL_ENABLED", "").lower() in {"true", "1"}:
                    try:
                        from at_trace_transport import reply_context
                    except ImportError:
                        pass
                    else:
                        scope = reply_context(json.loads(stored) if stored else {}, detach_if_missing=True)
                with scope:
                    request("PUT", f"/_matrix/client/v3/rooms/{quote(room, safe='')}/send/{RECEIPT_TYPE}/{txn}",
                            {"version": 1, "status": status, "m.relates_to": {"rel_type": RECEIPT_TYPE, "event_id": event}})
            except Exception:
                continue
            with self.connect() as db:
                db.execute("UPDATE receipts SET delivered=1 WHERE room=? AND event=? AND status=?", (room, event, status))



def completed_turns(payload, user_id):
    """Read terminal receipts for the same account, scoped to the joined room."""
    completed = set()
    for room_id, room in payload.get("rooms", {}).get("join", {}).items():
        for event in room.get("timeline", {}).get("events", []):
            if event.get("type") != RECEIPT_TYPE or event.get("sender") != user_id:
                continue
            if "redacted_because" in (event.get("unsigned") or {}):
                continue
            content = event.get("content")
            if not isinstance(content, dict) or content.get("status") != "completed" or content.get("version") != 1:
                continue
            relation = content.get("m.relates_to")
            if not isinstance(relation, dict) or relation.get("rel_type") != RECEIPT_TYPE:
                continue
            source = relation.get("event_id")
            if isinstance(source, str) and source.startswith("$") and len(source) > 1:
                completed.add((room_id, source))
    return completed


def matrix_request(homeserver, token):
    def request(method, path, content=None):
        req = Request(homeserver.rstrip("/") + path, method=method,
                      data=None if content is None else json.dumps(content).encode(),
                      headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"})
        with urlopen(req, timeout=35 if "/sync?" in path else 5) as response:
            return json.load(response)
    return request


def capture_audience(request, room, content):
    """Snapshot recipients before sending a new chat message; never block delivery."""
    if "com.agentteams.read_audience" in content or content.get("msgtype") not in {"m.text", "m.image", "m.file", "m.audio", "m.video"}:
        return content
    if content.get("m.relates_to", {}).get("rel_type") == "m.replace":
        return content
    try:
        joined = request("GET", f"/_matrix/client/v3/rooms/{quote(room, safe='')}/joined_members")["joined"]
        content = {**content, "com.agentteams.read_audience": {"version": 1, "members": [
            {"user_id": user, "display_name": member.get("display_name") or user, "kind": "member"}
            for user, member in joined.items()
        ]}}
    except Exception:
        pass
    return content


def openclaw_inputs(row):
    message = row.get("message", {})
    transport = message.get("__openclaw", {}).get("transport", {})
    if message.get("role") == "user" and not message.get("excludeFromContext") and transport.get("channel") in {"matrix", "agentteams-matrix"}:
        event = transport.get("messageId")
        return [event] if isinstance(event, str) and event.startswith("$") else []
    return []


def scan_inputs(receipts, runtime, offsets):
    workspace = receipts.workspace
    if runtime == "openclaw":
        for path in (workspace / ".openclaw/agents").glob("*/agent/openclaw-agent.sqlite"):
            wal = Path(str(path) + "-wal")
            version = (path.stat().st_mtime_ns, wal.stat().st_mtime_ns if wal.exists() else None)
            if offsets.get(str(path)) == version:
                continue
            result = subprocess.run(["node", str(Path(__file__).with_name("agentteams_openclaw_receipts.mjs")), str(path)],
                                    capture_output=True, text=True, check=True, timeout=15)
            receipts.committed(json.loads(result.stdout))
            offsets[str(path)] = version
        for path in (workspace / ".openclaw/agents").glob("*/sessions/*.jsonl"):
            stat = path.stat()
            key = (str(path), stat.st_ino)
            offset = offsets.get(key, 0)
            if stat.st_size < offset:
                offset = 0
            with path.open() as source:
                source.seek(offset)
                while line := source.readline():
                    if not line.endswith("\n"):
                        break
                    try:
                        receipts.committed(openclaw_inputs(json.loads(line)))
                    except ValueError:
                        break
                    offsets[key] = source.tell()
    elif runtime == "hermes":
        path = workspace / ".hermes/state.db"
        if path.exists():
            with closing(sqlite3.connect(f"file:{path}?mode=ro", uri=True)) as db:
                rows = db.execute("""SELECT platform_message_id,m.session_id FROM messages m JOIN sessions s
                    ON m.session_id=s.id WHERE s.source='matrix' AND m.role='user'
                    AND platform_message_id IS NOT NULL""").fetchall()
            from task_recovery import enabled
            if enabled():
                from worker_matrix_state import WorkerMatrix, matrix_event_key
                matrix = WorkerMatrix("hermes")
                with receipts.connect() as db:
                    pending = db.execute("""SELECT DISTINCT room,event FROM receipts
                        WHERE status='received' AND event NOT IN (SELECT event FROM committed)""").fetchall()
                native_rows = set(rows)
                committed = []
                for room, event in pending:
                    key = matrix_event_key(room, event)
                    if matrix.input(key) is None:
                        continue  # Legacy rows have no new-standard fact.
                    view = matrix.native_input(key)
                    fact = view["input"].get("native_commit") or {}
                    if (view.get("current") and fact.get("runtime") == "hermes"
                            and (event, fact.get("native_ref")) in native_rows
                            and fact.get("native_digest")):
                        committed.append(event)
                receipts.committed(committed)
                return
            receipts.committed([row[0] for row in rows])
    elif runtime in {"openhuman", "deepseek"}:
        directory = "matrix-sessions" if runtime == "openhuman" else "dsh-checkpoints"
        for path in (workspace / ".agentteams" / directory).glob("*.json"):
            data = json.loads(path.read_text())
            for item in data.get("receipts", []):
                receipts.enqueue(item["room_id"], item["event_id"])
    elif runtime in {"codex", "codex-chatgpt"}:
        if os.getenv("AGENTTEAMS_CODEX_NATIVE_INPUTS") == "1":
            from task_recovery import enabled
            if enabled():
                # The current adapter records exact native rows after the
                # Controller confirms them. Legacy local rows lack this fact.
                return
        path = workspace / "runtime/codex-bridge-state.json"
        if path.exists():
            for record in json.loads(path.read_text()).get("events", {}).values():
                if record.get("input_checkpointed"):
                    event = record["event"]
                    for event_id in event.get("session_source_event_ids", [event["event_id"]]):
                        receipts.enqueue(event["room_id"], event_id)
    elif runtime == "pi":
        # The bridge leaves one handoff marker file per Matrix event; the
        # in-process extension commits it as a custom session entry at turn
        # start (design section 6 row 5, teamharness-pi extension.js). Scan
        # the custom entries in the Pi session files under
        # $PI_CODING_AGENT_DIR/sessions/ (entrypoint step 10 exports it for
        # this process); enqueue is idempotent, so the full rescan every
        # cycle follows the deepseek branch pattern.
        agent_dir = os.getenv("PI_CODING_AGENT_DIR")
        if agent_dir:
            sessions = Path(agent_dir) / "sessions"
            if sessions.exists():
                for path in sorted(sessions.rglob("*.jsonl")):
                    for line in path.read_text().splitlines():
                        if "teamharness_receipt" not in line:
                            continue
                        try:
                            row = json.loads(line)
                        except ValueError:
                            continue
                        if row.get("type") != "custom" or row.get("customType") != "teamharness_receipt":
                            continue
                        data = row.get("data") or {}
                        room = data.get("room_id")
                        event = data.get("event_id")
                        if isinstance(room, str) and room.startswith("!") and isinstance(event, str) and event.startswith("$"):
                            receipts.enqueue(room, event)


def credentials(workspace):
    server = os.getenv("AGENTTEAMS_MATRIX_URL") or os.getenv("AGENTTEAMS_MATRIX_HOMESERVER")
    token = os.getenv("AGENTTEAMS_WORKER_MATRIX_TOKEN")
    if server and token:
        return server, token
    for path in [workspace / "openclaw.json", workspace / "agent-config/openclaw.json"]:
        if path.exists():
            channel = json.loads(path.read_text()).get("channels", {}).get("matrix", {})
            if channel.get("homeserver") and channel.get("accessToken"):
                return channel["homeserver"], channel["accessToken"]
    raise ValueError("Matrix credentials are not ready")


def serve(receipts, runtime, *, wake=None):
    stop = threading.Event()

    def receive():
        while not stop.is_set():
            try:
                request = matrix_request(*credentials(receipts.workspace))
                user_id = request("GET", "/_matrix/client/v3/account/whoami")["user_id"]
                with receipts.connect() as db:
                    cursor = db.execute("SELECT value FROM state WHERE key='since'").fetchone()
                query = {"timeout": 20000, "filter": json.dumps({"room": {"timeline": {"types": ["m.room.message"], "limit": 100}}})}
                if cursor:
                    query["since"] = cursor[0]
                payload = request("GET", "/_matrix/client/v3/sync?" + urlencode(query))
                for room_id, room in payload.get("rooms", {}).get("join", {}).items():
                    for event in room.get("timeline", {}).get("events", []):
                        if event.get("type") == "m.room.message" and event.get("sender") != user_id:
                            receipts.enqueue(room_id, event.get("event_id", ""), "received")
                with receipts.connect() as db:
                    db.execute("INSERT OR REPLACE INTO state VALUES('since',?)", (payload["next_batch"],))
            except Exception:
                stop.wait(5)

    threading.Thread(target=receive, daemon=True).start()
    offsets = {}
    while True:
        if wake is not None:
            wake.clear()
        try:
            request = matrix_request(*credentials(receipts.workspace))
            if wake is not None:
                receipts.flush(request, read_only=True)
            scan_inputs(receipts, runtime, offsets)
            receipts.flush(request)
        except Exception:
            pass  # A failed native checkpoint or transport never creates a read.
        (wake if wake is not None else stop).wait(1)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("action", choices=["serve", "enqueue"])
    parser.add_argument("--workspace", type=Path, default=Path(os.getenv("AGENTTEAMS_WORKER_HOME") or os.environ["HOME"]))
    parser.add_argument("--runtime", choices=["openclaw", "hermes", "deepseek", "codex", "openhuman", "pi"])
    parser.add_argument("--room")
    parser.add_argument("--event")
    parser.add_argument("--status", choices=["received", "read"], default="read")
    args = parser.parse_args()
    receipts = Receipts(args.workspace)
    if args.action == "enqueue":
        receipts.enqueue(args.room, args.event, args.status)
    else:
        serve(receipts, args.runtime)


if __name__ == "__main__":
    main()
