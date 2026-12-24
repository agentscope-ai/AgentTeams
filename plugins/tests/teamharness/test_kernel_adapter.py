"""Kernel TaskForge adapter tests (TeamHarness 1.2.8 migration).

Drives ``mcp/lifecycle/kernel_adapter.py`` against a local HTTP stub that
plays the controller gateway. The adapter must map MCP taskflow/projectflow
actions to the kernel HTTP surface, keep the tool envelope, never fall back to
local meta writes, and leave the file-backed path untouched when disabled.
"""
from __future__ import annotations

import hashlib
import json
import re
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

ROOT = Path(__file__).resolve().parents[2] / "teamharness"
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from mcp.lifecycle import kernel_adapter  # noqa: E402
from mcp.lifecycle.policy_effects import policy_fingerprint  # noqa: E402
from mcp.lifecycle.taskforge_client import (  # noqa: E402
    KERNEL_TASKS,
    TaskForgeError,
    TaskForgeUnavailable,
)


@pytest.fixture(autouse=True)
def _unpinned_harness_workspace(monkeypatch: pytest.MonkeyPatch) -> None:
    """Keep this file hermetic under a worker-like shell env.

    These adapter tests exercise explicit ``workspaceDir`` / legacy
    resolution. A controller-pinned harness root wins over a divergent
    workspaceDir argument by design (covered by
    ``test_harness_workspace_env.py``), so clear the pin here.
    """
    for key in (
        "AGENTTEAMS_HARNESS_WORKSPACE_DIR",
        "AGENT_WORKSPACE",
        "TEAMHARNESS_WORKSPACE",
    ):
        monkeypatch.delenv(key, raising=False)


_STUB_ULID_CROCKFORD = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
_STUB_ULID_PREFIX = "01ARZ3NDEKTSV4RRFFQ69G5F"


def _stub_project_ulid(server: Any) -> str:
    """Mint a deterministic 26-char Crockford ULID like the service would."""
    server.project_ulid_seq = getattr(server, "project_ulid_seq", 0) + 1
    seq = server.project_ulid_seq
    suffix = _STUB_ULID_CROCKFORD[(seq // 32) % 32] + _STUB_ULID_CROCKFORD[seq % 32]
    return _STUB_ULID_PREFIX + suffix


def _stub_lookup_project(server: Any, ref: str) -> dict[str, Any] | None:
    """Resolve a project by uid or by project_key, like the service."""
    project = server.projects.get(ref)
    if project is not None:
        return project
    uid = server.projects_by_key.get(ref)
    if uid is not None:
        return server.projects.get(uid)
    return None


class _Stub(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, format: str, *args: Any) -> None:
        pass

    def _record(self) -> bytes:
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""
        self.server.calls.append({
            "method": self.command,
            "path": self.path,
            "headers": dict(self.headers.items()),
            "body": body,
        })
        return body

    def _send(self, status: int, payload: dict[str, Any]) -> None:
        raw = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _find_task(self, tid: str) -> dict[str, Any]:
        """Unified task lookup: task_by_id, then created_tasks, then a
        default planned task (mirrors the service where both stores would
        be one table)."""
        task = self.server.task_by_id.get(tid)
        if task is None:
            task = self.server.created_tasks.get(tid)
        if task is None:
            task = _task("planned")
        return dict(task)

    def _store_task(self, tid: str, task: dict[str, Any]) -> None:
        self.server.created_tasks[tid] = task
        self.server.task_by_id.pop(tid, None)

    def _sync_task_list(self, tid: str, task: dict[str, Any]) -> None:
        # The task list is a view over the same store (one source of truth,
        # like the real service): replace the matching row in place.
        rows = self.server.task_list
        for i, row in enumerate(rows):
            if row.get("id") == tid:
                rows[i] = dict(task)
                return

    def do_GET(self) -> None:
        self._record()
        if self.path == "/api/v1/projects/p1":
            self._send(200, self.server.project or {"project_uid": "p1", "name": "P1", "status": "active", "owner_team_id": "team-a"})
            return
        if self.path == "/api/v1/projects/missing":
            self._send(404, {"error": {"code": "project_not_found"}})
            return
        if self.path.startswith("/api/v1/projects/"):
            uid = self.path.rsplit("/", 1)[-1]
            project = _stub_lookup_project(self.server, uid)
            if project is None:
                self._send(404, {"error": {"code": "project_not_found"}})
                return
            self._send(200, project)
            return
        if self.path.split("?", 1)[0] == "/api/v1/events":
            self.server.last_events_query = self.path.split("?", 1)[1] if "?" in self.path else ""
            self._send(200, {"events": getattr(self.server, "events", [])})
            return
        if self.path.startswith("/api/v1/loops/"):
            # GetLoop resolves id OR name (service loops are addressed by
            # their TeamHarness loop id stored as the service name).
            key = self.path.rsplit("/", 1)[-1]
            loops = getattr(self.server, "loops", {})
            loop = loops.get(key)
            if loop is None:
                for row in loops.values():
                    if row.get("name") == key:
                        loop = row
                        break
            if loop is None:
                self._send(404, {"error": {"code": "loop_not_found"}})
                return
            self._send(200, loop)
            return
        if self.path.startswith("/api/v1/tasks?"):
            self._send(200, {"tasks": getattr(self.server, "task_list", [])})
            return
        if self.path == "/api/v1/tasks/t1/reviews":
            self._send(200, {"review": {"verdict": "pass", "reviewer": "critic"}})
            return
        if self.path == "/api/v1/tasks/t1/attention":
            self._send(200, {"attention": []})
            return
        if self.path.endswith("/checklist"):
            tid = self.path.rsplit("/", 2)[-2]
            cl = getattr(self.server, "checklists", {}).get(
                tid, {"task_id": tid, "items": [], "done": 0, "total": 0, "version": 1}
            )
            self._send(200, cl)
            return
        if self.path.startswith("/api/v1/tasks/") and self.path.endswith("/artifacts"):
            tid = self.path.rsplit("/", 2)[-2]
            self._send(200, {"artifacts": getattr(self.server, "artifacts", {}).get(tid, [])})
            return
        if self.path.startswith("/api/v1/tasks/"):
            single = getattr(self.server, "task_by_id", {}).get(self.path.rsplit("/", 1)[-1])
            if single is not None:
                self._send(200, single)
                return
        created = getattr(self.server, "created_tasks", {}).get(self.path.rsplit("/", 1)[-1])
        if created is not None:
            self._send(200, created)
            return
        if self.path == "/api/v1/tasks/t1":
            # Legacy convenience default for tests that seed no store.
            self._send(200, _task("submitted"))
            return
        self._send(404, {"error": {"code": "not_found"}})

    def do_POST(self) -> None:
        body = self._record()
        path = self.path
        if path == "/api/v1/tasks/bad400/attention":
            # Service-shape 400 with a structured error code (G10: the
            # adapter must forward the server's code, not mask it).
            self._send(400, {"error": {"code": "invalid_request", "message": "options are invalid"}})
            return
        if path == "/api/v1/tasks/bad400plain/attention":
            # 400 whose body carries no code field: fallback expected.
            self._send(400, {"error": "plain text, no code field"})
            return
        if path == KERNEL_TASKS:
            if getattr(self.server, "create_conflict", None) is not None:
                self._send(409, self.server.create_conflict)
                return
            payload = json.loads(body or b"{}")
            task = _task("planned")
            task["id"] = payload.get("id", task["id"])
            task["project_uid"] = payload.get("project_uid", "")
            task["assignee_id"] = payload.get("assignee_id", "")
            self.server.created_tasks[task["id"]] = task
            self._send(201, task)
            return
        if path.endswith("/assign"):
            # Real-service contract: /assign is a state transition only
            # (planned/prepared -> assigned); it does NOT persist the
            # assignee from the body.  Assignee changes go through
            # /reassign or the create body.
            tid = path.split("/")[-2]
            task = self._find_task(tid)
            task["id"] = tid
            task["status"] = "assigned"
            self._store_task(tid, task)
            self._send(200, task)
            return
        if path.endswith("/reassign"):
            # Real-service contract: /reassign persists the assignee with
            # version CAS and leaves the state unchanged (works from any
            # non-terminal state, including planned).
            payload = json.loads(body or b"{}")
            tid = path.split("/")[-2]
            task = self._find_task(tid)
            task["id"] = tid
            task["assignee_id"] = payload.get("assignee_id", task.get("assignee_id", ""))
            self._store_task(tid, task)
            self._send(200, task)
            return
        if path.endswith("/claim"):
            # Faithful kernel contract: claim takes the lease and applies
            # start (assigned/in_progress -> in_progress); other states
            # leave the row untouched (the adapter gates those anyway).
            tid = path.split("/")[-2]
            task = self._find_task(tid)
            task["id"] = tid
            if task.get("status") in ("assigned", "in_progress"):
                task["status"] = "in_progress"
            self._store_task(tid, task)
            self._send(200, task)
            return
        if path.endswith("/progress"):
            payload = json.loads(body or b"{}")
            tid = path.split("/")[-2]
            self._send(200, {"event_id": "ev-progress-1", "seq": 7, "task_id": tid,
                             "status": "in_progress", "recorded": True,
                             "progress": payload})
            return
        if path.endswith("/submit"):
            tid = path.split("/")[-2]
            task = self._find_task(tid)
            task["id"] = tid
            task["status"] = "submitted"
            task["submission_id"] = task.get("submission_id") or ("s-" + tid)
            self._store_task(tid, task)
            self._sync_task_list(tid, task)
            self._send(200, task)
            return
        if path.endswith("/accept"):
            payload = json.loads(body or b"{}")
            tid = path.split("/")[-2]
            task = self._find_task(tid)
            task["id"] = tid
            task["status"] = "completed"
            if payload.get("result") is not None:
                task["result"] = payload["result"]
            self._store_task(tid, task)
            self._sync_task_list(tid, task)
            self._send(200, task)
            return
        if path == "/api/v1/tasks/t1/submit":
            self._send(200, _task("submitted"))
            return
        if path == "/api/v1/tasks/t1/cancel":
            self._send(200, _task("cancelled"))
            return
        if path == "/api/v1/tasks/t1/attention":
            self._send(200, {"attention": {"kind": "decision", "stall_count": 0}, "task": _task("submitted")})
            return
        if path == "/api/v1/tasks/t1/reviews":
            self._send(200, {"review": {"verdict": "pass"}})
            return
        if path == "/api/v1/tasks/t1/accept":
            self._send(200, _task("completed"))
            return
        if path == "/api/v1/tasks/t1/reject":
            self._send(200, _task("revision"))
            return
        if path == "/api/v1/tasks/conflict/cancel":
            self._send(409, {"error": {"code": "cancellation_conflict"}})
            return
        if path == "/api/v1/projects":
            payload = json.loads(body or b"{}")
            # Mirror the service: project_uid is server-minted (26-char ULID)
            # when omitted; project_key stays the caller's readable key.
            uid = payload.get("project_uid") or _stub_project_ulid(self.server)
            project_key = payload.get("project_key")
            project = {
                "project_uid": uid,
                "project_key": project_key,
                "name": payload.get("name"),
                "owner_scope": payload.get("owner_scope"),
                "owner_team_id": payload.get("owner_team_id", ""),
                "status": "active",
            }
            self.server.projects[uid] = project
            if project_key:
                self.server.projects_by_key[project_key] = uid
            self._send(201, project)
            return
        if path == "/api/v1/loops":
            payload = json.loads(body or b"{}")
            self.server.loop_seq += 1
            loop = {
                "id": f"loop-test-{self.server.loop_seq}",
                "name": payload.get("name", ""),
                "project_uid": payload.get("project_uid", ""),
                "team_uid": payload.get("team_uid", ""),
                "goal": payload.get("goal", ""),
                "prompt": payload.get("prompt", ""),
                "trigger": payload.get("trigger", {"kind": "manual"}),
                "status": "active",
                "pause_sources": [],
                "max_iterations": payload.get("max_iterations", 0),
                "current_iteration": 0,
                "task_id": payload.get("task_id", ""),
                "target_kind": payload.get("target_kind", ""),
                "target_id": payload.get("target_id", ""),
                "target_room_id": payload.get("target_room_id", ""),
            }
            self.server.loops[loop["id"]] = loop
            self._send(201, loop)
            return
        if path == "/api/v1/projects/p1/complete":
            self._send(200, {"project_uid": "p1", "status": "completed"})
            return
        if path.endswith("/checklist"):
            tid = path.rsplit("/", 2)[-2]
            if tid == "stale" and (self.headers.get("If-Match") or "") != "1":
                self._send(409, {"error": {"code": "conflict_version", "message": "version conflict"}})
                return
            payload = json.loads(body or b"{}")
            items = payload.get("items", [])
            cl = {
                "task_id": tid, "items": items,
                "done": sum(1 for i in items if i.get("done")),
                "total": len(items), "version": 2,
            }
            self.server.checklists[tid] = cl
            task = self._find_task(tid)
            task["version"] = 2
            self._send(200, task)
            return
        parts = path.split("/")
        if len(parts) == 6 and parts[3] == "projects" and parts[5] in ("pause", "resume", "replan"):
            self.server.last_project_action = {"path": path, "body": json.loads(body or b"{}")}
            if parts[5] == "replan":
                project = self.server.projects.get(parts[4])
                if project is None and parts[4] == "p1":
                    project = self.server.project or {"project_uid": "p1", "status": "active"}
                self._send(200, project or {"project_uid": parts[4], "status": "active"})
                return
            status = "paused" if parts[5] == "pause" else "active"
            self._send(200, {"project_uid": parts[4], "status": status})
            return
        self._send(404, {"error": {"code": "not_found"}})


    def do_PUT(self) -> None:
        # Task meta commit surface (service contract): If-Match must carry
        # the row's current version; the body's residual replaces
        # metadata_json and the version bumps by one.
        body = self._record()
        m = re.match(r"^/api/v1/tasks/([^/]+)/meta$", self.path)
        if m is None:
            self._send(404, {"error": {"code": "not_found"}})
            return
        tid = m.group(1)
        task = self._find_task(tid)
        version = int(task.get("version") or 1)
        if_match = self.headers.get("If-Match")
        if if_match is None or str(if_match) != str(version):
            self._send(409, {"error": {"code": "conflict_version"}})
            return
        residual = json.loads(body or b"{}")
        task["metadata_json"] = residual
        task["version"] = version + 1
        self._store_task(tid, task)
        self._sync_task_list(tid, task)
        self._send(200, task)
        return


def _task(status: str) -> dict[str, Any]:
    return {
        "id": "t1", "project_uid": "p1", "title": "task", "status": status,
        "assignee_type": "worker", "assignee_id": "w1", "creator_id": "leader",
        "submission_id": "s1", "result_status": "SUCCESS", "result_digest": "abc",
        "decision_class": "r4", "decision_status": "open", "version": 1,
    }


@pytest.fixture()
def stub(monkeypatch: pytest.MonkeyPatch):
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Stub)
    server.calls = []
    server.project = None
    server.task_list = []
    server.created_tasks = {}
    server.task_by_id = {}
    server.create_conflict = None
    server.checklists: dict[str, dict[str, Any]] = {}
    server.last_project_action = None
    server.artifacts: dict[str, list[dict[str, Any]]] = {}
    server.projects: dict[str, dict[str, Any]] = {}
    server.projects_by_key: dict[str, str] = {}
    server.project_ulid_seq = 0
    server.events: list[dict[str, Any]] = []
    server.last_events_query: str = ""
    server.loops: dict[str, dict[str, Any]] = {}
    server.loop_seq = 0
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    monkeypatch.setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", f"http://127.0.0.1:{server.server_port}")
    monkeypatch.setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)
    yield server
    server.shutdown()
    server.server_close()


def _taskflow(
    action: str,
    payload: dict[str, Any],
    role: str = "worker",
    *,
    arguments: dict[str, Any] | None = None,
) -> dict[str, Any]:
    args: dict[str, Any] = {"action": action, "payload": payload}
    if arguments:
        args.update(arguments)
    return kernel_adapter.taskflow(args, action, payload, role)


def _create_calls(stub: Any) -> list[dict[str, Any]]:
    return [
        call for call in stub.calls
        if call["method"] == "POST" and call["path"] == KERNEL_TASKS
    ]


def _assert_create_idempotency(calls: list[dict[str, Any]]) -> None:
    for call in calls:
        body = json.loads(call["body"]) if isinstance(call["body"], (bytes, str)) else call["body"]
        task_id = str(body["id"])
        expected = "kernel-create:" + hashlib.sha256(task_id.encode("utf-8")).hexdigest()
        assert call["headers"].get("Idempotency-Key") == expected
        # The kernel create lane is agent-authored; it must not fabricate the
        # native task/v1 Matrix provenance headers.
        assert not any(
            key.startswith("X-AgentTeams-Origin-")
            or key.startswith("X-AgentTeams-Requester-")
            for key in call["headers"]
        )


def test_disabled_by_default(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("AGENTTEAMS_KERNEL_TASKFORGE", raising=False)
    assert kernel_adapter.enabled() is False
    assert kernel_adapter.taskflow({"action": "check_task"}, "check_task", {"taskId": "t1"}, "worker") is None


def test_kernel_flag_without_config_fails_closed(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
    monkeypatch.delenv("AGENTTEAMS_CONTROLLER_URL", raising=False)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN", raising=False)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)
    assert kernel_adapter.flag_enabled() is True
    assert kernel_adapter.enabled() is False

    for tool, result in (
        ("taskflow", kernel_adapter.taskflow(
            {"action": "check_task"}, "check_task", {"taskId": "t1"}, "worker")),
        ("projectflow", kernel_adapter.projectflow(
            {"action": "ready_nodes"}, "ready_nodes", {"projectId": "p1"})),
        ("checklist", kernel_adapter.checklist({"action": "get", "taskId": "t1"})),
    ):
        assert result is not None
        assert result["ok"] is False
        assert result["code"] == "kernel_adapter_misconfigured", tool
        assert result["status"] == 503
        assert "AGENTTEAMS_CONTROLLER_URL" in result["error"]


def test_task_list_follows_service_pages() -> None:
    rows = [
        {"id": f"t{i}", "project_uid": "p1", "parent_task_id": "", "status": "planned"}
        for i in range(kernel_adapter.TASK_LIST_PAGE_LIMIT + 1)
    ]
    pages = [
        {"tasks": rows[:kernel_adapter.TASK_LIST_PAGE_LIMIT],
         "next_offset": kernel_adapter.TASK_LIST_PAGE_LIMIT},
        {"tasks": rows[kernel_adapter.TASK_LIST_PAGE_LIMIT:]},
    ]
    calls: list[dict[str, str]] = []

    class _Client:
        def get(self, path: str, query: dict[str, str] | None = None) -> dict[str, Any]:
            calls.append({"path": path, **(query or {})})
            return pages[len(calls) - 1]

    got = kernel_adapter._list_tasks(_Client(), project_id="p1")
    assert [row["id"] for row in got] == [row["id"] for row in rows]
    assert [call.get("offset", "0") for call in calls] == ["0", str(kernel_adapter.TASK_LIST_PAGE_LIMIT)]
    assert all(call["limit"] == str(kernel_adapter.TASK_LIST_PAGE_LIMIT) for call in calls)


def test_task_list_follows_has_more_without_next_offset() -> None:
    rows = [
        {"id": f"t{i}", "project_uid": "p1", "parent_task_id": ""}
        for i in range(kernel_adapter.TASK_LIST_PAGE_LIMIT + 1)
    ]
    pages = [
        {"tasks": rows[:kernel_adapter.TASK_LIST_PAGE_LIMIT],
         "has_more": True},
        {"tasks": rows[kernel_adapter.TASK_LIST_PAGE_LIMIT:], "has_more": False},
    ]
    calls: list[dict[str, str]] = []

    class _Client:
        def get(self, path: str, query: dict[str, str] | None = None) -> dict[str, Any]:
            calls.append({"path": path, **(query or {})})
            return pages[len(calls) - 1]

    got = kernel_adapter._list_tasks(_Client(), project_id="p1")
    assert [row["id"] for row in got] == [row["id"] for row in rows]
    assert [call.get("offset") for call in calls] == [
        "0", str(kernel_adapter.TASK_LIST_PAGE_LIMIT)
    ]
    assert all(call["limit"] == str(kernel_adapter.TASK_LIST_PAGE_LIMIT) for call in calls)


def test_task_list_truncation_without_next_offset_fails_closed() -> None:
    rows = [
        {"id": f"t{i}", "project_uid": "p1", "parent_task_id": ""}
        for i in range(kernel_adapter.TASK_LIST_PAGE_LIMIT)
    ]

    class _Client:
        def get(self, path: str, query: dict[str, str] | None = None) -> dict[str, Any]:
            return {"tasks": rows}

    with pytest.raises(TaskForgeError) as excinfo:
        kernel_adapter._list_tasks(_Client(), project_id="p1")
    assert excinfo.value.code == "task_list_truncated"


def test_check_task(stub: Any) -> None:
    out = _taskflow("check_task", {"taskId": "t1"})
    assert out and out["ok"] and out["remote"] is True
    assert out["task"]["task_id"] == "t1"
    assert out["task"]["status"] == "submitted"
    assert out["task"]["review"]["verdict"] == "pass"
    call = stub.calls[0]
    assert call["path"] == "/api/v1/tasks/t1"
    assert call["headers"]["Authorization"] == "Bearer test-token"


def test_delegate_task_creates_and_assigns(stub: Any) -> None:
    out = _taskflow("delegate_task", {"taskId": "tx", "projectId": "p1", "assignedTo": "w1", "title": "do it"}, role="leader")
    assert out and out["ok"] and out["task"]["task_id"] == "tx"
    paths = [c["path"] for c in stub.calls]
    assert KERNEL_TASKS in paths and "/api/v1/tasks/tx/assign" in paths
    created = next(c for c in stub.calls if c["path"] == KERNEL_TASKS)
    body = json.loads(created["body"])
    assert body["id"] == "tx" and body["project_uid"] == "p1" and body["assignee_id"] == "w1"
    _assert_create_idempotency([created])
    assert not [c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/tasks"]


def test_delegate_create_conflict_maps_to_tool_error(stub: Any) -> None:
    stub.create_conflict = {"error": {"code": "conflict", "message": "duplicate task id"}}
    out = _taskflow(
        "delegate_task",
        {"taskId": "dup", "projectId": "p1", "assignedTo": "w1", "title": "do it"},
        role="leader",
    )
    assert out is not None and out["ok"] is False
    assert out["status"] == 409 and out["code"] == "conflict"
    _assert_create_idempotency(_create_calls(stub))


def _assigned_row(task_id: str, assignee: str) -> dict[str, Any]:
    # Service rows always carry a version (optimistic-concurrency token);
    # the meta commit's If-Match depends on it.
    return {"id": task_id, "project_uid": "p1", "title": task_id,
            "status": "assigned", "assignee_type": "worker", "assignee_id": assignee,
            "version": 1}


def test_delegate_existing_assigned_same_assignee_is_noop(stub: Any, tmp_path: Path) -> None:
    # canonical flow: plan_dag pre-assigned the node; the leader re-delegates
    # the same worker -> idempotent ok, zero writes (kernel assign is only
    # valid from planned/prepared, so a re-POST would 409 invalid_transition)
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    row = _assigned_row("t1", "w1")
    row["metadata_json"] = {
        "notifyTxn": "delegate-t1-orignonce01",
        "dispatch": {
            "policy_version": policy_fingerprint(tmp_path),
            "basis": "taskflow.delegate_task",
            "actor": "leader:w1",
            "scope": {"task_id": "t1", "project_id": "p1", "assigned_to": "w1"},
        },
    }
    stub.task_by_id["t1"] = dict(row)
    out = _taskflow(
        "delegate_task",
        {"taskId": "t1", "projectId": "p1", "assignedTo": "w1", "title": "again"},
        role="leader",
        arguments={"workspaceDir": str(tmp_path)},
    )
    assert out and out["ok"] and out["task"]["task_id"] == "t1"
    paths = [c["path"] for c in stub.calls if c["method"] == "POST"]
    assert paths == []  # no re-create, no assign, no reassign
    assert [c for c in stub.calls if c["method"] == "PUT"] == []
    assert "notification" not in out


def test_delegate_existing_assigned_different_assignee_reassigns(stub: Any) -> None:
    stub.task_by_id["t1"] = _assigned_row("t1", "w1")
    out = _taskflow("delegate_task", {"taskId": "t1", "projectId": "p1", "assignedTo": "w9", "title": "again"}, role="leader")
    assert out and out["ok"] and out["task"]["assigned_to"] == "w9"
    paths = [c["path"] for c in stub.calls if c["method"] == "POST"]
    assert paths == ["/api/v1/tasks/t1/reassign"]  # kernel reassign path, not /assign
    body = json.loads(next(c for c in stub.calls if c["path"] == "/api/v1/tasks/t1/reassign")["body"])
    assert body["assignee_id"] == "w9"


def test_delegate_existing_planned_without_assignee_reassigns_then_assigns(stub: Any) -> None:
    # Degraded plan_dag creates nodes without an assignee; /assign alone
    # would transition state but never persist the assignee (kernel
    # contract: assign is a state move only).  The adapter must therefore
    # /reassign first (works from planned, state unchanged), then /assign.
    stub.task_by_id["t1"] = {"id": "t1", "project_uid": "p1", "title": "t1", "status": "planned", "version": 1}
    out = _taskflow("delegate_task", {"taskId": "t1", "projectId": "p1", "assignedTo": "w9", "title": "again"}, role="leader")
    assert out and out["ok"]
    assert out["task"]["status"] == "assigned" and out["task"]["assigned_to"] == "w9"
    paths = [c["path"] for c in stub.calls if c["method"] == "POST"]
    assert paths == ["/api/v1/tasks/t1/reassign", "/api/v1/tasks/t1/assign"]


def test_delegate_existing_submitted_is_invalid_transition(stub: Any) -> None:
    # t1 is hardcoded submitted in the stub: work already submitted must not
    # be re-delegated (mirrors the file-backed transition discipline)
    out = _taskflow("delegate_task", {"taskId": "t1", "projectId": "p1", "assignedTo": "w9", "title": "again"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_transition" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_delegate_new_task_commits_meta_residual(stub: Any) -> None:
    # DEF-COORD-503 face 3: a fresh delegation commits the protocol
    # residual (task_id/project_id/assigned_to/status/notifyTxn) to the
    # service row's metadata_json under the row version, so the
    # controller's coordination admission can read the assignment.
    out = _taskflow("delegate_task", {"taskId": "tx", "projectId": "p1", "assignedTo": "w1", "title": "do it", "spec": "the spec"}, role="leader")
    assert out and out["ok"]
    puts = [c for c in stub.calls if c["method"] == "PUT"]
    assert [c["path"] for c in puts] == ["/api/v1/tasks/tx/meta"]
    put = puts[0]
    assert put["headers"].get("If-Match") == "1"
    body = json.loads(put["body"])
    assert body["task_id"] == "tx" and body["project_id"] == "p1"
    assert body["assigned_to"] == "w1" and body["status"] == "assigned"
    assert body["notifyTxn"].startswith("delegate-tx-")
    row = stub.created_tasks["tx"]
    assert row["version"] == 2 and row["metadata_json"]["notifyTxn"] == body["notifyTxn"]
    # Notification surfaced in the envelope; Matrix env absent in unit
    # scope, so sent=False is expected and must not fail the delegation.
    assert "notification" in out and out["notification"].get("sent") is False


def test_delegate_redelegate_rotates_txn_and_carries_residual(stub: Any) -> None:
    # DEF-COORD-503 face 3: re-delegation to a different assignee mints a
    # fresh notifyTxn (a genuinely new attempt) and carries the
    # pre-existing residual keys into the meta commit (REPLACE semantics:
    # nothing pre-existing is lost).
    row = _assigned_row("t1", "w1")
    row["version"] = 5
    row["metadata_json"] = {"notifyTxn": "delegate-t1-orignonce01", "custom_key": "survives"}
    stub.task_by_id["t1"] = dict(row)
    out = _taskflow("delegate_task", {"taskId": "t1", "projectId": "p1", "assignedTo": "w9", "title": "again"}, role="leader")
    assert out and out["ok"] and out["task"]["assigned_to"] == "w9"
    puts = [c for c in stub.calls if c["method"] == "PUT"]
    assert [c["path"] for c in puts] == ["/api/v1/tasks/t1/meta"]
    assert puts[0]["headers"].get("If-Match") == "5"
    body = json.loads(puts[0]["body"])
    assert body["custom_key"] == "survives"
    assert body["notifyTxn"] != "delegate-t1-orignonce01"
    assert body["notifyTxn"].startswith("delegate-t1-")
    assert body["assigned_to"] == "w9"


def test_delegate_same_assignee_retry_does_not_recommit(stub: Any, tmp_path: Path) -> None:
    # DEF-COORD-503 face 3 parity with file mode: a same-assignee retry of
    # an assigned task is an idempotent no-op - no meta re-commit, no
    # notification re-send (the attempt's notification already went out).
    # The recorded mandate covers the current policy, so nothing is stale.
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    row = _assigned_row("t1", "w1")
    row["version"] = 3
    row["metadata_json"] = {
        "notifyTxn": "delegate-t1-orignonce01",
        "dispatch": {
            "policy_version": policy_fingerprint(tmp_path),
            "basis": "taskflow.delegate_task",
            "actor": "leader:w1",
            "scope": {"task_id": "t1", "project_id": "p1", "assigned_to": "w1"},
        },
    }
    stub.task_by_id["t1"] = dict(row)
    out = _taskflow(
        "delegate_task",
        {"taskId": "t1", "projectId": "p1", "assignedTo": "w1", "title": "again"},
        role="leader",
        arguments={"workspaceDir": str(tmp_path)},
    )
    assert out and out["ok"]
    assert [c for c in stub.calls if c["method"] == "PUT"] == []
    assert [c for c in stub.calls if c["method"] == "POST"] == []
    assert out["task"]["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)
    assert stub.task_by_id["t1"]["metadata_json"]["notifyTxn"] == "delegate-t1-orignonce01"
    assert "notification" not in out


def test_ack_claims_then_reads(stub: Any) -> None:
    stub.task_by_id["t1"] = _assigned_row("t1", "w1")
    out = _taskflow("ack_task", {"taskId": "t1"})
    assert out and out["ok"] and out["task"]["task_id"] == "t1"
    assert out["task"]["status"] == "in_progress"
    claim = next(c for c in stub.calls if c["path"] == "/api/v1/tasks/t1/claim")
    body = json.loads(claim["body"])
    assert body["holder_type"] == "worker" and body["ttl_seconds"] == 300


def test_submit_maps_result_and_idempotency(stub: Any) -> None:
    out = _taskflow("submit_task", {"taskId": "t1", "summary": "done", "deliverables": ["a"], "resultStatus": "SUCCESS"})
    assert out and out["ok"] and out["submission_id"]
    call = next(c for c in stub.calls if c["path"] == "/api/v1/tasks/t1/submit")
    body = json.loads(call["body"])
    assert body["result"]["summary"] == "done"
    assert body["result"]["deliverables"] == ["a"]
    assert call["headers"]["Idempotency-Key"] == out["submission_id"]


def test_cancel_and_attention_and_review(stub: Any) -> None:
    # t1 has no current submission (row without submission_id), so the G9
    # submission-identity fence does not apply.
    stub.task_by_id["t1"] = {"id": "t1", "project_uid": "p1", "title": "task", "status": "submitted"}
    assert _taskflow("cancel_task", {"taskId": "t1", "reason": "stop"}, role="leader")["ok"]
    assert _taskflow("request_attention", {"taskId": "t1", "kind": "decision"})["ok"]
    assert _taskflow("review_task", {"taskId": "t1", "verdict": "pass"})["ok"]


def test_attention_forwards_nmh_and_keeps_absent_options_absent(stub: Any) -> None:
    # A self-contained NMH caller nests options / suggested / expires_at in
    # the envelope. The adapter must forward nmh verbatim and must NOT send a
    # top-level options: [] that the service would compare against the nested
    # echo (and reject as a mismatch); the service's guard sees the nested
    # options through nmh.
    stub.task_by_id["t1"] = {"id": "t1", "project_uid": "p1", "title": "task", "status": "in_flight"}
    out = _taskflow(
        "request_attention",
        {
            "taskId": "t1",
            "kind": "decision",
            "question": "Which node next?",
            "nmh": {
                "kind": "nmh_question",
                "node": "D3",
                "index": 2,
                "total": 5,
                "options": [{"id": "pg", "label": "Postgres"}],
                "suggested": "pg",
                "expires_at": "2026-11-19T00:00:00Z",
            },
            "expiresAt": "2026-11-19T00:00:00Z",
            "resolvedBy": "alice",
        },
    )
    assert out and out["ok"]
    call = next(
        c for c in stub.calls
        if c["method"] == "POST" and c["path"] == "/api/v1/tasks/t1/attention"
    )
    body = json.loads(call["body"])
    assert body["nmh"]["node"] == "D3"
    assert body["nmh"]["options"] == [{"id": "pg", "label": "Postgres"}]
    assert "options" not in body
    assert body["resolved_by"] == "alice"
    # The top-level expiresAt alias is forwarded as the canonical deadline.
    assert body["timeout_at"] == "2026-11-19T00:00:00Z"

    # An explicit top-level options[] stays on the wire (the service compares
    # it with any nested nmh.options echo).
    out = _taskflow(
        "request_attention",
        {"taskId": "t1", "kind": "decision", "options": [{"id": "a", "label": "A"}]},
    )
    assert out and out["ok"]
    calls = [
        c for c in stub.calls
        if c["method"] == "POST" and c["path"] == "/api/v1/tasks/t1/attention"
    ]
    body = json.loads(calls[-1]["body"])
    assert body["options"] == [{"id": "a", "label": "A"}]
    assert "nmh" not in body


def test_ack_requires_worker_role(stub: Any) -> None:
    out = _taskflow("ack_task", {"taskId": "t1"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_role" and out["status"] == 403


def test_ack_planned_requires_delegate_first(stub: Any) -> None:
    stub.task_by_id["t1"] = {"id": "t1", "project_uid": "p1", "title": "t1", "status": "planned"}
    out = _taskflow("ack_task", {"taskId": "t1"})
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_transition" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_ack_submitted_is_noop_without_claim(stub: Any) -> None:
    # t1 defaults to submitted: a re-ack is a no-op with zero writes
    out = _taskflow("ack_task", {"taskId": "t1"})
    assert out is not None and out["ok"] is True and out["task"]["status"] == "submitted"
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_ack_assignee_mismatch_rejects(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    stub.task_by_id["t1"] = _assigned_row("t1", "w1")
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "w2")
    out = _taskflow("ack_task", {"taskId": "t1"})
    assert out is not None and out["ok"] is False and out["code"] == "assignee_mismatch"
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "w1")
    out2 = _taskflow("ack_task", {"taskId": "t1"})
    assert out2 is not None and out2["ok"] is True and out2["task"]["status"] == "in_progress"


def test_submit_requires_worker_role(stub: Any) -> None:
    out = _taskflow("submit_task", {"taskId": "t1", "summary": "d", "deliverables": ["a"], "resultStatus": "SUCCESS"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_role" and out["status"] == 403


def test_submit_planned_requires_ack_first(stub: Any) -> None:
    stub.task_by_id["t1"] = {"id": "t1", "project_uid": "p1", "title": "t1", "status": "planned"}
    out = _taskflow("submit_task", {"taskId": "t1", "summary": "d", "deliverables": ["a"], "resultStatus": "SUCCESS"})
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_transition" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_cancel_requires_leader_role(stub: Any) -> None:
    out = _taskflow("cancel_task", {"taskId": "t1", "reason": "stop"})
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_role" and out["status"] == 403
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_cancel_submitted_task_requires_submission_id(stub: Any) -> None:
    stub.task_by_id["t1"] = _task("submitted")
    out = _taskflow("cancel_task", {"taskId": "t1", "reason": "stop"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "submission_identity_required" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_cancel_submission_id_mismatch_rejects(stub: Any) -> None:
    stub.task_by_id["t1"] = _task("submitted")
    out = _taskflow("cancel_task", {"taskId": "t1", "reason": "stop", "submissionId": "sub-other"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "submission_identity_mismatch" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_cancel_with_matching_submission_id_succeeds(stub: Any) -> None:
    stub.task_by_id["t1"] = _task("submitted")
    out = _taskflow("cancel_task", {"taskId": "t1", "reason": "stop", "submissionId": "s1"}, role="leader")
    assert out is not None and out["ok"] is True and out["task"]["status"] == "cancelled"
    post = next(c for c in stub.calls if c["path"] == "/api/v1/tasks/t1/cancel")
    assert json.loads(post["body"])["submission_id"] == "s1"


def test_delegate_rejects_paused_project(stub: Any) -> None:
    stub.project = {"project_uid": "p1", "name": "P1", "status": "paused", "pause_sources": ["teamharness"], "owner_team_id": "team-a"}
    out = _taskflow("delegate_task", {"taskId": "tp", "projectId": "p1", "assignedTo": "w1", "title": "x"}, role="leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "project_paused" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_delegate_w2_decision_class_guard(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("TEAMHARNESS_PROTOCOL_ENFORCE", "1")
    out = _taskflow("delegate_task", {"taskId": "tw", "projectId": "p1", "assignedTo": "w1", "title": "x"}, role="leader")
    assert out is not None and out["ok"] is False and out["code"] == "missing_decision_class"
    assert [c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS] == []
    out2 = _taskflow("delegate_task", {"taskId": "tw", "projectId": "p1", "assignedTo": "w1", "title": "x", "decisionClass": "r3"}, role="leader")
    assert out2 is not None and out2["ok"] is True
    created = next(c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS)
    assert json.loads(created["body"])["decision_class"] == "r3"


def test_projectflow_create_and_accept(stub: Any) -> None:
    created = kernel_adapter.projectflow({"action": "create_project"}, "create_project", {"projectId": "p1", "title": "P", "teamId": "team-a"})
    assert created and created["ok"]
    # The server mints project_uid (26-char ULID); the caller's projectId is
    # the readable project_key. The create body must not pre-mint a uid.
    project = created["project"]
    assert project["project_key"] == "p1"
    assert len(project["project_uid"]) == 26
    create_body = json.loads(next(
        c["body"] for c in stub.calls
        if c["method"] == "POST" and c["path"] == "/api/v1/projects"
    ))
    assert "project_uid" not in create_body and create_body["project_key"] == "p1"
    accepted = kernel_adapter.projectflow({"action": "accept_task_result"}, "accept_task_result", {"taskId": "t1", "submissionId": "s1", "resultStatus": "SUCCESS"})
    assert accepted and accepted["ok"] and accepted["accepted"] is True


def test_unsupported_action_is_explicit(stub: Any) -> None:
    out = _taskflow("plan_dag", {"projectId": "p1"})
    assert out is not None and out["ok"] is False
    assert out["code"] == "unsupported_remote_action"


def test_conflict_maps_to_tool_error(stub: Any) -> None:
    stub.task_by_id["conflict"] = {"id": "conflict", "project_uid": "p1", "title": "c", "status": "submitted"}
    out = kernel_adapter.taskflow({"action": "cancel_task", "payload": {"taskId": "conflict"}}, "cancel_task", {"taskId": "conflict", "reason": "x"}, "leader")
    assert out is not None and out["ok"] is False
    assert out["code"] == "cancellation_conflict"


def _projectflow(
    action: str,
    payload: dict[str, Any],
    role: str = "leader",
    *,
    arguments: dict[str, Any] | None = None,
) -> dict[str, Any]:
    args: dict[str, Any] = {"action": action, "payload": payload, "role": role}
    if arguments:
        args.update(arguments)
    return kernel_adapter.projectflow(args, action, payload)


def _install_recording_roomflow(monkeypatch: pytest.MonkeyPatch) -> list[dict[str, Any]]:
    """Record roomflow calls: create returns a room, set_room_project succeeds."""
    from mcp.common import refs

    calls: list[dict[str, Any]] = []

    def fake_roomflow(args: dict[str, Any]) -> dict[str, Any]:
        calls.append(args)
        if args.get("action") == "set_room_project":
            return {"ok": True, "tool": "roomflow", "action": "set_room_project", "updated": True}
        return {"ok": True, "tool": "roomflow", "action": "create_task_room", "roomId": "!fake:matrix.local"}

    monkeypatch.setattr(refs, "_current", None, raising=False)
    monkeypatch.setitem(refs._defined, "_roomflow", fake_roomflow)
    return calls


def test_task_view_keeps_project_uid_and_key_distinct(stub: Any) -> None:
    uid = _STUB_ULID_PREFIX + "01"
    stub.task_by_id["t1"] = {
        "id": "t1", "project_uid": uid, "project_key": "proj-key-1",
        "title": "task", "status": "submitted", "version": 1,
    }
    out = _taskflow("ack_task", {"taskId": "t1"}, role="worker")
    assert out is not None and out["ok"] is True
    view = out["task"]
    assert view["project_uid"] == uid
    assert view["project_key"] == "proj-key-1"
    # The legacy field stays uid-addressed; it never flips back to the key.
    assert view["project_id"] == uid


def test_projectflow_start_writes_room_meta_project_uid(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    room_calls = _install_recording_roomflow(monkeypatch)
    out = _projectflow("start_project", {
        "projectId": "p9",
        "title": "P9",
        "spec": "build the thing",
        "dispatchMode": "automatic",
        "tasks": [{"taskId": "n1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"}],
    })
    assert out is not None and out["ok"] is True
    project = _stub_lookup_project(stub, "p9")
    assert project is not None
    uid = project["project_uid"]
    assert len(uid) == 26 and uid != "p9"
    # The room is created first with the caller key (the row/uid do not exist
    # yet), then rewritten to projectId=uid + projectKey=key once minted.
    create = next(c for c in room_calls if c.get("action") == "create_task_room")
    assert create["payload"]["projectId"] == "p9"
    sync = next(c for c in room_calls if c.get("action") == "set_room_project")
    assert sync["payload"] == {"roomId": "!fake:matrix.local", "projectUid": uid, "projectKey": "p9"}


def test_projectflow_create_quick_writes_room_meta_project_uid(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    room_calls = _install_recording_roomflow(monkeypatch)
    out = _projectflow("create_quick_project", {
        "projectId": "p10",
        "taskId": "p10-01",
        "assignedTo": "@w1:matrix.local",
        "roomId": "!src:matrix.local",
        "spec": "quick job",
    })
    assert out is not None and out["ok"] is True
    project = _stub_lookup_project(stub, "p10")
    assert project is not None
    uid = project["project_uid"]
    sync = next(c for c in room_calls if c.get("action") == "set_room_project")
    assert sync["payload"] == {"roomId": "!fake:matrix.local", "projectUid": uid, "projectKey": "p10"}


def _task_row(task_id: str, status: str, assignee: str = "") -> dict[str, Any]:
    return {"id": task_id, "project_uid": "p1", "title": task_id, "status": status, "assignee_id": assignee}


def test_plan_dag_degraded_reconciles_and_reports_ready(stub: Any) -> None:
    stub.task_list = [_task_row("t1", "completed", "w1"), _task_row("t2", "assigned", "w2")]
    out = _projectflow("plan_dag", {
        "projectId": "p1",
        "tasks": [
            {"taskId": "t1", "title": "one", "description": "d1"},
            {"taskId": "t2", "title": "two", "dependsOn": ["t1"]},
            {"taskId": "t3", "title": "three", "dependsOn": ["t2"], "assignedTo": "w3"},
        ],
    })
    assert out and out["ok"] and out["remote"] is True and out["degraded"] is True
    assert "dependency endpoint" in out["degradedReason"]
    project = out["project"]
    assert project["plan_type"] == "dag" and project["status"] == "active" and project["team_id"] == "team-a"
    by_id = {t["task_id"]: t for t in project["tasks"]}
    assert by_id["t1"]["status"] == "completed" and by_id["t1"]["assigned_to"] == "w1"
    assert by_id["t2"]["status"] == "assigned" and by_id["t2"]["assigned_to"] == "w2"
    assert by_id["t3"]["status"] == "assigned" and by_id["t3"]["assigned_to"] == "w3"  # created + assigned
    assert [t["task_id"] for t in out["readyNodes"]] == ["t2"]  # t3 waits on t2 (assigned, not completed)
    creates = [c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS]
    assert len(creates) == 1  # only t3 was missing remotely
    body = json.loads(creates[0]["body"])
    assert body["id"] == "t3" and body["project_uid"] == "p1" and body["title"] == "three" and body["assignee_id"] == "w3"
    assert "/api/v1/tasks/t3/assign" in [c["path"] for c in stub.calls]
    _assert_create_idempotency(creates)


def test_plan_dag_invalid_graph_fails_fast(stub: Any) -> None:
    out = _projectflow("plan_dag", {
        "projectId": "p1",
        "tasks": [{"taskId": "t1", "title": "one", "dependsOn": ["ghost"]}],
    })
    assert out is not None and out["ok"] is False and out["code"] == "invalid_request"
    assert not any(c["method"] == "POST" for c in stub.calls)  # no remote writes on a bad plan


def test_plan_dag_missing_project_is_kernel_error(stub: Any) -> None:
    out = _projectflow("plan_dag", {"projectId": "missing", "tasks": [{"taskId": "t1", "title": "one"}]})
    assert out is not None and out["ok"] is False
    # G10: the adapter now forwards the server error code from the JSON
    # body instead of masking it as generic taskforge_error.
    assert out["code"] == "project_not_found" and out.get("status") == 404


def test_ready_nodes_with_plan_overlays_remote(stub: Any) -> None:
    stub.task_list = [_task_row("t1", "completed"), _task_row("t2", "assigned", "w2"), _task_row("t3", "planned")]
    out = _projectflow("ready_nodes", {
        "projectId": "p1",
        "tasks": [
            {"taskId": "t1", "title": "one"},
            {"taskId": "t2", "title": "two", "dependsOn": ["t1"]},
            {"taskId": "t3", "title": "three", "dependsOn": ["t1"]},
        ],
    })
    assert out and out["ok"] and out["degraded"] is True
    assert [t["task_id"] for t in out["readyNodes"]] == ["t2", "t3"]
    assert not any(c["method"] == "POST" for c in stub.calls)  # read-only


def test_ready_nodes_without_plan_reports_empty(stub: Any) -> None:
    stub.task_list = [_task_row("t1", "planned"), _task_row("t2", "in_progress", "w1")]
    out = _projectflow("ready_nodes", {"projectId": "p1"})
    assert out and out["ok"] and out["degraded"] is True
    assert out["readyNodes"] == []
    assert "dependency graph" in out["degradedReason"]
    by_id = {t["task_id"]: t for t in out["project"]["tasks"]}
    assert by_id["t2"]["status"] == "in_progress" and by_id["t2"]["assigned_to"] == "w1"


def test_status_mapping_revision_maps_to_submitted(stub: Any) -> None:
    stub.task_list = [_task_row("t1", "revision")]
    out = _projectflow("ready_nodes", {"projectId": "p1", "tasks": [{"taskId": "t1", "title": "one"}]})
    assert out and out["ok"]
    assert out["project"]["tasks"][0]["status"] == "submitted"


def test_kernel_project_pause_gates_ready_nodes(stub: Any) -> None:
    stub.project = {"project_uid": "p1", "name": "P1", "status": "paused", "owner_team_id": "team-a"}
    stub.task_list = [_task_row("t1", "planned")]
    out = _projectflow("ready_nodes", {"projectId": "p1", "tasks": [{"taskId": "t1", "title": "one"}]})
    assert out and out["ok"]
    assert out["readyNodes"] == []  # non-active project has no ready nodes


@pytest.mark.parametrize("action, code, status, remote_calls", [
    ("plan_loop", "invalid_request", None, 0),
    ("ready_loop_nodes", "loop_not_found", 404, 1),
    ("record_loop_iteration", "invalid_request", None, 0),
])
def test_loop_actions_fail_typed(stub: Any, action: str, code: str, status: int | None, remote_calls: int) -> None:
    # U4-2c: the loop actions are implemented; the minimal payload still
    # fails typed before any write (plan_loop validates first; the other
    # two type the loop 404 after a single read).
    out = _projectflow(action, {"projectId": "p1"})
    assert out is not None and out["ok"] is False
    assert out["code"] == code
    if status is None:
        assert "status" not in out
    else:
        assert out["status"] == status
    assert len(stub.calls) == remote_calls


def test_loop_actions_documented_degradations(stub: Any) -> None:
    # U4-2c: plan_loop requires the file-mode loop contract fields
    # (stopCondition/iterationTemplate are validated even though the
    # service has no stop_condition column); unknown loops type
    # loop_not_found; iteration bounds are validated before the ledger.
    plan = _projectflow("plan_loop", {"projectId": "p1"})
    assert plan is not None and "stopCondition" in plan["error"]
    ready = _projectflow("ready_loop_nodes", {"projectId": "p1"})
    assert ready is not None and ready["code"] == "loop_not_found"
    record = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 0, "decision": "continue"})
    assert record is not None and "iteration" in record["error"]
    bad = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 1, "decision": "explore"})
    assert bad is not None and "decision must be one of" in bad["error"]


def test_project_pause_resume_tag_teamharness_source(stub: Any) -> None:
    # The kernel reference-counts pause sources and defaults an empty
    # source to "user"; the adapter must tag its actions "teamharness" so
    # its pause/resume pairs do not collide with a human pause.
    paused = _projectflow("pause_project", {"projectId": "p1"})
    assert paused is not None and paused["ok"]
    assert paused["project"]["status"] == "paused"
    assert stub.last_project_action == {
        "path": "/api/v1/projects/p1/pause", "body": {"source": "teamharness"},
    }
    resumed = _projectflow("resume_project", {"projectId": "p1"})
    assert resumed is not None and resumed["ok"]
    assert resumed["project"]["status"] == "active"
    assert stub.last_project_action == {
        "path": "/api/v1/projects/p1/resume", "body": {"source": "teamharness"},
    }



def test_attention_400_forwards_server_code(stub: Any) -> None:
    out = kernel_adapter.taskflow(
        {"action": "request_attention", "payload": {"taskId": "bad400", "kind": "decision"}},
        "request_attention",
        {"taskId": "bad400", "kind": "decision"},
        "leader",
    )
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_request" and out["status"] == 400


def test_attention_400_without_code_falls_back(stub: Any) -> None:
    out = kernel_adapter.taskflow(
        {"action": "request_attention", "payload": {"taskId": "bad400plain", "kind": "decision"}},
        "request_attention",
        {"taskId": "bad400plain", "kind": "decision"},
        "leader",
    )
    assert out is not None and out["ok"] is False
    assert out["code"] == "taskforge_error" and out["status"] == 400

# --- #1640 task hierarchy through the adapter -----------------------------

def test_plan_dag_creates_parent_before_subtasks(stub: Any) -> None:
    plan = [
        {"taskId": "sub1", "title": "sub1", "parentTaskId": "main"},
        {"taskId": "main", "title": "main"},
    ]
    res = kernel_adapter.projectflow({"roomId": "room"}, "plan_dag",
                                     {"projectId": "p1", "tasks": plan})
    assert res["ok"] is True
    posts = [json.loads(c["body"]) for c in stub.calls
             if c["method"] == "POST" and c["path"] == KERNEL_TASKS]
    assert [p["id"] for p in posts] == ["main", "sub1"]
    assert "parent_task_id" not in posts[0]
    assert posts[1]["parent_task_id"] == "main"
    _assert_create_idempotency(_create_calls(stub))
    ready = kernel_adapter.projectflow({"roomId": "room"}, "ready_nodes",
                                       {"projectId": "p1", "tasks": plan})
    assert [n["task_id"] for n in ready["readyNodes"]] == ["sub1"]


def test_delegate_coordinating_parent_is_refused(stub: Any) -> None:
    stub.task_list = [
        {"id": "main", "project_uid": "p1", "status": "planned"},
        {"id": "sub1", "project_uid": "p1", "status": "planned", "parent_task_id": "main"},
    ]
    stub.task_by_id["sub1"] = dict(_task("planned"), id="sub1")
    res = _taskflow("delegate_task",
                    {"taskId": "main", "projectId": "p1", "assignedTo": "w1"}, "leader")
    assert res["ok"] is False
    assert res["code"] == "invalid_request"
    assert "delegate subtasks" in res["error"]
    leaf = _taskflow("delegate_task",
                     {"taskId": "sub1", "projectId": "p1", "assignedTo": "w1"}, "leader")
    assert leaf["ok"] is True


def test_report_progress_persists(stub: Any) -> None:
    out = _taskflow("report_progress", {"taskId": "t1", "status": "half", "notes": "working"})
    assert out and out["ok"] and out["remote"] is True
    assert out["persisted"] is True
    assert out["event_id"] == "ev-progress-1" and out["seq"] == 7
    assert out["progress"] == {"status": "half", "notes": "working"}
    post = next(c for c in stub.calls if c["method"] == "POST")
    assert post["path"] == "/api/v1/tasks/t1/progress"
    body = json.loads(post["body"])
    assert body == {"status": "half", "notes": "working"}


def test_report_progress_requires_worker_role(stub: Any) -> None:
    out = _taskflow("report_progress", {"taskId": "t1", "notes": "x"}, role="leader")
    assert out and out["ok"] is False
    assert out["code"] == "invalid_role" and "requires worker" in out["error"]
    assert [c for c in stub.calls if c["method"] == "POST"] == []


def test_error_code_mapping_u8() -> None:
    # U8: kernel/21 codes map to the TeamHarness MCP error vocabulary.
    m = kernel_adapter._translate_error_code
    assert m("invalid_transition", "taskflow") == "illegal_transition"
    assert m("review_not_passed", "taskflow") == "review_not_passed"
    assert m("approval_required", "taskflow") == "approval_required"
    assert m("frozen_unfreeze_requires_approval", "taskflow") == "frozen_unfreeze_requires_approval"
    assert m("not_found", "taskflow") == "task_not_found"
    assert m("not_found", "projectflow") == "project_not_found"
    assert m("already_exists", "taskflow") == "task_already_exists"
    assert m("already_exists", "projectflow") == "project_already_exists"
    assert m("conflict_version", "taskflow") == "conflict_version"


# -- checklist (P2 A+) --------------------------------------------------------


def test_checklist_disabled_by_default(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("AGENTTEAMS_KERNEL_TASKFORGE", raising=False)
    from mcp.lifecycle.checklist import checklist

    out = checklist({"action": "get", "taskId": "t1"})
    assert out["ok"] is False
    assert out["code"] == "kernel_adapter_disabled"
    assert out["status"] == 503


def test_checklist_bad_action(monkeypatch: pytest.MonkeyPatch) -> None:
    from mcp.lifecycle.checklist import checklist

    out = checklist({"action": "nope", "taskId": "t1"})
    assert out["ok"] is False
    assert out["code"] == "invalid_request"


def test_checklist_requires_task_id(stub: Any) -> None:
    out = kernel_adapter.checklist({"action": "write", "items": [{"text": "a", "done": True}]})
    assert out["ok"] is False
    assert "taskId" in out["error"]
    assert out["code"] == "invalid_request"


def test_checklist_write_sends_if_match(stub: Any) -> None:
    stub.task_by_id["cl1"] = _task("in_progress")
    out = kernel_adapter.checklist({
        "action": "write", "taskId": "cl1",
        "items": [{"text": " a ", "done": True}, {"text": "b", "done": False}],
        "baseVersion": 3,
    })
    assert out["ok"] is True and out["remote"] is True
    assert out["version"] == 2
    assert out["checklist"]["done"] == 1 and out["checklist"]["total"] == 2
    writes = [c for c in stub.calls if c["path"] == "/api/v1/tasks/cl1/checklist" and c["method"] == "POST"]
    assert writes and writes[0]["headers"].get("If-Match") == "3"
    body = json.loads(writes[0]["body"])
    assert body["items"][0]["text"] == "a"  # trimmed on the way out


def test_checklist_write_without_version_sends_no_if_match(stub: Any) -> None:
    stub.task_by_id["cl2"] = _task("in_progress")
    out = kernel_adapter.checklist({"action": "write", "taskId": "cl2", "items": []})
    assert out["ok"] is True
    assert out["checklist"]["total"] == 0  # [] clears
    writes = [c for c in stub.calls if c["path"] == "/api/v1/tasks/cl2/checklist" and c["method"] == "POST"]
    assert "If-Match" not in writes[0]["headers"]


def test_checklist_get_reads_counters(stub: Any) -> None:
    stub.task_by_id["cl3"] = _task("submitted")
    out = kernel_adapter.checklist({"action": "get", "taskId": "cl3"})
    assert out["ok"] is True and out["remote"] is True
    assert out["checklist"]["total"] == 0
    assert stub.calls[-1]["path"] == "/api/v1/tasks/cl3/checklist"


def test_checklist_stale_version_maps_conflict(stub: Any) -> None:
    stub.task_by_id["stale"] = _task("in_progress")
    out = kernel_adapter.checklist({
        "action": "write", "taskId": "stale",
        "items": [{"text": "a", "done": True}],
        "baseVersion": 7,
    })
    assert out["ok"] is False
    assert out["code"] == "conflict_version"
    assert out["status"] == 409

def test_taskflow_accept_maps_to_service(stub: Any) -> None:
    out = _taskflow("accept_task_result", {"taskId": "t1", "resultStatus": "SUCCESS"}, role="leader")
    assert out is not None and out["ok"] is True
    assert out["tool"] == "taskflow" and out["action"] == "accept_task_result"
    assert out["task"]["status"] == "completed" and out["accepted"] is True
    assert stub.calls[-1]["method"] == "POST" and stub.calls[-1]["path"] == "/api/v1/tasks/t1/accept"
    assert json.loads(stub.calls[-1]["body"])["result_status"] == "SUCCESS"


def test_taskflow_accept_reject_path(stub: Any) -> None:
    out = _taskflow("accept_task_result", {"taskId": "t1", "accepted": False, "reason": "weak evidence"}, role="leader")
    assert out is not None and out["ok"] is True and out["accepted"] is False
    assert stub.calls[-1]["path"] == "/api/v1/tasks/t1/reject"


def test_taskflow_accept_requires_leader(stub: Any) -> None:
    out = _taskflow("accept_task_result", {"taskId": "t1"}, role="worker")
    assert out is not None and out["ok"] is False
    assert out["code"] == "invalid_role" and out["status"] == 403
    assert not [c for c in stub.calls if c["path"].endswith("/accept") or c["path"].endswith("/reject")]


def test_taskflow_checkpoint_passes_through_in_kernel_mode(stub: Any) -> None:
    # checkpoint_task targets the controller-plane recovery API, not the
    # service task module: the kernel adapter must let it fall through to
    # the file-backed path instead of failing with unsupported_remote_action.
    assert _taskflow("checkpoint_task", {"taskId": "t1", "team": "w1"}, role="worker") is None

def _install_fake_roomflow(monkeypatch: pytest.MonkeyPatch) -> None:
    from mcp.common import refs

    def fake_roomflow(args: dict[str, Any]) -> dict[str, Any]:
        return {"ok": True, "tool": "roomflow", "action": "create_task_room", "roomId": "!fake:matrix.local"}

    monkeypatch.setattr(refs, "_current", None, raising=False)
    monkeypatch.setitem(refs._defined, "_roomflow", fake_roomflow)


def test_taskflow_start_creates_main_children_and_dispatches(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    _install_fake_roomflow(monkeypatch)
    out = _taskflow("start_task", {
        "taskId": "m1", "projectId": "p1", "spec": "build X",
        "roomId": "!src:matrix.local",
        "tasks": [
            {"taskId": "c1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"},
            {"taskId": "c2", "title": "B", "assignedTo": "@w2:matrix.local", "spec": "do B", "dependsOn": ["c1"]},
        ],
    }, role="leader")
    assert out is not None and out["ok"] is True
    assert out["roomId"] == "!fake:matrix.local" and out["reused"] is False
    assert out["task"]["task_id"] == "m1" and len(out["task"]["tasks"]) == 2
    assert out["dispatch"]["ok"] is True
    # Only the dependency-free root node is dispatched on start.
    assert [a["task"]["task_id"] for a in out["dispatch"]["assignments"]] == ["c1"]
    posts = [c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS]
    assert len(posts) == 3
    bodies = [json.loads(c["body"]) for c in posts]
    assert bodies[0]["id"] == "m1" and bodies[0]["task_kind"] == "main" and bodies[0]["description"] == "build X"
    assert bodies[1]["parent_task_id"] == "m1" and bodies[1]["main_task_id"] == "m1"
    assert bodies[2]["assignee_id"] == "@w2:matrix.local"
    assigned = [c["path"] for c in stub.calls if c["method"] == "POST" and c["path"].endswith("/assign")]
    assert assigned == ["/api/v1/tasks/c1/assign"]
    _assert_create_idempotency(posts)


def test_taskflow_start_requires_project_and_leader(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    _install_fake_roomflow(monkeypatch)
    no_project = _taskflow("start_task", {"taskId": "m1", "spec": "s", "tasks": [
        {"taskId": "c1", "assignedTo": "@w1:matrix.local", "spec": "a"}]}, role="leader")
    assert no_project is not None and no_project["ok"] is False and no_project["code"] == "invalid_request"
    wrong_role = _taskflow("start_task", {"taskId": "m1", "projectId": "p1", "spec": "s", "tasks": [
        {"taskId": "c1", "assignedTo": "@w1:matrix.local", "spec": "a"}]}, role="worker")
    assert wrong_role is not None and wrong_role["ok"] is False and wrong_role["code"] == "invalid_role"
    assert not [c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS]




def _seed_main(stub: Any, status: str = "in_progress", children: list[tuple[str, str, str]] | None = None) -> None:
    # Rows carry a version like real service rows (the delegate meta
    # commit's If-Match depends on it).
    stub.task_by_id["m1"] = {
        "id": "m1", "project_uid": "p1", "title": "main", "status": status,
        "task_kind": "main", "description": "build X", "version": 1,
    }
    stub.task_list = []
    for cid, cstatus, assignee in children or []:
        row = {
            "id": cid, "project_uid": "p1", "title": cid, "status": cstatus,
            "parent_task_id": "m1", "assignee_id": assignee, "description": "spec " + cid,
            "version": 1,
        }
        stub.created_tasks[cid] = row
        stub.task_list.append(row)


def test_taskflow_advance_dispatches_ready_planned_children(stub: Any) -> None:
    _seed_main(stub, "in_progress", [
        ("c1", "planned", "@w1:matrix.local"),
        ("c2", "assigned", "@w2:matrix.local"),
    ])
    out = _taskflow("advance_task", {"mainTaskId": "m1"}, role="leader")
    assert out is not None and out["ok"] is True and out["remote"] is True
    assert [a["task"]["task_id"] for a in out["assignments"]] == ["c1"]
    assigned = [c["path"] for c in stub.calls if c["method"] == "POST" and c["path"].endswith("/assign")]
    assert assigned == ["/api/v1/tasks/c1/assign"]


def test_taskflow_advance_inactive_main_refused(stub: Any) -> None:
    _seed_main(stub, "completed", [])
    out = _taskflow("advance_task", {"mainTaskId": "m1"}, role="leader")
    assert out is not None and out["ok"] is False and out["status"] == 409


def test_taskflow_advance_requires_leader(stub: Any) -> None:
    _seed_main(stub, "in_progress", [])
    out = _taskflow("advance_task", {"mainTaskId": "m1"}, role="worker")
    assert out is not None and out["ok"] is False and out["code"] == "invalid_role"


def test_taskflow_complete_submits_and_accepts_main(stub: Any) -> None:
    _seed_main(stub, "in_progress", [
        ("c1", "completed", "@w1:matrix.local"),
        ("c2", "completed", "@w2:matrix.local"),
    ])
    stub.artifacts = {"c1": [{"id": "a1", "name": "result.md"}], "c2": [{"id": "a2", "name": "result.md"}]}
    out = _taskflow("complete_task", {"taskId": "m1", "report": "final report"}, role="leader")
    assert out is not None and out["ok"] is True
    assert out["task"]["status"] == "completed" and out["task"]["task_id"] == "m1"
    paths = [c["path"] for c in stub.calls if c["method"] == "POST" and (c["path"].endswith("/submit") or c["path"].endswith("/accept"))]
    assert paths == ["/api/v1/tasks/m1/submit", "/api/v1/tasks/m1/accept"]
    accept_body = json.loads([c for c in stub.calls if c["path"] == "/api/v1/tasks/m1/accept"][0]["body"])
    assert accept_body["result_status"] == "SUCCESS" and accept_body["result"] == "final report"


def test_taskflow_complete_unfinished_subtasks_refused(stub: Any) -> None:
    _seed_main(stub, "in_progress", [
        ("c1", "completed", "@w1:matrix.local"),
        ("c2", "in_progress", "@w2:matrix.local"),
    ])
    stub.artifacts = {"c1": [{"id": "a1"}], "c2": [{"id": "a2"}]}
    out = _taskflow("complete_task", {"taskId": "m1", "report": "final report"}, role="leader")
    assert out is not None and out["ok"] is False and "c2" in out["error"]
    assert not [c for c in stub.calls if c["path"] == "/api/v1/tasks/m1/accept"]


def test_taskflow_complete_requires_registered_artifacts(stub: Any) -> None:
    _seed_main(stub, "in_progress", [("c1", "completed", "@w1:matrix.local")])
    stub.artifacts = {"c1": []}
    out = _taskflow("complete_task", {"taskId": "m1", "report": "final report"}, role="leader")
    assert out is not None and out["ok"] is False and "c1" in out["error"]


def test_taskflow_complete_idempotent_when_completed(stub: Any) -> None:
    _seed_main(stub, "completed", [("c1", "completed", "@w1:matrix.local")])
    stub.task_by_id["m1"]["result"] = "final report"
    stub.artifacts = {"c1": [{"id": "a1"}]}
    ok = _taskflow("complete_task", {"taskId": "m1", "report": "final report"}, role="leader")
    assert ok is not None and ok["ok"] is True and ok["idempotent"] is True
    drifted = _taskflow("complete_task", {"taskId": "m1", "report": "OTHER report"}, role="leader")
    assert drifted is not None and drifted["ok"] is False and drifted["status"] == 409




def test_taskflow_accept_dispatches_newly_ready_subtask(stub: Any) -> None:
    _seed_main(stub, "in_progress", [
        ("c1", "submitted", "@w1:matrix.local"),
        ("c2", "planned", "@w2:matrix.local"),
    ])
    out = _taskflow("accept_task_result", {
        "taskId": "c1", "submissionId": "s-c1", "resultStatus": "SUCCESS",
    }, role="leader")
    assert out is not None and out["ok"] is True and out["accepted"] is True
    assert out["mainTaskReady"] is False
    assert out["dispatch"]["ok"] is True
    assert [a["task"]["task_id"] for a in out["dispatch"]["assignments"]] == ["c2"]
    assigned = [c["path"] for c in stub.calls if c["method"] == "POST" and c["path"].endswith("/assign")]
    assert assigned == ["/api/v1/tasks/c2/assign"]


def test_taskflow_accept_reports_main_ready(stub: Any) -> None:
    _seed_main(stub, "in_progress", [("c1", "submitted", "@w1:matrix.local")])
    out = _taskflow("accept_task_result", {
        "taskId": "c1", "submissionId": "s-c1", "resultStatus": "SUCCESS",
    }, role="leader")
    assert out is not None and out["ok"] is True and out["accepted"] is True
    assert out["mainTaskReady"] is True
    assert out["nextAction"]["action"] == "complete_task"
    assert out["nextAction"]["taskId"] == "m1"


def test_taskflow_start_retry_preserves_original_request(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    _install_fake_roomflow(monkeypatch)
    stub.created_tasks["m1"] = {
        "id": "m1", "project_uid": "p1", "title": "m1", "status": "planned",
        "task_kind": "main", "description": "build X", "version": 1,
    }
    stub.created_tasks["c1"] = {
        "id": "c1", "project_uid": "p1", "title": "A", "status": "planned",
        "parent_task_id": "m1", "assignee_id": "@w1:matrix.local", "version": 1,
    }
    out = _taskflow("start_task", {
        "taskId": "m1", "projectId": "p1", "spec": "build X", "roomId": "!src:matrix.local",
        "tasks": [{"taskId": "c1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"}],
    }, role="leader")
    assert out is not None and out["ok"] is True and out["reused"] is True
    assert out["roomId"] == "!src:matrix.local"
    posts = [c for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS]
    assert posts == []  # no re-create on a consistent retry
    drifted = _taskflow("start_task", {
        "taskId": "m1", "projectId": "p1", "spec": "CHANGED request", "roomId": "!src:matrix.local",
        "tasks": [{"taskId": "c1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"}],
    }, role="leader")
    assert drifted is not None and drifted["ok"] is False and drifted["status"] == 409





# -- U4-2b: kernel projectflow (start/advance/replan/list_events/quick) -------


def test_projectflow_start_creates_project_and_dispatches(stub: Any, monkeypatch: Any) -> None:
    _install_fake_roomflow(monkeypatch)
    payload = {
        "projectId": "p9",
        "title": "P9",
        "spec": "build the thing",
        "dispatchMode": "automatic",
        "tasks": [
            {"taskId": "n1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"},
            {"taskId": "n2", "title": "B", "assignedTo": "@w2:matrix.local", "spec": "do B"},
            {"taskId": "n3", "title": "Coord", "assignedTo": "@w3:matrix.local", "spec": "coordinate"},
            # The parent waits for its children, so a child cannot depend on
            # its own parent without forming a cycle. n4 depends on the leaf
            # n1 instead (the plan is otherwise the same: n1/n2 ready, n4
            # blocked, the coordinating parent n3 skipped).
            {"taskId": "n4", "title": "D", "assignedTo": "@w4:matrix.local", "spec": "do D", "parentTaskId": "n3", "dependsOn": ["n1"]},
        ],
    }
    out = _projectflow("start_project", payload)
    assert out is not None and out["ok"] is True
    assert out["reused"] is False and out["roomId"] == "!fake:matrix.local"
    # n1/n2 are ready leaves; n3 is a coordinating parent (skipped); n4 is
    # blocked on the still-open leaf n1.
    assert len(out["assignments"]) == 2 and all(a["ok"] for a in out["assignments"])
    posts = [c["path"] for c in stub.calls if c["method"] == "POST"]
    assert posts[0] == "/api/v1/projects"
    assert posts.count(KERNEL_TASKS) == 4
    assert "/api/v1/tasks/n1/assign" in posts and "/api/v1/tasks/n2/assign" in posts
    assert "/api/v1/tasks/n4/assign" not in posts and "/api/v1/tasks/n3/assign" not in posts
    def _body(c: dict[str, Any]) -> dict[str, Any]:
        return json.loads(c["body"]) if isinstance(c["body"], (bytes, str)) else c["body"]

    # start_project no longer mints a project id client-side: the server mints
    # project_uid and the caller's projectId becomes project_key.
    create_body = _body(next(
        c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/projects"
    ))
    assert "project_uid" not in create_body
    assert create_body["project_key"] == "p9"
    n4_body = next(_body(c) for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS and _body(c).get("id") == "n4")
    assert n4_body["parent_task_id"] == "n3"
    assert n4_body["description"].startswith("# Original request")
    n1_body = next(_body(c) for c in stub.calls if c["method"] == "POST" and c["path"] == KERNEL_TASKS and _body(c).get("id") == "n1")
    assert n1_body["description"] == "# Original request\nbuild the thing\n\n# Your assignment\ndo A"
    _assert_create_idempotency(_create_calls(stub))


def test_projectflow_start_requires_leader_and_valid_plan(stub: Any) -> None:
    out = _projectflow("start_project", {"projectId": "p9", "tasks": [{"taskId": "n1", "assignedTo": "w", "spec": "s"}]}, role="worker")
    assert out is not None and out["ok"] is False and out["status"] == 403
    assert not [c for c in stub.calls if c["method"] == "POST"]
    out = _projectflow("start_project", {"projectId": "p9", "tasks": []})
    assert out is not None and out["ok"] is False and "nonempty tasks plan" in out["error"]
    out = _projectflow("start_project", {"tasks": [{"taskId": "n1", "assignedTo": "w", "spec": "s"}]})
    assert out is not None and out["ok"] is False and "projectId is required" in out["error"]
    out = _projectflow("start_project", {"projectId": "p9", "dispatchMode": "automatic", "tasks": [{"taskId": "n1", "spec": "s"}]})
    assert out is not None and out["ok"] is False and "assignedTo" in out["error"]


def test_projectflow_start_retry_preserves_plan(stub: Any, monkeypatch: Any) -> None:
    _install_fake_roomflow(monkeypatch)
    payload = {
        "projectId": "p9",
        "spec": "build",
        "dispatchMode": "automatic",
        "tasks": [
            {"taskId": "n1", "assignedTo": "@w1:matrix.local", "spec": "do A"},
            {"taskId": "n2", "assignedTo": "@w2:matrix.local", "spec": "do B"},
        ],
    }
    first = _projectflow("start_project", payload)
    assert first is not None and first["ok"] is True
    drifted = json.loads(json.dumps(payload))
    drifted["tasks"][0]["assignedTo"] = "@w9:matrix.local"
    posts_before = len([c for c in stub.calls if c["method"] == "POST"])
    out = _projectflow("start_project", drifted)
    assert out is not None and out["ok"] is False and out["status"] == 409
    assert "preserve the original plan" in out["error"]
    assert len([c for c in stub.calls if c["method"] == "POST"]) == posts_before
    out = _projectflow("start_project", payload)
    assert out is not None and out["ok"] is True and out["reused"] is True
    create_posts = [c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/projects"]
    assert len(create_posts) == 1


def test_projectflow_advance_manual_is_noop(stub: Any) -> None:
    out = _projectflow("advance_project", {"projectId": "p1"})
    assert out is not None and out["ok"] is True and out["skipped"] == "manual dispatch"
    assert out["assignments"] == [] and stub.calls == []


def test_projectflow_advance_dispatches_ready_planned(stub: Any) -> None:
    stub.task_list = [
        {"id": "n1", "project_uid": "p1", "title": "N1", "status": "planned", "assignee_id": "@w1:matrix.local", "description": "spec n1"},
        {"id": "n2", "project_uid": "p1", "title": "N2", "status": "assigned", "assignee_id": "@w2:matrix.local", "description": "spec n2"},
    ]
    out = _projectflow("advance_project", {"projectId": "p1", "dispatchMode": "automatic", "roomId": "!r1:matrix.local"})
    assert out is not None and out["ok"] is True
    assert len(out["assignments"]) == 1
    assert "/api/v1/tasks/n1/assign" in [c["path"] for c in stub.calls if c["method"] == "POST"]


def test_projectflow_advance_refuses_paused_project(stub: Any) -> None:
    stub.project = {"project_uid": "p1", "status": "paused"}
    stub.task_list = [{"id": "n1", "project_uid": "p1", "status": "planned", "assignee_id": "@w1:matrix.local", "description": "s"}]
    out = _projectflow("advance_project", {"projectId": "p1", "dispatchMode": "automatic"})
    assert out is not None and out["ok"] is False and out["status"] == 409
    assert "active, unpaused" in out["error"]
    out = _projectflow("advance_project", {"projectId": "missing", "dispatchMode": "automatic"})
    assert out is not None and out["ok"] is False and out["status"] == 404
    out = _projectflow("advance_project", {"projectId": "p1", "dispatchMode": "automatic"}, role="worker")
    assert out is not None and out["ok"] is False and out["status"] == 403


def test_projectflow_replan_posts_intent_event(stub: Any) -> None:
    out = _projectflow("replan_project", {"projectId": "p1"})
    assert out is not None and out["ok"] is True and out["remote"] is True
    assert stub.last_project_action["path"] == "/api/v1/projects/p1/replan"
    assert stub.last_project_action["body"] == {"source": "teamharness"}
    out = _projectflow("replan_project", {"projectId": "missing"})
    assert out is not None and out["ok"] is False and out["status"] == 404
    out = _projectflow("replan_project", {"projectId": "p1"}, role="worker")
    assert out is not None and out["ok"] is False and out["status"] == 403


def test_projectflow_list_events_maps_params(stub: Any) -> None:
    stub.events = [{"event_id": "e1", "kind": "project.replan"}]
    out = _projectflow("list_events", {"limit": 5, "projectId": "p1", "before": 1000, "taskId": "n1"})
    assert out is not None and out["ok"] is True
    assert out["events"] == [{"event_id": "e1", "kind": "project.replan"}]
    query = stub.last_events_query
    assert "limit=5" in query and "project_uid=p1" in query and "before=1000" in query and "task_id=n1" in query


def test_projectflow_create_quick_project(stub: Any, monkeypatch: pytest.MonkeyPatch) -> None:
    _install_fake_roomflow(monkeypatch)
    payload = {
        "projectId": "p9",
        "taskId": "p9-01",
        "assignedTo": "@w1:matrix.local",
        "roomId": "!src:matrix.local",
        "spec": "quick job",
    }
    out = _projectflow("create_quick_project", payload)
    assert out is not None and out["ok"] is True
    assert out["task"]["status"] == "assigned"
    assert out["task"]["room_id"] == "!src:matrix.local"
    quick_project = _stub_lookup_project(stub, "p9")
    assert quick_project is not None and quick_project["status"] == "active"
    assert quick_project["project_key"] == "p9"
    quick_body = json.loads(next(
        c["body"] for c in stub.calls
        if c["method"] == "POST" and c["path"] == "/api/v1/projects"
    ))
    assert "project_uid" not in quick_body and quick_body["project_key"] == "p9"
    _assert_create_idempotency(_create_calls(stub))
    assert "/api/v1/tasks/p9-01/assign" in [c["path"] for c in stub.calls if c["method"] == "POST"]
    out = _projectflow("create_quick_project", payload)
    assert out is not None and out["ok"] is False and out["status"] == 409
    assert "task already exists: p9-01" in out["error"]
    out = _projectflow("create_quick_project", {**payload, "taskId": "other-1"})
    assert out is not None and out["ok"] is False and "taskId must belong to projectId" in out["error"]
    for missing in ("assignedTo", "roomId", "spec"):
        bad = {k: v for k, v in payload.items() if k != missing}
        out = _projectflow("create_quick_project", bad)
        assert out is not None and out["ok"] is False


# ---------------------------------------------------------------------------
# U4-2c: loop actions (plan_loop / ready_loop_nodes / record_loop_iteration)


def _loop_payload(project_id: str = "p1", **overrides: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "projectId": project_id,
        "loopId": f"{project_id}-loop",
        "goal": "ship the thing",
        "stopCondition": "human says done",
        "iterationTemplate": "build and report",
        "maxIterations": 3,
        "tasks": [
            {"taskId": "l1", "assignedTo": "@w1:matrix.local", "spec": "loop l1"},
            {"taskId": "l2", "assignedTo": "@w2:matrix.local", "spec": "loop l2", "dependsOn": ["l1"]},
        ],
    }
    payload.update(overrides)
    return payload


def test_projectflow_plan_loop_creates_loop_rows_and_anchor(stub: Any) -> None:
    out = _projectflow("plan_loop", _loop_payload())
    assert out is not None and out["ok"] is True
    assert out["loopId"] == "p1-loop"
    assert out["anchorTask"] == "l1"
    assert out["reusedLoop"] is False
    assert out["tasksCreated"] == ["l1", "l2"]
    assert [n["task_id"] for n in out["readyLoopNodes"]] == ["l1"]  # l2 waits on l1
    created = [c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/loops"]
    assert len(created) == 1
    body = json.loads(created[0]["body"])
    assert body["name"] == "p1-loop" and body["project_uid"] == "p1" and body["team_uid"] == "team-a"
    assert body["prompt"] == "build and report" and body["max_iterations"] == 3
    assert body["task_id"] == "l1" and body["target_kind"] == "task"
    assert body["trigger"] == {"kind": "manual"}
    assert "/api/v1/tasks/l1/assign" in [c["path"] for c in stub.calls if c["method"] == "POST"]
    create_calls = _create_calls(stub)
    assert [json.loads(c["body"])["id"] for c in create_calls] == ["l1", "l2"]
    _assert_create_idempotency(create_calls)
    loop = stub.loops["loop-test-1"]
    assert loop["status"] == "active" and loop["max_iterations"] == 3


def test_projectflow_plan_loop_requires_leader_and_fields(stub: Any) -> None:
    payload = _loop_payload()
    out = _projectflow("plan_loop", payload, role="worker")
    assert out is not None and out["ok"] is False and out["status"] == 403
    for missing in ("stopCondition", "iterationTemplate"):
        bad = {k: v for k, v in payload.items() if k != missing}
        out = _projectflow("plan_loop", bad)
        assert out is not None and out["ok"] is False and missing in out["error"]
    out = _projectflow("plan_loop", {**payload, "maxIterations": 0})
    assert out is not None and out["ok"] is False and "maxIterations" in out["error"]
    out = _projectflow("plan_loop", {**payload, "currentIteration": 4})
    assert out is not None and out["ok"] is False and "currentIteration" in out["error"]
    out = _projectflow("plan_loop", {**payload, "projectId": "missing"})
    assert out is not None and out["ok"] is False and out["status"] == 404
    stub.project = {"project_uid": "p1", "name": "P1", "status": "paused", "owner_team_id": "team-a"}
    out = _projectflow("plan_loop", payload)
    assert out is not None and out["ok"] is False and out["status"] == 409
    assert "active" in out["error"]


def test_projectflow_plan_loop_replan_preserves_row(stub: Any) -> None:
    out = _projectflow("plan_loop", _loop_payload())
    assert out is not None and out["ok"] is True and out["reusedLoop"] is False
    loop_id = out["loop"]["id"]
    out2 = _projectflow("plan_loop", _loop_payload())
    assert out2 is not None and out2["ok"] is True and out2["reusedLoop"] is True
    assert out2["loop"]["id"] == loop_id
    assert out2["tasksCreated"] == []
    assert len(stub.loops) == 1
    assert len([c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/loops"]) == 1


def test_projectflow_ready_loop_nodes(stub: Any) -> None:
    out = _projectflow("ready_loop_nodes", _loop_payload())
    assert out is not None and out["ok"] is False and out["status"] == 404
    assert out["code"] == "loop_not_found"
    _projectflow("plan_loop", _loop_payload())
    out = _projectflow("ready_loop_nodes", _loop_payload())
    assert out is not None and out["ok"] is True
    assert [n["task_id"] for n in out["readyLoopNodes"]] == ["l1"]
    assert out["paused"] is False and out["pauseSources"] == []
    stub.loops["loop-test-1"]["pause_sources"] = ["manager"]
    out = _projectflow("ready_loop_nodes", _loop_payload())
    assert out is not None and out["ok"] is True
    assert out["readyLoopNodes"] == [] and out["paused"] is True
    assert out["pauseSources"] == ["manager"]


def test_projectflow_record_loop_iteration(stub: Any) -> None:
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 1, "decision": "continue"})
    assert out is not None and out["ok"] is False and out["status"] == 404
    _projectflow("plan_loop", _loop_payload())
    out = _projectflow("record_loop_iteration", {
        "projectId": "p1", "iteration": 1, "decision": "continue",
        "summary": "built the thing", "nextAction": "verify",
    })
    assert out is not None and out["ok"] is True
    assert out["iteration"] == 1 and out["decision"] == "continue"
    assert out["anchorTask"] == "l1"
    call = next(c for c in stub.calls if c["method"] == "POST" and c["path"] == "/api/v1/tasks/l1/progress")
    body = json.loads(call["body"])
    assert body["status"] == "continue"
    notes = json.loads(body["notes"])
    assert notes == {"iteration": 1, "decision": "continue", "summary": "built the thing", "next_action": "verify"}
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 4, "decision": "stop_success"})
    assert out is not None and out["ok"] is False and "maxIterations" in out["error"]
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 1, "decision": "explore"})
    assert out is not None and out["ok"] is False and "decision" in out["error"]
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 1, "decision": "continue"}, role="worker")
    assert out is not None and out["ok"] is False and out["status"] == 403


def test_projectflow_record_loop_iteration_anchor_gate(stub: Any) -> None:
    _projectflow("plan_loop", _loop_payload())
    row = stub.loops["loop-test-1"]
    assert row["task_id"] == "l1"
    stub.created_tasks["l1"]["status"] = "planned"
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "iteration": 1, "decision": "continue"})
    assert out is not None and out["ok"] is False and out["status"] == 409
    assert "assigned or in progress" in out["error"]
    stub.loops["loop-orphan"] = {
        "id": "loop-orphan", "name": "orphan-loop", "project_uid": "p1",
        "status": "active", "max_iterations": 2, "task_id": "",
    }
    out = _projectflow("record_loop_iteration", {"projectId": "p1", "loopId": "orphan-loop", "iteration": 1, "decision": "continue"})
    assert out is not None and out["ok"] is False and "anchor" in out["error"]


def test_delegate_hidden_project_falls_back_to_task_pause_state(stub: Any) -> None:
    """Project reads are project-ACL gated; a standalone/global project is
    hidden (404) from team leaders. The readable task view carries the pause
    state, so a paused project must still veto delegate_task."""
    # p2 is not in server.projects -> GET /api/v1/projects/p2 answers 404.
    stub.task_by_id["tp"] = {
        **_task("planned"), "id": "tp", "project_uid": "p2",
        "project_status": "paused", "project_pause_sources": ["user"],
    }
    out = _taskflow(
        "delegate_task",
        {"taskId": "tp", "projectId": "p2", "assignedTo": "w1", "title": "x"},
        role="leader",
    )
    assert out is not None and out["ok"] is False
    assert out["code"] == "project_paused" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


def test_delegate_hidden_project_falls_back_to_task_paused_loop(stub: Any) -> None:
    """A paused loop's summary on the task view still vetoes dispatch when the
    project read is hidden and the loops list is filtered empty."""
    stub.task_by_id["tp"] = {
        **_task("planned"), "id": "tp", "project_uid": "p2",
        "project_status": "active", "project_pause_sources": [],
        "project_paused_loops": [{"id": "l1", "name": "loop-a", "pause_sources": ["loop"]}],
    }
    out = _taskflow(
        "delegate_task",
        {"taskId": "tp", "projectId": "p2", "assignedTo": "w1", "title": "x"},
        role="leader",
    )
    assert out is not None and out["ok"] is False
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert [c["path"] for c in stub.calls if c["method"] == "POST"] == []


# ---------------------------------------------------------------------------
# TH-21 dispatch mandate parity on the kernel path
# ---------------------------------------------------------------------------


def _mandate_workspace(tmp_path: Path) -> Path:
    (tmp_path / "SOUL.md").write_text("governance v1", encoding="utf-8")
    return tmp_path


def _kernel_delegate(
    tmp_path: Path,
    *,
    task_id: str = "tx",
    assigned: str = "w1",
    account: str = "leader1",
) -> dict[str, Any]:
    return _taskflow(
        "delegate_task",
        {
            "taskId": task_id,
            "projectId": "p1",
            "assignedTo": assigned,
            "title": "do it",
            "spec": "the spec",
        },
        role="leader",
        arguments={"workspaceDir": str(tmp_path), "account_id": account},
    )


def _kernel_ack(
    tmp_path: Path, task_id: str = "tx", *, account: str = "worker1"
) -> dict[str, Any]:
    return _taskflow(
        "ack_task",
        {"taskId": task_id},
        role="worker",
        arguments={"workspaceDir": str(tmp_path), "account_id": account},
    )


def test_kernel_delegate_records_dispatch_mandate(stub: Any, tmp_path: Path) -> None:
    _mandate_workspace(tmp_path)
    out = _kernel_delegate(tmp_path)
    assert out is not None and out["ok"], out
    expected = policy_fingerprint(tmp_path)
    assert expected > 0
    dispatch = stub.created_tasks["tx"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == expected
    assert dispatch["basis"] == "taskflow.delegate_task"
    assert dispatch["actor"].startswith("leader:")
    assert dispatch["scope"] == {
        "task_id": "tx",
        "project_id": "p1",
        "assigned_to": "w1",
    }
    # The response view carries the mandate, like the file-mode task meta.
    assert out["task"]["dispatch"] == dispatch


def test_kernel_policy_change_blocks_resume(stub: Any, tmp_path: Path) -> None:
    _mandate_workspace(tmp_path)
    delegated = _kernel_delegate(tmp_path)
    assert delegated is not None and delegated["ok"], delegated
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    acked = _kernel_ack(tmp_path)
    assert acked is not None and acked["ok"] is False
    assert acked["code"] == "policy_changed" and acked["status"] == 409
    assert "policy" in acked["error"] and "delegate_task" in acked["error"]
    # The task was not resumed: no claim was sent.
    assert not [c for c in stub.calls if c["path"] == "/api/v1/tasks/tx/claim"]
    assert stub.created_tasks["tx"]["status"] == "assigned"


def test_kernel_unchanged_policy_allows_resume(stub: Any, tmp_path: Path) -> None:
    _mandate_workspace(tmp_path)
    assert _kernel_delegate(tmp_path)["ok"]
    acked = _kernel_ack(tmp_path)
    assert acked is not None and acked["ok"], acked
    assert acked["task"]["status"] == "in_progress"
    assert [c for c in stub.calls if c["path"] == "/api/v1/tasks/tx/claim"]


def test_kernel_legacy_record_without_dispatch_allows_resume(
    stub: Any, tmp_path: Path
) -> None:
    _mandate_workspace(tmp_path)
    stub.task_by_id["t1"] = _assigned_row("t1", "w1")
    acked = _kernel_ack(tmp_path, "t1")
    assert acked is not None and acked["ok"], acked
    assert "dispatch" not in acked["task"]


def test_kernel_version_zero_baseline_is_never_rejected(
    stub: Any, tmp_path: Path
) -> None:
    _mandate_workspace(tmp_path)
    row = _assigned_row("t1", "w1")
    row["metadata_json"] = {
        "dispatch": {
            "policy_version": 0,
            "basis": "taskflow.delegate_task",
            "actor": "leader:default",
            "scope": {"task_id": "t1", "project_id": "p1", "assigned_to": "w1"},
        }
    }
    stub.task_by_id["t1"] = row
    acked = _kernel_ack(tmp_path, "t1")
    assert acked is not None and acked["ok"], acked
    assert acked["task"]["status"] == "in_progress"


def test_kernel_without_workspace_records_zero_baseline(
    stub: Any, monkeypatch: pytest.MonkeyPatch
) -> None:
    # Kernel deployments that never resolve a workspace keep the legacy
    # behavior: version 0 is recorded and never enforced.
    for key in (
        "AGENTTEAMS_HARNESS_WORKSPACE_DIR",
        "TEAMHARNESS_SHARED_DIR",
        "AGENTTEAMS_SHARED_DIR",
        "AGENT_WORKSPACE",
        "TEAMHARNESS_WORKSPACE",
        "QWENPAW_WORKING_DIR",
        "COPAW_WORKING_DIR",
    ):
        monkeypatch.delenv(key, raising=False)
    delegated = _taskflow(
        "delegate_task",
        {"taskId": "tx", "projectId": "p1", "assignedTo": "w1", "title": "do it"},
        role="leader",
    )
    assert delegated is not None and delegated["ok"], delegated
    dispatch = stub.created_tasks["tx"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == 0
    acked = _taskflow("ack_task", {"taskId": "tx"}, role="worker")
    assert acked is not None and acked["ok"], acked


def test_kernel_redelegate_to_new_assignee_reanchors_mandate(
    stub: Any, tmp_path: Path
) -> None:
    _mandate_workspace(tmp_path)
    assert _kernel_delegate(tmp_path)["ok"]
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    out = _kernel_delegate(tmp_path, assigned="w2")
    assert out is not None and out["ok"], out
    assert out["task"]["assigned_to"] == "w2"
    dispatch = stub.created_tasks["tx"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == policy_fingerprint(tmp_path)
    assert dispatch["scope"]["assigned_to"] == "w2"
    # Re-anchored under the current policy, so the resume is allowed again.
    acked = _kernel_ack(tmp_path)
    assert acked is not None and acked["ok"], acked
    assert acked["task"]["status"] == "in_progress"


def test_kernel_advance_auto_dispatch_records_mandate(
    stub: Any, tmp_path: Path
) -> None:
    _mandate_workspace(tmp_path)
    _seed_main(stub, "in_progress", [("c1", "planned", "@w1:matrix.local")])
    out = _taskflow(
        "advance_task",
        {"mainTaskId": "m1"},
        role="leader",
        arguments={"workspaceDir": str(tmp_path)},
    )
    assert out is not None and out["ok"], out
    dispatch = stub.created_tasks["c1"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == policy_fingerprint(tmp_path)
    assert dispatch["scope"]["task_id"] == "c1"


def test_kernel_start_task_auto_dispatch_records_mandate(
    stub: Any, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _mandate_workspace(tmp_path)
    _install_fake_roomflow(monkeypatch)
    out = _taskflow(
        "start_task",
        {
            "taskId": "m1",
            "projectId": "p1",
            "spec": "build X",
            "roomId": "!src:matrix.local",
            "tasks": [
                {"taskId": "c1", "title": "A", "assignedTo": "@w1:matrix.local", "spec": "do A"},
            ],
        },
        role="leader",
        arguments={"workspaceDir": str(tmp_path)},
    )
    assert out is not None and out["ok"], out
    dispatch = stub.created_tasks["c1"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == policy_fingerprint(tmp_path)
    assert dispatch["scope"]["task_id"] == "c1"


def test_projectflow_advance_auto_dispatch_records_mandate(
    stub: Any, tmp_path: Path
) -> None:
    _mandate_workspace(tmp_path)
    stub.task_list = [
        {
            "id": "n1",
            "project_uid": "p1",
            "title": "N1",
            "status": "planned",
            "assignee_id": "@w1:matrix.local",
            "description": "spec n1",
            "version": 1,
        }
    ]
    out = _projectflow(
        "advance_project",
        {"projectId": "p1", "dispatchMode": "automatic", "roomId": "!r1:matrix.local"},
        arguments={"workspaceDir": str(tmp_path)},
    )
    assert out is not None and out["ok"], out
    dispatch = stub.created_tasks["n1"]["metadata_json"]["dispatch"]
    assert dispatch["policy_version"] == policy_fingerprint(tmp_path)
    assert dispatch["scope"]["task_id"] == "n1"


# ---------------------------------------------------------------------------
# TH-21 follow-up: same-assignee re-anchor + residual-commit hardening
# ---------------------------------------------------------------------------


def _count_delegate_notifications(
    monkeypatch: pytest.MonkeyPatch, sends: list[dict[str, Any]]
) -> None:
    def fake_notify(*_args: Any, **kwargs: Any) -> dict[str, Any]:
        sends.append(kwargs)
        return {
            "sent": True,
            "eventId": "$evt-reanchor",
            "roomId": "!r:test",
            "assignee": kwargs.get("assignee", ""),
        }

    monkeypatch.setattr(kernel_adapter, "_send_delegate_notification", fake_notify)


def test_kernel_same_assignee_redelegate_reanchors_after_policy_change(
    stub: Any, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _mandate_workspace(tmp_path)
    sends: list[dict[str, Any]] = []
    _count_delegate_notifications(monkeypatch, sends)
    delegated = _kernel_delegate(tmp_path)
    assert delegated is not None and delegated["ok"], delegated
    assert len(sends) == 1
    first_txn = stub.created_tasks["tx"]["metadata_json"]["notifyTxn"]
    assert stub.created_tasks["tx"]["version"] == 2
    (tmp_path / "SOUL.md").write_text("governance v2", encoding="utf-8")
    blocked = _kernel_ack(tmp_path)
    assert blocked is not None and blocked["ok"] is False
    assert blocked["code"] == "policy_changed" and blocked["status"] == 409
    for hint in ("same assignee", "reassign to a new assignee", "cancel+redelegate", "delegate_task"):
        assert hint in blocked["error"], blocked["error"]
    redelegated = _kernel_delegate(tmp_path)
    assert redelegated is not None and redelegated["ok"], redelegated
    assert "notification" not in redelegated
    # Exactly one repair commit, under the row's current version (2), with
    # the mandate re-anchored to the current policy; no re-notification and
    # no notifyTxn rotation.
    puts = [c for c in stub.calls if c["method"] == "PUT"]
    assert [c["path"] for c in puts] == ["/api/v1/tasks/tx/meta"] * 2
    assert puts[1]["headers"].get("If-Match") == "2"
    body = json.loads(puts[1]["body"])
    assert body["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)
    assert body["dispatch"]["scope"]["assigned_to"] == "w1"
    assert body["notifyTxn"] == first_txn
    row = stub.created_tasks["tx"]
    assert row["version"] == 3
    assert row["metadata_json"]["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)
    assert len(sends) == 1  # re-anchor never re-notifies
    acked = _kernel_ack(tmp_path)
    assert acked is not None and acked["ok"], acked
    assert acked["task"]["status"] == "in_progress"


def test_kernel_meta_put_failure_is_typed_and_same_assignee_repairs(
    stub: Any, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _mandate_workspace(tmp_path)
    sends: list[dict[str, Any]] = []
    _count_delegate_notifications(monkeypatch, sends)
    monkeypatch.setattr(kernel_adapter, "_META_COMMIT_DELAY_SECONDS", 0)
    original_put = kernel_adapter.TaskForgeClient.put
    fail = {"on": True}
    attempts = {"meta": 0}

    def flaky_put(
        self: Any, path: str, payload: Any = None, *,
        if_match: str | None = None, **kw: Any,
    ) -> Any:
        if fail["on"] and path.endswith("/meta"):
            attempts["meta"] += 1
            raise TaskForgeUnavailable("meta PUT dropped")
        return original_put(self, path, payload, if_match=if_match, **kw)

    monkeypatch.setattr(kernel_adapter.TaskForgeClient, "put", flaky_put)
    failed = _kernel_delegate(tmp_path)
    assert failed is not None and failed["ok"] is False
    assert failed["code"] == "dispatch_mandate_not_recorded"
    assert "dispatch_mandate_not_recorded" in failed["error"]
    assert attempts["meta"] == kernel_adapter._META_COMMIT_ATTEMPTS
    row = stub.created_tasks["tx"]
    assert row["status"] == "assigned"  # /assign succeeded
    assert not row.get("metadata_json")  # residual absent -> never OK
    assert sends == []  # commit precedes room membership/notification
    # Same-assignee retry re-anchors the missing residual and succeeds.
    fail["on"] = False
    repaired = _kernel_delegate(tmp_path)
    assert repaired is not None and repaired["ok"], repaired
    assert "notification" not in repaired
    row = stub.created_tasks["tx"]
    residual = row["metadata_json"]
    assert residual["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)
    assert residual["dispatch"]["scope"] == {
        "task_id": "tx", "project_id": "p1", "assigned_to": "w1",
    }
    txn = residual["notifyTxn"]
    assert txn.startswith("delegate-tx-")
    assert row["version"] == 2
    assert sends == []
    puts = [c for c in stub.calls if c["method"] == "PUT"]
    assert [c["path"] for c in puts] == ["/api/v1/tasks/tx/meta"]
    assert puts[0]["headers"].get("If-Match") == "1"
    # Once repaired, another same-assignee retry is a pure no-op.
    assert _kernel_delegate(tmp_path)["ok"]
    assert [c for c in stub.calls if c["method"] == "PUT"] == puts
    assert stub.created_tasks["tx"]["metadata_json"]["notifyTxn"] == txn
    assert sends == []
    acked = _kernel_ack(tmp_path)
    assert acked is not None and acked["ok"], acked


def test_kernel_meta_put_lost_response_is_idempotently_recovered(
    stub: Any, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # A commit that lands server-side but whose response is lost must not
    # fail the delegate or double-notify: the retry hits a CAS conflict and
    # the adapter accepts the already-recorded matching mandate.
    _mandate_workspace(tmp_path)
    sends: list[dict[str, Any]] = []
    _count_delegate_notifications(monkeypatch, sends)
    monkeypatch.setattr(kernel_adapter, "_META_COMMIT_DELAY_SECONDS", 0)
    original_put = kernel_adapter.TaskForgeClient.put
    meta_calls = {"n": 0}

    def lost_response_put(
        self: Any, path: str, payload: Any = None, *,
        if_match: str | None = None, **kw: Any,
    ) -> Any:
        if path.endswith("/meta"):
            meta_calls["n"] += 1
            if meta_calls["n"] == 1:
                original_put(self, path, payload, if_match=if_match, **kw)
                raise TaskForgeUnavailable("response lost after commit")
        return original_put(self, path, payload, if_match=if_match, **kw)

    monkeypatch.setattr(kernel_adapter.TaskForgeClient, "put", lost_response_put)
    out = _kernel_delegate(tmp_path)
    assert out is not None and out["ok"], out
    assert "notification" in out and len(sends) == 1
    assert meta_calls["n"] == 2  # first committed, retry saw the CAS conflict
    row = stub.created_tasks["tx"]
    assert row["version"] == 2
    assert row["metadata_json"]["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)


def test_kernel_same_assignee_redelegate_repairs_legacy_missing_mandate(
    stub: Any, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    # A pre-fence assigned record (no dispatch) is re-anchored on the next
    # same-assignee retry: the existing notifyTxn is kept and no notification
    # is sent again.
    _mandate_workspace(tmp_path)
    sends: list[dict[str, Any]] = []
    _count_delegate_notifications(monkeypatch, sends)
    row = _assigned_row("t1", "w1")
    row["metadata_json"] = {"notifyTxn": "delegate-t1-orignonce01"}
    stub.task_by_id["t1"] = dict(row)
    out = _kernel_delegate(tmp_path, task_id="t1", assigned="w1")
    assert out is not None and out["ok"], out
    puts = [c for c in stub.calls if c["method"] == "PUT"]
    assert [c["path"] for c in puts] == ["/api/v1/tasks/t1/meta"]
    body = json.loads(puts[0]["body"])
    assert body["dispatch"]["policy_version"] == policy_fingerprint(tmp_path)
    assert body["notifyTxn"] == "delegate-t1-orignonce01"
    assert sends == []
