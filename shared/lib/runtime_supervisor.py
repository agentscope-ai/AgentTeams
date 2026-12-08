"""Capture managed agent startup/runtime output without changing its exit status."""
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading
import tempfile
import time
import uuid
import argparse
import re
import datetime

lib_dir = Path(__file__).resolve().parent
sys.path.insert(0, str(lib_dir))
from runtime_observability import event, write_record, redact, log_dir


def main():
    os.environ['AGENTTEAMS_LOG_CAPTURED'] = '1'
    parser = argparse.ArgumentParser()
    parser.add_argument('--role', choices=['manager', 'leader', 'worker', 'standalone', 'remote-member'],
                        default=os.getenv('AGENTTEAMS_AGENT_ROLE', os.getenv('AGENTTEAMS_WORKER_ROLE', 'worker')))
    parser.add_argument('--runtime')
    parser.add_argument('command', nargs=argparse.REMAINDER)
    args = parser.parse_args()
    command = args.command
    if command and command[0] == '--':
        command = command[1:]
    if not command:
        parser.error('a command is required')
    runtime = args.runtime or os.getenv('AGENTTEAMS_MANAGER_RUNTIME', 'qwenpaw')
    name = os.getenv('AGENTTEAMS_MANAGER_NAME', 'manager') if args.role == 'manager' else os.getenv('AGENTTEAMS_WORKER_CR_NAME', os.getenv('AGENTTEAMS_WORKER_NAME', 'unknown'))
    if not re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9_.-]*', name):
        parser.error('invalid agent name for log directory')
    os.environ['AGENTTEAMS_LOG_ROLE'] = args.role
    os.environ['AGENTTEAMS_LOG_RUNTIME'] = runtime
    if runtime in ('qwenpaw', 'hermes'):
        os.environ['AGENTTEAMS_LOG_NATIVE_EVENTS'] = '1'
        os.environ['AGENTTEAMS_OTEL_RUNTIME'] = runtime
    os.environ['AGENTTEAMS_LOG_AGENT_NAME'] = name
    # Standalone workers have no controller to project the TeamHarness runtime
    # config; point the runtime at the file the init scripts materialize when
    # present so team-scoped endpoints resolve without a restart.
    _rh_cfg = '/root/agentteams-fs/agents/' + name + '/.teamharness/runtime.json'
    if os.path.exists(_rh_cfg):
        os.environ['TEAMHARNESS_RUNTIME_CONFIG'] = _rh_cfg
    os.environ['AGENTTEAMS_BOOT_ID'] = uuid.uuid4().hex
    # The supervisor owns the entire native process tree for this start.
    # Every tool child inherits this fence; it is unrelated to outbox leases.
    os.environ['AGENTTEAMS_PROCESS_ID'] = f"{os.getpid()}:{time.time_ns()}:{os.environ['AGENTTEAMS_BOOT_ID']}"
    os.environ.setdefault('AGENTTEAMS_LOG_DIR', '/var/log/agentteams/manager' if args.role == 'manager' else f'/var/log/agentteams/workers/{name}')
    os.environ['PYTHONUNBUFFERED'] = '1'
    if runtime == 'qwenpaw':
        os.environ.setdefault('QWENPAW_WORKER_LOG_FILE_ENABLED', 'false')
        os.environ.setdefault('QWENPAW_WORKER_LOG_DIR', str(log_dir() / 'native'))
    lib = str(lib_dir)
    os.environ['PYTHONPATH'] = lib + os.pathsep + os.environ.get('PYTHONPATH', '')
    os.umask(0o077)
    try:
        log_dir().mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        print('[runtime-logs] log directory unavailable: ' + redact(str(exc)), file=sys.stderr, flush=True)
    ready_dir = None
    if args.role != "manager" and os.getenv("AGENTTEAMS_CONTROLLER_URL"):
        ready_dir = tempfile.TemporaryDirectory(prefix="agentteams-supervisor-")
        ready_path = Path(ready_dir.name) / "recovery-scanned"
        os.environ["AGENTTEAMS_SUPERVISOR_READY_FILE"] = str(ready_path)
        # Per-process marker written by the native Matrix channel as soon as its
        # sync consumer is live. A fixed Controller path would survive a restart
        # and read as a stale ready; this path cannot.
        os.environ["AGENTTEAMS_MATRIX_CHANNEL_READY_FILE"] = str(Path(ready_dir.name) / "matrix-channel-ready")
    event('startup.begin')
    started = time.monotonic()
    try:
        child = subprocess.Popen(command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                 text=True, errors='replace', start_new_session=True, bufsize=1)
    except OSError as exc:
        event('startup.failed', stage='process.spawn', error_type=type(exc).__name__, error=str(exc))
        event('runtime.exit', exit_code=127)
        return 127
    if ready_dir:
        from worker_handoff import SupervisorHandoff
        handoff = SupervisorHandoff(runtime, child, ready_path)
        threading.Thread(target=handoff.monitor, daemon=True).start()
        # Report Matrix sync readiness once the Harness has scanned its recovery
        # backlog; the Controller gates task handoff on it (#1819 R1/R2).
        from matrix_sync_ready import monitor as monitor_matrix_sync_ready
        threading.Thread(target=monitor_matrix_sync_ready,
                         args=(child, ready_path, name), daemon=True).start()
    def monitor():
        runtime = os.environ['AGENTTEAMS_LOG_RUNTIME']
        from harness_health import readiness
        live_reported = False
        deadline = time.monotonic() + int(os.getenv('AGENTTEAMS_STARTUP_TIMEOUT', '300'))
        while child.poll() is None and time.monotonic() < deadline:
            status = readiness()
            if status.get('status') == 'ready':
                event('runtime.ready', evidence=status.get('evidence', 'harness_health'),
                      matrix_verified=status.get('matrix_verified', False),
                      duration_ms=round((time.monotonic()-started)*1000))
                return
            if status.get('status') == 'live' and not live_reported:
                event('runtime.live', evidence=status.get('evidence', 'harness_health'), matrix_verified=False)
                live_reported = True
            time.sleep(2)
        if child.poll() is None:
            event('startup.timeout', duration_ms=round((time.monotonic()-started)*1000))
    threading.Thread(target=monitor, daemon=True).start()
    def forward(signum, _frame):
        event('shutdown.requested', signal=signum)
        try:
            os.killpg(child.pid, signum)
        except ProcessLookupError:
            pass
    for signum in (signal.SIGTERM, signal.SIGINT):
        signal.signal(signum, forward)
    def capture():
        for line in child.stdout:
            clean = redact(line.rstrip('\n'))
            try:
                write_record('runtime.log', f'{datetime.datetime.now(datetime.timezone.utc).isoformat()} role={args.role} agent={name} runtime={runtime} boot={os.environ["AGENTTEAMS_BOOT_ID"]} {clean}')
            except OSError:
                print('[runtime-logs] file write failed; continuing console output', file=sys.stderr, flush=True)
            print(clean, flush=True)
    reader = threading.Thread(target=capture, daemon=True)
    reader.start()
    code = child.wait()
    # Background sync loops can inherit stdout; do not wait for their pipe forever.
    try:
        os.killpg(child.pid, signal.SIGTERM)
    except ProcessLookupError:
        pass
    reader.join(timeout=2)
    event('runtime.exit', exit_code=code, duration_ms=round((time.monotonic()-started)*1000))
    return code if code >= 0 else 128 - code


if __name__ == '__main__':
    raise SystemExit(main())
