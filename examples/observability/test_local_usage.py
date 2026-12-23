import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


class UsageTest(unittest.TestCase):
    def test_worker_totals_exclude_cache_and_unattributed_calls(self):
        import sqlite3
        import runpy
        usage = runpy.run_path(str(Path(__file__).with_name("local_usage.py")))
        db = sqlite3.connect(":memory:")
        db.executescript("""
            CREATE TABLE calls(id TEXT PRIMARY KEY, room TEXT, inp INTEGER, out INTEGER, cached INTEGER);
            CREATE TABLE call_workers(id TEXT PRIMARY KEY, worker TEXT);
            INSERT INTO calls VALUES ('1','a',8,2,5),('2','a',2,2,0),('3','b',1,1,0),('4','a',7,0,0);
            INSERT INTO call_workers VALUES ('1','writer'),('2','writer'),('3','lead');
        """)
        self.assertEqual(sorted(usage["breakdown"](db)), [("a","writer",14),("b","lead",2)])

    def test_turn_deltas_ignore_duplicate_and_unmapped_counts(self):
        thread = "a" * 36
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            (root / "runtime").mkdir()
            rooms = {"first": "!one:example", "last": "!two:example"}
            events = {
                k: dict(thread_id=thread, turn_id=k, event=dict(room_id=v))
                for k, v in rooms.items()
            }
            (root / "runtime/codex-bridge-state.json").write_text(
                json.dumps(dict(events=events))
            )
            d = root / ".codex/sessions/2026/01/01"
            d.mkdir(parents=True)
            file = d / ("rollout-" + thread + ".jsonl")

            def line(**payload):
                return (
                    json.dumps(
                        dict(
                            timestamp="2026-01-01T01:00:00Z",
                            type="event_msg",
                            payload=payload,
                        )
                    )
                    + "\n"
                )

            def usage(n):
                return line(
                    type="token_count",
                    info=dict(
                        total_token_usage=dict(
                            input_tokens=n, output_tokens=n, cached_input_tokens=n // 2
                        )
                    ),
                )

            file.write_text(
                line(type="task_started", turn_id="first")
                + usage(10) * 2
                + line(type="task_complete")
                + usage(30)
                + line(type="task_started", turn_id="last")
                + usage(44)
                + '{"unfinished"'
            )
            out = subprocess.check_output(
                [
                    sys.executable,
                    str(Path(__file__).with_name("local_usage.py").resolve()),
                    "extract",
                ],
                cwd=temp,
                text=True,
            )
            rows = [json.loads(s) for s in out.splitlines()]
            self.assertEqual([r[4:] for r in rows], [[10, 10, 5], [14, 14, 7]])
            self.assertNotEqual(rows[0][1], rows[1][1])
            self.assertNotIn("example", out)
