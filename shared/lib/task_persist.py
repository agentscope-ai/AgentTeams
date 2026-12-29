"""Leader-only, read-only probes. The Task outbox owns every model wake."""
from datetime import datetime
import hashlib
import json
import time
import urllib.parse

from runtime_observability import event


class PersistLoop:
    def __init__(self, checks):
        self.checks = checks

    def tick(self):
        rows = self.checks.controller("tasks/persist/active")["tasks"]
        if not rows or self.checks.readiness().get("status") != "ready":
            return
        worker = self.checks.controller("workers/" + urllib.parse.quote(self.checks.member, safe=""))
        if (worker.get("role") != "team_leader" or worker.get("phase") != "Running"
                or worker.get("state") != "Running" or self.checks.is_busy(worker)):
            return
        for row in rows:
            if self.checks.parent.poll() is not None:
                return
            try:
                self.inspect(row)
            except (OSError, ValueError, KeyError, AttributeError, TypeError) as exc:
                event("task_persist.failed", error_type=type(exc).__name__)

    def inspect(self, row):
        watch = row["persist"]
        generation = watch["generation"]
        now = time.time()
        steps = row.get("steps") or []
        done = sum(step[1] == "completed" for step in steps)
        state = "checking" if row["ready"] else "tracking"
        digest = hashlib.sha256(json.dumps([steps, row["ready"]], sort_keys=True).encode()).hexdigest()
        previous = watch.get("details") or {}
        # A scheduled turn can inspect external systems even if no task node changed.
        # Advance the sequence only once per due tick, so concurrent observers use the same CAS.
        unchanged = previous.get("digest") == digest
        sequence = int(previous.get("sequence", 0)) if unchanged else 0
        if unchanged and watch.get("lastWake"):
            last = datetime.fromisoformat(watch["lastWake"].replace("Z", "+00:00")).timestamp()
            # A running assignment reports its own outcome. Keep checking the
            # task snapshot, but give it time to progress between model turns.
            statuses = {step[1] for step in steps}
            working = (not row["ready"] and "in_progress" in statuses
                       and statuses <= {"planned", "assigned", "in_progress", "completed"})
            base = 180 if working else 60
            if now - last < min(300, base * 2 ** min(sequence, 3)):
                if watch.get("checkedAt") and now - datetime.fromisoformat(watch["checkedAt"].replace("Z", "+00:00")).timestamp() < 60:
                    return
            else:
                sequence += 1
        fingerprint = hashlib.sha256(f"{digest}:{sequence}".encode()).hexdigest()
        report = {"mode": "observe", "generation": generation, "state": state,
                  "details": {"done": done, "total": len(steps), "digest": digest, "sequence": sequence},
                  "previous": watch.get("fingerprint", ""), "fingerprint": fingerprint}
        if not row["ready"] and sequence >= 2 and any(step[1] in {"assigned", "in_progress", "blocked"} for step in steps):
            report["details"]["stalled"] = True
        self.checks.controller("tasks/" + urllib.parse.quote(row["id"], safe="") + "/persist", report)

    def run(self):
        while self.checks.parent.poll() is None:
            start = time.monotonic()
            try:
                self.tick()
            except (OSError, ValueError, KeyError, AttributeError, TypeError) as exc:
                event("task_persist.failed", error_type=type(exc).__name__)
            time.sleep(max(0, 5 - (time.monotonic() - start)))
