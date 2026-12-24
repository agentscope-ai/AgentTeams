#!/usr/bin/env python3
"""Run Qwen Code locally as an AgentTeams external worker.

The bridge consumes the credentials written by the join-code exchange, accepts
Matrix room invites, polls tasks assigned to this external worker, claims them,
runs the local Qwen Code CLI in headless mode, and submits the result. It does
not create, configure, or replace a managed worker runtime.
"""
from __future__ import annotations

import argparse
import fcntl
import json
import os
import shutil
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, Mapping, Sequence

DEFAULT_API_BASE = "http://127.0.0.1:20081"
DEFAULT_CLAIM_TTL_SECONDS = 3600
DEFAULT_POLL_SECONDS = 5.0
DEFAULT_QWEN_TIMEOUT_SECONDS = 3600.0
MAX_RESULT_OUTPUT = 12000


class BridgeError(RuntimeError):
    """A bridge operation failed with a user-actionable error."""


@dataclass(frozen=True)
class Binding:
    name: str
    role: str
    binding_token: str
    matrix_url: str
    matrix_access_token: str
    matrix_user_id: str
    expires_at: str


@dataclass(frozen=True)
class QwenRun:
    exit_code: int
    output: str
    error: str


def load_binding(path: str | os.PathLike[str]) -> Binding:
    """Read the binding written by the external-agent join-code exchange."""
    try:
        data = json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise BridgeError(f"cannot read binding {path}: {exc}") from None
    if not isinstance(data, dict):
        raise BridgeError("binding must be a JSON object")
    agent = data.get("agent")
    matrix = data.get("matrix")
    if not isinstance(agent, dict) or not isinstance(matrix, dict):
        raise BridgeError("binding must contain agent and matrix objects")
    name = str(agent.get("name") or "").strip()
    role = str(agent.get("role") or "").strip()
    token = str(data.get("bindingToken") or "").strip()
    homeserver = str(matrix.get("homeserverUrl") or "").strip().rstrip("/")
    access_token = str(matrix.get("accessToken") or "").strip()
    user_id = str(matrix.get("userId") or "").strip()
    if not name or not token:
        raise BridgeError("binding requires agent.name and bindingToken")
    if role != "worker":
        raise BridgeError("this bridge requires an external worker binding (agent.role=worker)")
    if not homeserver or not access_token:
        raise BridgeError("binding requires matrix.homeserverUrl and matrix.accessToken")
    return Binding(
        name=name,
        role=role,
        binding_token=token,
        matrix_url=homeserver,
        matrix_access_token=access_token,
        matrix_user_id=user_id,
        expires_at=str(data.get("expiresAt") or ""),
    )


def binding_is_expired(binding: Binding, now: datetime | None = None) -> bool:
    if not binding.expires_at:
        return False
    try:
        expires = datetime.fromisoformat(binding.expires_at.replace("Z", "+00:00"))
    except ValueError:
        return False
    if expires.tzinfo is None:
        expires = expires.replace(tzinfo=timezone.utc)
    return expires <= (now or datetime.now(timezone.utc))


def _http_json(
    method: str,
    url: str,
    token: str,
    payload: Mapping[str, Any] | None = None,
    timeout: float = 60.0,
) -> Any:
    headers = {
        "Accept": "application/json",
        "Authorization": "Bearer " + token,
    }
    body = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        body = json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(url, data=body, headers=headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            raw = response.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        exc.close()
        raise BridgeError(f"{method} {url} failed: HTTP {exc.code} {raw[:300]}") from None
    except urllib.error.URLError as exc:
        raise BridgeError(f"{method} {url} failed: {exc.reason}") from None
    if not raw:
        return {}
    try:
        return json.loads(raw)
    except ValueError:
        raise BridgeError(f"{method} {url} returned invalid JSON") from None


class AgentTeamsApi:
    """Minimal task API client authenticated with the external binding token."""

    def __init__(self, base_url: str, token: str, timeout: float = 60.0):
        self._base = base_url.rstrip("/")
        self._token = token
        self._timeout = timeout

    def _request(self, method: str, path: str, payload: Mapping[str, Any] | None = None) -> Any:
        return _http_json(method, self._base + path, self._token, payload, self._timeout)

    def list_tasks(
        self, worker_name: str, status: str, limit: int = 50
    ) -> list[dict[str, Any]]:
        query = urllib.parse.urlencode(
            {"assignee_id": worker_name, "status": status, "limit": limit}
        )
        doc = self._request("GET", "/api/v1/tasks?" + query)
        tasks = doc.get("tasks") if isinstance(doc, dict) else None
        if not isinstance(tasks, list):
            raise BridgeError("task list response has no tasks array")
        return [task for task in tasks if isinstance(task, dict)]

    def list_assigned(self, worker_name: str, limit: int = 50) -> list[dict[str, Any]]:
        return self.list_tasks(worker_name, "assigned", limit)

    def list_in_progress(self, worker_name: str, limit: int = 50) -> list[dict[str, Any]]:
        return self.list_tasks(worker_name, "in_progress", limit)

    def claim(self, task_id: str, worker_name: str, ttl_seconds: int) -> Any:
        return self._request(
            "POST",
            f"/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/claim",
            {"holder_type": "external", "holder_id": worker_name, "ttl_seconds": ttl_seconds},
        )

    def report_progress(self, task_id: str, status: str, notes: str) -> Any:
        return self._request(
            "POST",
            f"/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/progress",
            {"status": status, "notes": notes},
        )

    def renew(self, task_id: str, worker_name: str, ttl_seconds: int) -> Any:
        return self._request(
            "POST",
            f"/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/renew",
            {"holder_type": "external", "holder_id": worker_name, "ttl_seconds": ttl_seconds},
        )

    def submit(self, task_id: str, result_status: str, result: Mapping[str, Any]) -> Any:
        return self._request(
            "POST",
            f"/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/submit",
            {"result_status": result_status, "result": dict(result)},
        )


class MatrixInvites:
    """Accept Matrix room invites for the external worker account."""

    def __init__(self, homeserver_url: str, access_token: str, timeout: float = 30.0):
        self._base = homeserver_url.rstrip("/")
        self._token = access_token
        self._timeout = timeout
        self._next_batch = ""

    def poll(self) -> list[str]:
        query: dict[str, str] = {"timeout": "0"}
        if self._next_batch:
            query["since"] = self._next_batch
        document = _http_json(
            "GET",
            self._base + "/_matrix/client/v3/sync?" + urllib.parse.urlencode(query),
            self._token,
            timeout=self._timeout,
        )
        next_batch = document.get("next_batch") if isinstance(document, dict) else None
        if isinstance(next_batch, str) and next_batch:
            self._next_batch = next_batch
        rooms = document.get("rooms") if isinstance(document, dict) else None
        invites = rooms.get("invite") if isinstance(rooms, dict) else None
        joined: list[str] = []
        if isinstance(invites, dict):
            for room_id in invites:
                if not isinstance(room_id, str) or not room_id:
                    continue
                _http_json(
                    "POST",
                    self._base + "/_matrix/client/v3/join/" + urllib.parse.quote(room_id, safe=""),
                    self._token,
                    {},
                    self._timeout,
                )
                joined.append(room_id)
        return joined


def build_prompt(task: Mapping[str, Any]) -> str:
    task_id = str(task.get("id") or "").strip()
    title = str(task.get("title") or "").strip()
    description = str(task.get("description") or "").strip()
    prompt = [
        "You are executing an AgentTeams task as an external worker.",
        f"Task ID: {task_id}",
        f"Title: {title}",
        "",
        description,
        "",
        "Complete the task in the current workspace without changing files outside it.",
        "Finish with a concise summary of what you changed and how you verified it.",
    ]
    return "\n".join(prompt)


class QwenCodeRunner:
    """Run the local Qwen Code CLI in headless mode for one task."""

    def __init__(
        self,
        binary: str,
        workspace: str | os.PathLike[str],
        approval_mode: str = "yolo",
        timeout: float = DEFAULT_QWEN_TIMEOUT_SECONDS,
        extra_args: Sequence[str] = (),
    ):
        resolved = binary if Path(binary).is_file() else shutil.which(binary)
        if not resolved:
            raise BridgeError(f"Qwen Code executable not found: {binary}")
        workspace_path = Path(workspace).expanduser().resolve()
        if not workspace_path.is_dir():
            raise BridgeError(f"workspace is not a directory: {workspace_path}")
        self.binary = str(resolved)
        self.workspace = workspace_path
        self.approval_mode = approval_mode.strip()
        self.timeout = timeout
        self.extra_args = list(extra_args)

    def run(self, task: Mapping[str, Any]) -> QwenRun:
        command = [self.binary, "-p", build_prompt(task)]
        if self.approval_mode:
            command.extend(["--approval-mode", self.approval_mode])
        command.extend(self.extra_args)
        completed = subprocess.run(
            command,
            cwd=str(self.workspace),
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=self.timeout,
            check=False,
        )
        output = (completed.stdout or "").strip()
        if len(output) > MAX_RESULT_OUTPUT:
            output = output[-MAX_RESULT_OUTPUT:]
        error = (completed.stderr or "").strip()[-4000:]
        return QwenRun(completed.returncode, output, error)


class LeaseRenewer:
    """Renew the external worker's claim lease while Qwen Code runs."""

    def __init__(
        self,
        api: AgentTeamsApi,
        task_id: str,
        worker_name: str,
        ttl_seconds: int,
        log: Any = print,
    ):
        self._api = api
        self._task_id = task_id
        self._worker_name = worker_name
        self._ttl_seconds = ttl_seconds
        self._log = log
        self._stop = threading.Event()
        self._thread = threading.Thread(target=self._run, name="lease-renewer", daemon=True)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        self._thread.join(timeout=5)

    def _run(self) -> None:
        interval = max(30.0, self._ttl_seconds / 2)
        while not self._stop.wait(interval):
            try:
                self._api.renew(self._task_id, self._worker_name, self._ttl_seconds)
            except BridgeError as exc:
                self._log(f"task {self._task_id}: lease renew failed: {exc}")


def _task_assignee_matches(task: Mapping[str, Any], binding: Binding) -> bool:
    assignee = str(task.get("assignee_id") or "").strip()
    if not assignee:
        return False
    if assignee == binding.name:
        return True
    if binding.matrix_user_id and assignee == binding.matrix_user_id:
        return True
    return False


def handle_task(
    task: Mapping[str, Any],
    api: AgentTeamsApi,
    runner: QwenCodeRunner,
    binding: Binding,
    claim_ttl_seconds: int,
    log: Any = print,
) -> bool:
    task_id = str(task.get("id") or "").strip()
    if not task_id:
        return False
    log(f"claiming task {task_id}")
    api.claim(task_id, binding.name, claim_ttl_seconds)
    renewer = LeaseRenewer(api, task_id, binding.name, claim_ttl_seconds, log=log)
    renewer.start()
    try:
        try:
            api.report_progress(task_id, "in_progress", "Qwen Code execution started")
        except BridgeError as exc:
            log(f"task {task_id}: progress report failed: {exc}")
        try:
            run = runner.run(task)
        except subprocess.TimeoutExpired:
            api.submit(
                task_id,
                "REVISION_NEEDED",
                {"error": "Qwen Code execution timed out", "exit_code": -1},
            )
            log(f"submitted task {task_id} (REVISION_NEEDED: timeout)")
            return True
        except OSError as exc:
            api.submit(
                task_id,
                "REVISION_NEEDED",
                {"error": f"Qwen Code execution failed to start: {exc}", "exit_code": -1},
            )
            log(f"submitted task {task_id} (REVISION_NEEDED: runner error)")
            return True
        result_status = "SUCCESS" if run.exit_code == 0 else "REVISION_NEEDED"
        result: dict[str, Any] = {
            "exit_code": run.exit_code,
            "summary": run.output[:4000],
            "output": run.output,
        }
        if run.error:
            result["error"] = run.error
        api.submit(task_id, result_status, result)
        log(f"submitted task {task_id} ({result_status})")
        return True
    finally:
        renewer.stop()


class BindingInstanceLock:
    """Prevent two bridge processes from consuming the same binding.

    The lock is leased for the lifetime of the process and is released by the
    kernel if the bridge crashes, so a restart can safely recover tasks left
    in_progress by the previous process.
    """

    def __init__(self, binding_path: str | os.PathLike[str]):
        self.path = Path(str(binding_path) + ".lock")
        self._file: Any = None

    def acquire(self) -> "BindingInstanceLock":
        try:
            self._file = open(self.path, "a+", encoding="utf-8")
        except OSError as exc:
            raise BridgeError(f"cannot open bridge lock {self.path}: {exc}") from None
        try:
            fcntl.flock(self._file.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as exc:
            self._file.close()
            self._file = None
            raise BridgeError(f"another bridge instance holds {self.path}") from exc
        return self

    def release(self) -> None:
        if self._file is None:
            return
        try:
            fcntl.flock(self._file.fileno(), fcntl.LOCK_UN)
        finally:
            self._file.close()
            self._file = None

    def __enter__(self) -> "BindingInstanceLock":
        return self.acquire()

    def __exit__(self, *_exc: object) -> None:
        self.release()


class ExternalWorkerBridge:
    def __init__(
        self,
        binding: Binding,
        api: AgentTeamsApi,
        runner: QwenCodeRunner,
        matrix: MatrixInvites | None,
        claim_ttl_seconds: int = DEFAULT_CLAIM_TTL_SECONDS,
        log: Any = print,
    ):
        self.binding = binding
        self.api = api
        self.runner = runner
        self.matrix = matrix
        self.claim_ttl_seconds = claim_ttl_seconds
        self.log = log

    def poll_once(self) -> int:
        if self.matrix is not None:
            try:
                joined = self.matrix.poll()
                if joined:
                    self.log(f"accepted Matrix invites: {', '.join(joined)}")
            except BridgeError as exc:
                self.log(f"matrix sync failed: {exc}")
        # assigned = new work; in_progress = work left by a crashed bridge.
        # Claim remains authoritative for lease ownership: a task held by
        # another worker returns 409 and is skipped by the per-task catch.
        tasks: list[dict[str, Any]] = []
        seen: set[str] = set()
        for status in ("assigned", "in_progress"):
            for task in self.api.list_tasks(self.binding.name, status):
                task_id = str(task.get("id") or "").strip()
                if not task_id or task_id in seen:
                    continue
                seen.add(task_id)
                tasks.append(task)
        processed = 0
        for task in tasks:
            if str(task.get("status") or "") not in ("assigned", "in_progress"):
                continue
            if not _task_assignee_matches(task, self.binding):
                continue
            try:
                if handle_task(
                    task,
                    self.api,
                    self.runner,
                    self.binding,
                    self.claim_ttl_seconds,
                    log=self.log,
                ):
                    processed += 1
            except BridgeError as exc:
                self.log(f"task {task.get('id', '?')}: {exc}")
        return processed


def parse_args(argv: Sequence[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binding", required=True, help="binding.json returned by the join-code exchange")
    parser.add_argument("--api-base", default=os.getenv("AGENTTEAMS_API_BASE", DEFAULT_API_BASE))
    parser.add_argument(
        "--workspace",
        default=os.getenv("AGENTTEAMS_WORKER_WORKSPACE", os.getcwd()),
        help="directory passed to Qwen Code as its working directory",
    )
    parser.add_argument("--qwen-bin", default=os.getenv("QWEN_CODE_BIN", "qwen"))
    parser.add_argument(
        "--approval-mode",
        default=os.getenv("QWEN_CODE_APPROVAL_MODE", "yolo"),
        help="Qwen Code --approval-mode value; pass an empty string to omit the flag",
    )
    parser.add_argument(
        "--matrix-url",
        default=os.getenv("AGENTTEAMS_MATRIX_URL", ""),
        help="override the matrix.homeserverUrl advertised in the binding (external hosts often need a reachable URL)",
    )
    parser.add_argument("--qwen-arg", action="append", default=[], help="extra Qwen Code argument; repeatable")
    parser.add_argument("--timeout", type=float, default=DEFAULT_QWEN_TIMEOUT_SECONDS)
    parser.add_argument("--poll-seconds", type=float, default=DEFAULT_POLL_SECONDS)
    parser.add_argument("--claim-ttl", type=int, default=DEFAULT_CLAIM_TTL_SECONDS)
    parser.add_argument("--once", action="store_true", help="run one poll cycle and exit")
    parser.add_argument("--no-matrix", action="store_true", help="do not sync Matrix room invites")
    return parser.parse_args(argv)


def build_bridge(args: argparse.Namespace) -> ExternalWorkerBridge:
    binding = load_binding(args.binding)
    if binding_is_expired(binding):
        raise BridgeError("binding has expired")
    if not 60 <= args.claim_ttl <= 3600:
        raise BridgeError("claim TTL must be between 60 and 3600 seconds")
    api = AgentTeamsApi(args.api_base, binding.binding_token)
    runner = QwenCodeRunner(
        args.qwen_bin,
        args.workspace,
        approval_mode=args.approval_mode,
        timeout=args.timeout,
        extra_args=args.qwen_arg,
    )
    matrix_url = args.matrix_url.strip() or binding.matrix_url
    matrix = None if args.no_matrix else MatrixInvites(matrix_url, binding.matrix_access_token)
    return ExternalWorkerBridge(binding, api, runner, matrix, args.claim_ttl)


def main(argv: Sequence[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        bridge = build_bridge(args)
    except BridgeError as exc:
        print(f"qwen-code external worker: {exc}", file=sys.stderr)
        return 2
    lock = BindingInstanceLock(args.binding)
    try:
        lock.acquire()
    except BridgeError as exc:
        print(f"qwen-code external worker: {exc}", file=sys.stderr)
        return 2
    try:
        if args.once:
            bridge.poll_once()
            return 0
        while True:
            try:
                bridge.poll_once()
            except BridgeError as exc:
                print(f"qwen-code external worker: {exc}", file=sys.stderr)
            if args.poll_seconds > 0:
                time.sleep(args.poll_seconds)
    except KeyboardInterrupt:
        return 0
    except BridgeError as exc:
        print(f"qwen-code external worker: {exc}", file=sys.stderr)
        return 1
    finally:
        lock.release()


if __name__ == "__main__":
    raise SystemExit(main())
