"""Report readiness for a registered replacement Worker."""
import os
from pathlib import Path
import time

from task_recovery import Recovery, RecoveryConflict, RecoveryUnavailable


def recovery_scanned(*, native_leader_checks=False):
    """Called by the adapter after Task discovery and its first Matrix recovery scan."""
    marker = os.getenv("AGENTTEAMS_SUPERVISOR_READY_FILE")
    if marker:
        if native_leader_checks:
            Path(marker).with_suffix(".native-checks").write_text(os.environ["AGENTTEAMS_PROCESS_ID"])
        Path(marker).write_text(os.environ["AGENTTEAMS_PROCESS_ID"])


class SupervisorHandoff:
    def __init__(self, runtime, child, ready_path):
        self.recovery = Recovery()
        self.runtime, self.child, self.ready_path = runtime, child, ready_path

    def check(self):
        if not self.ready_path.is_file() or self.ready_path.read_text() != self.recovery.process:
            return
        state, etag = self.recovery.request("GET", "runtime/handoff", response_etag=True)
        op = state.get("handoff")
        if not op or op["phase"] == "completed":
            return True
        if not etag or op["phase"] != "recovering":
            return False
        start = op.get("target") or {}
        if start.get("process_id") != self.recovery.process or start.get("runtime") != self.runtime:
            return
        body = {"request_id": op["id"], "instance_id": start["instance_id"], "process_id": self.recovery.process}
        self.recovery.request("POST", "runtime/handoff/recovered", body, etag)
        return True

    def needs_leader_scan(self):
        role = os.getenv("AGENTTEAMS_AGENT_ROLE") or os.getenv("AGENTTEAMS_WORKER_ROLE")
        native = self.ready_path.with_suffix(".native-checks")
        return role in {"team_leader", "leader"} and not (
            native.is_file() and native.read_text() == self.recovery.process
        )

    def scan_pending(self):
        # No SDK or model calls. A Controller recheck fences stale evidence
        # and uses the same delivery transaction as delayed compensation.
        snapshot = self.recovery.discover(include_leader_checks=True)
        failure = None
        for check in snapshot.get("leader_checks", []):
            if self.child.poll() is not None:
                return
            try:
                self.recovery.request("POST", "tasks/submission-check", check)
            except RecoveryConflict:
                # A changed or removed node must not starve unrelated tasks.
                continue
            except RecoveryUnavailable as error:
                # Surface the outage after checking the rest of this snapshot.
                failure = error
        if failure is not None:
            raise failure

    def monitor(self):
        from runtime_observability import event
        previous = None
        ready = False
        while self.child.poll() is None:
            try:
                if not ready and self.check():
                    if not self.needs_leader_scan():
                        return
                    ready = True
                if ready:
                    self.scan_pending()
                previous = None
            except Exception as error:
                failure = type(error).__name__
                if failure != previous:
                    event("leader.scan_failed" if ready else "handoff.pending", error_type=failure)
                previous = failure
            time.sleep(15 if ready else 5)
