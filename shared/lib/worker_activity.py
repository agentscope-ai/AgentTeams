"""Aggregate accepted Matrix and Task executions across a Worker's sessions."""
from datetime import datetime, timezone
import hashlib
import os
from pathlib import Path
import time
from urllib.parse import quote

RUNTIMES = {"codex", "hermes", "deepseek-harness", "claudecode", "openhuman", "qoder"}
ROOT = Path("/tmp")


def _directory():
    process = os.environ["AGENTTEAMS_PROCESS_ID"]
    return ROOT / ("agentteams-turns-" + hashlib.sha256(process.encode()).hexdigest())


def record(key, active):
    # Native bridges and short-lived RPC helpers share a process generation.
    # The directory timestamp also tracks tool progress during long turns.
    if os.getenv("AGENTTEAMS_LOG_RUNTIME") not in RUNTIMES or not os.getenv("AGENTTEAMS_PROCESS_ID"):
        return
    try:
        directory = _directory()
        marker = directory / hashlib.sha256(key.encode()).hexdigest()
        if active:
            directory.mkdir(mode=0o700, exist_ok=True)
            marker.touch(exist_ok=False)
        else:
            marker.unlink(missing_ok=True)
    except OSError:
        # A duplicate claim or unavailable telemetry must not replay a turn.
        return


def progress():
    """Refresh an active generation without creating or extending a claim."""
    if os.getenv("AGENTTEAMS_LOG_RUNTIME") not in RUNTIMES or not os.getenv("AGENTTEAMS_PROCESS_ID"):
        return
    try:
        directory = _directory()
        # Bound Controller writes even during bursts of parallel tool calls.
        if time.time() - directory.stat().st_mtime >= 15 and any(directory.iterdir()):
            os.utime(directory, None)
    except OSError:
        pass


def snapshot():
    directory = _directory()
    try:
        stamp = directory.stat().st_mtime_ns
        count = sum(1 for _ in directory.iterdir())
        if directory.stat().st_mtime_ns != stamp:
            return None
    except FileNotFoundError:
        return None
    active = datetime.fromtimestamp(stamp / 1e9, timezone.utc).isoformat().replace("+00:00", "Z")
    return {"lastActiveAt": active, "agentStatus": "running" if count else "idle",
            "runningTaskCount": count}


def report(checks):
    path = "workers/" + quote(checks.member, safe="") + "/ready"
    sent = None
    while checks.parent.poll() is None:
        try:
            current = snapshot()
            if current and current != sent:
                checks.controller(path, current)
                sent = current
        except (OSError, ValueError, KeyError):
            pass
        time.sleep(1)
