"""Report Matrix sync readiness to the Controller after the first recovery scan.

The Harness writes AGENTTEAMS_SUPERVISOR_READY_FILE (process-fenced, written by
worker_handoff.recovery_scanned after Task discovery and the first Matrix
recovery scan) or AGENTTEAMS_MATRIX_CHANNEL_READY_FILE (written by the native
Matrix channel when its sync consumer goes live). This reporter turns either
marker into one bounded POST /api/v1/workers/{name}/ready report carrying
matrixSyncReady=true so the Controller can gate task handoff on real sync
readiness instead of a fixed startup delay (#1819 R1/R2).
"""
import json
import os
from pathlib import Path
import time
import urllib.request


def _token():
    token = os.getenv("AGENTTEAMS_AUTH_TOKEN", "")
    if token:
        return token
    path = os.getenv("AGENTTEAMS_AUTH_TOKEN_FILE", "")
    if not path:
        return ""
    try:
        return Path(path).read_text(encoding="utf-8").strip()
    except OSError:
        return ""


def _report(name, process_id):
    url = os.environ["AGENTTEAMS_CONTROLLER_URL"].rstrip("/") + "/api/v1/workers/" + name + "/ready"
    body = json.dumps({"matrixSyncReady": True, "processId": process_id}).encode("utf-8")
    headers = {"Content-Type": "application/json", "X-AgentTeams-Process-ID": process_id}
    token = _token()
    if token:
        headers["Authorization"] = "Bearer " + token
    request = urllib.request.Request(url, data=body, headers=headers, method="POST")
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            return 200 <= response.status < 300
    except (OSError, ValueError):
        return False


def _marker_ready(path, process_id):
    try:
        return Path(path).read_text(encoding="utf-8").strip() == process_id
    except OSError:
        return False


def _channel_ready(path, started_at):
    try:
        return Path(path).stat().st_mtime >= started_at
    except OSError:
        return False


def monitor(child, supervisor_marker, name, *, attempts=30, interval=2.0):
    """One bounded readiness report per process start; never raises."""
    process_id = os.getenv("AGENTTEAMS_PROCESS_ID", "")
    if not os.getenv("AGENTTEAMS_CONTROLLER_URL") or not process_id:
        return
    started_at = time.time() - 5
    channel_marker = os.getenv("AGENTTEAMS_MATRIX_CHANNEL_READY_FILE", "")
    for _ in range(attempts):
        if child.poll() is not None:
            return
        ready = _marker_ready(supervisor_marker, process_id) or (
            bool(channel_marker) and _channel_ready(channel_marker, started_at))
        if ready and _report(name, process_id):
            return
        time.sleep(interval)
