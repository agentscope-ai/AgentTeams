"""Launcher for the pinned PowerContext bundle.

The kernel supervises this process; it does not expose TCP.
"""
from __future__ import annotations

import os
import signal
import socket
import subprocess
import sys
import time
from pathlib import Path

ENV_EXACT = {
    "PATH", "HOME", "LANG", "LC_ALL", "TZ", "PYTHONPATH",
    "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE",
}
ENV_PREFIXES = ("POWERCONTEXT_", "AGENTTEAMS_POWERCONTEXT_")


def child_env() -> dict[str, str]:
    env = {}
    for key, value in os.environ.items():
        if key in ENV_EXACT or key.startswith(ENV_PREFIXES):
            env[key] = value
    env.setdefault("PATH", "/usr/local/bin:/usr/bin:/bin")
    return env


def build_command() -> list[str]:
    socket_path = os.environ.get(
        "AGENTTEAMS_POWERCONTEXT_SOCKET",
        "/run/agentteams/modules/powercontext/powercontext.sock",
    )
    python = os.environ.get("AGENTTEAMS_POWERCONTEXT_PYTHON", sys.executable)
    if not Path(python).is_absolute():
        python = sys.executable
    launcher = os.environ.get("AGENTTEAMS_POWERCONTEXT_BIN", str(Path(python).with_name("powercontext")))
    if Path(launcher).exists():
        prefix = [launcher]
    else:
        prefix = [python, "-c", "from powercontext.cli.app import main; main()"]
    env_file = os.environ.get("AGENTTEAMS_POWERCONTEXT_ENV_FILE", "")
    command = [*prefix, "server", "run", "--uds", socket_path, "--no-env-file"]
    if env_file:
        command = [*prefix, "server", "run", "--uds", socket_path, "--env-file", env_file]
    return command


def prepare_socket_dir(socket_path: str) -> Path:
    runtime_dir = Path(socket_path).parent
    runtime_dir.mkdir(parents=True, exist_ok=True, mode=0o700)
    st = runtime_dir.stat()
    if st.st_uid != os.getuid():
        raise RuntimeError("socket directory is not owned by the current user")
    if st.st_mode & 0o077:
        raise RuntimeError("socket directory must not be group/other accessible")
    return runtime_dir


def wait_ready(socket_path: str, timeout: float = 30.0) -> bool:
    deadline = time.monotonic() + timeout
    request = b"GET /health/ready HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
    while time.monotonic() < deadline:
        try:
            with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
                client.settimeout(1.0)
                client.connect(socket_path)
                client.sendall(request)
                response = client.recv(64)
            if response.startswith(b"HTTP/1.1 200") or response.startswith(b"HTTP/1.0 200"):
                return True
        except OSError:
            pass
        time.sleep(0.5)
    return False


def main() -> int:
    command = build_command()
    socket_path = command[command.index("--uds") + 1]
    try:
        prepare_socket_dir(socket_path)
    except (OSError, RuntimeError) as error:
        print(f"powercontext adapter: {error}", file=sys.stderr)
        return 1
    if Path(socket_path).exists():
        try:
            Path(socket_path).unlink()
        except OSError as error:
            print(f"powercontext adapter: stale socket: {error}", file=sys.stderr)
            return 1

    process = subprocess.Popen(command, env=child_env(), start_new_session=True)

    def forward(signum: int, _frame: object) -> None:
        try:
            os.killpg(process.pid, signum)
        except ProcessLookupError:
            pass

    signal.signal(signal.SIGTERM, forward)
    signal.signal(signal.SIGINT, forward)

    if not wait_ready(socket_path):
        forward(signal.SIGTERM, None)
        try:
            process.wait(timeout=10)
        except subprocess.TimeoutExpired:
            # PC ignored SIGTERM: escalate to SIGKILL on its own session
            # (start_new_session -> pgid == pid) so it cannot outlive us.
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
        print("powercontext adapter: PC did not become ready", file=sys.stderr)
        return 1
    return process.wait()


if __name__ == "__main__":
    raise SystemExit(main())
