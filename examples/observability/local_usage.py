"""Local dev only. Read native counts inside containers. No prompts leave the worker."""

import json, os, subprocess, sys, hashlib
from pathlib import Path


def extract():
    state = json.load(open("runtime/codex-bridge-state.json"))
    bindings = {}
    for v in state["events"].values():
        r = v.get("event", {}).get("room_id")
        if r and r.startswith("!") and v.get("turn_id") and v.get("thread_id"):
            k = (v["thread_id"], v["turn_id"])
            bindings.setdefault(k, set()).add(hashlib.sha256(r.encode()).hexdigest())
    keys = ("input_tokens", "output_tokens", "cached_input_tokens")
    for f in Path(".codex/sessions").glob("*/*/*/rollout-*.jsonl"):
        thread = f.stem[-36:]
        if not any(k[0] == thread for k in bindings):
            continue
        prev = [0] * 3
        turn = None
        with f.open("rb") as src:
            for line in src:
                if not line.endswith(b"\n") or b'"event_msg"' not in line[:150]:
                    continue
                e = json.loads(line)
                p = e.get("payload", {})
                if p.get("type") == "task_started":
                    turn = p.get("turn_id")
                if p.get("type") in ("task_complete", "turn_aborted"):
                    turn = None
                u = (
                    (p.get("info") or {}).get("total_token_usage")
                    if p.get("type") == "token_count"
                    else None
                )
                if not u:
                    continue
                cur = [u.get(k, 0) for k in keys]
                d = [a - b for a, b in zip(cur, prev)]
                prev = cur
                rooms = bindings.get((thread, turn), set())
                if len(rooms) != 1 or min(d) < 0 or d[2] > d[0] or not sum(d):
                    continue
                uid = hashlib.sha256((thread + turn + str(cur)).encode()).hexdigest()
                print(
                    json.dumps(
                        [
                            uid,
                            next(iter(rooms)),
                            hashlib.sha256(turn.encode()).hexdigest(),
                            e["timestamp"],
                            *d,
                        ]
                    )
                )


if __name__ == "__main__" and len(sys.argv) > 1 and sys.argv[1] == "extract":
    extract()
    sys.exit()


def docker(*a, data=None):
    return subprocess.check_output(["docker", *a], input=data, timeout=25)


def breakdown(db):
    return db.execute(
        "SELECT room,worker,sum(inp+out) FROM calls JOIN call_workers USING(id) "
        "GROUP BY room,worker HAVING sum(inp+out)>0"
    )


def collect(prefix):
    import sqlite3, re

    db = sqlite3.connect("usage.db")
    db.execute(
        "CREATE TABLE IF NOT EXISTS calls(id TEXT PRIMARY KEY,room TEXT,turnid TEXT,stamp TEXT,inp INTEGER,out INTEGER,cached INTEGER)"
    )
    db.execute("CREATE TABLE IF NOT EXISTS call_workers(id TEXT PRIMARY KEY,worker TEXT)")
    for name in docker("ps", "--format", "{{.Names}}").decode().splitlines():
        if not (name.startswith(prefix + "-worker-") or name == prefix + "-manager"):
            continue
        try:
            raw = docker(
                "exec",
                "-i",
                name,
                "sh",
                "-c",
                "if test -f runtime/codex-bridge-state.json; then python3 - extract; fi",
                data=Path(__file__).read_bytes(),
            )
            for l in raw.splitlines():
                row = json.loads(l)
                if (
                    len(row) != 7
                    or not all(re.fullmatch("[0-9a-f]{64}", v) for v in row[:3])
                    or not re.fullmatch("[0-9TZ.:+-]{15,35}", row[3])
                    or not all(type(v) == int and 0 <= v < 10**12 for v in row[4:])
                ):
                    continue
                db.execute("INSERT OR IGNORE INTO calls VALUES(?,?,?,?,?,?,?)", row)
                if name.startswith(prefix + "-worker-"):
                    db.execute(
                        "INSERT OR IGNORE INTO call_workers VALUES(?,?)",
                        (row[0], name[len(prefix + "-worker-"):]),
                    )
            db.commit()
        except (subprocess.SubprocessError, ValueError):
            print("collection unavailable", name, file=sys.stderr)
    rows = {}
    for room, n, i, o, c, stamp in db.execute(
        "SELECT room,count(distinct turnid),sum(inp),sum(out),sum(cached),max(stamp) FROM calls GROUP BY room"
    ):
        import datetime

        rows[room] = dict(
            input=i,
            output=o,
            cached=c,
            turns=n,
            updated=int(
                datetime.datetime.fromisoformat(
                    stamp.replace("Z", "+00:00")
                ).timestamp()
            ),
        )
    for room, worker, tokens in breakdown(db):
        rows[room].setdefault("workers", {})[worker] = tokens
    code = """set -eu; umask 077; mkdir -p /run/agentteams-usage; cd /run/agentteams-usage
while read -r key stats;do printf '%s' "$stats" > "$key.tmp"; mv "$key.tmp" "$key.json";done"""
    docker(
        "exec",
        "-i",
        prefix + "-controller",
        "sh",
        "-c",
        code,
        data="".join(
            k + " " + json.dumps(v, separators=(",", ":")) + "\n"
            for k, v in rows.items()
        ).encode(),
    )
    print(len(rows), "rooms")


if __name__ == "__main__":
    os.umask(0o077)
    collect(sys.argv[1])
