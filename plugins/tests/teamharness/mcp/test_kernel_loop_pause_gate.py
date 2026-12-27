"""Kernel loop-only pause gate (#1402 parity on the cutover path).

The file-backed delegate gate merges loop.pause_sources from the project
meta, so an effective loop pause vetoes new dispatch even while the
project itself is active, and it applies to every task of that project
(plugins/teamharness/mcp/lifecycle/taskflow.py delegate_task ->
_loop_pause_state; #1634/doc 23: an effective pause starts no new task,
downstream release or loop iteration).  On the kernel TaskForge contract
the loop is a separate service loops row, so the adapter lists the
project's loops (the service GET supports the project_uid query) and
rejects when any of them is paused.  The rejection is the same
loop_paused 409 the service trigger route returns (handler_loops.go)
with pause_sources.

Covers the revision-loop e2e test_loop_only_pause_gates_dispatch
regression (E2E-CUTOVER-MIGRATION-R101 test 5: the loop anchor is
task B while the still-ready task A is delegated) and the surrounding
contract:

1. a paused loop in the project -> 409 loop_paused with the paused
   sources for ANY task of that project (anchor or not), and no
   create/assign/notification side effects;
2. active loop -> delegation unchanged (creates + assigns the task);
3. a paused loop owned by another project does not block;
4. the payload may name its loop explicitly (loopId/loop_id): the row is
   resolved by id when the project list does not carry it yet; a loop of
   another project is still ignored;
5. project paused keeps the pre-existing project_paused code and wins
   over the loop gate;
6. loop resolution failure (list 404/500/503, explicit loop 404) degrades
   to the pre-existing behaviour: delegation proceeds (no regression).
"""
from __future__ import annotations

import json
import sys
import threading
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest

PKG_ROOT = Path(__file__).resolve().parents[3] / "teamharness"
if str(PKG_ROOT) not in sys.path:
    sys.path.insert(0, str(PKG_ROOT))

from mcp.lifecycle import kernel_adapter  # noqa: E402

PROJECT = "p1"


def _loop(
    loop_id: str,
    task_id: str = "",
    *,
    project: str = PROJECT,
    status: str = "active",
    sources: tuple[str, ...] = (),
) -> dict[str, Any]:
    return {
        "id": loop_id,
        "name": loop_id,
        "project_uid": project,
        "task_id": task_id,
        "status": status,
        "pause_sources": list(sources),
        "max_iterations": 3,
        "current_iteration": 0,
    }


def _task(
    task_id: str,
    status: str = "planned",
    *,
    project: str = PROJECT,
    assignee: str = "",
) -> dict[str, Any]:
    return {
        "id": task_id,
        "project_uid": project,
        "title": task_id,
        "status": status,
        "assignee_type": "worker",
        "assignee_id": assignee,
        "version": 1,
    }


class _Stub(BaseHTTPRequestHandler):
    """Controller-gateway fake for the delegate call path."""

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

    def do_GET(self) -> None:  # noqa: N802
        self._record()
        path, _, query = self.path.partition("?")
        params = urllib.parse.parse_qs(query)
        if path == "/api/v1/loops":
            if self.server.loops_status != 200:
                self._send(self.server.loops_status, {"error": {"code": "unavailable"}})
                return
            project = (params.get("project_uid") or [""])[0]
            rows = [
                dict(row) for row in self.server.loops
                if not project or row.get("project_uid") == project
            ]
            self._send(200, {"loops": rows})
            return
        if path.startswith("/api/v1/loops/"):
            key = path.rsplit("/", 1)[-1]
            loop = self.server.loops_by_id.get(key)
            if loop is None:
                for row in self.server.loops:
                    if row.get("name") == key:
                        loop = row
                        break
            if loop is None:
                self._send(404, {"error": {"code": "not_found"}})
                return
            self._send(200, dict(loop))
            return
        if path.startswith("/api/v1/projects/"):
            self._send(200, dict(self.server.project))
            return
        if path == "/api/v1/tasks":
            self._send(200, {"tasks": [dict(row) for row in self.server.tasks.values()]})
            return
        if path.startswith("/api/v1/tasks/"):
            row = self.server.tasks.get(path.rsplit("/", 1)[-1])
            if row is None:
                self._send(404, {"error": {"code": "not_found"}})
                return
            self._send(200, dict(row))
            return
        self._send(404, {"error": {"code": "not_found"}})

    def do_POST(self) -> None:  # noqa: N802
        body = self._record()
        path = self.path.partition("?")[0]
        payload = json.loads(body or b"{}")
        # The kernel adapter creates tasks through its dedicated create lane
        # (taskforge_client.KERNEL_TASKS); the rest of the task calls use the
        # generic /api/v1/tasks paths. Accept both on the fake.
        if path in ("/api/v1/tasks", "/api/v1/taskforge/kernel/tasks"):
            task_id = str(payload.get("id") or "")
            row = _task(
                task_id,
                "planned",
                project=str(payload.get("project_uid") or PROJECT),
                assignee=str(payload.get("assignee_id") or ""),
            )
            row["title"] = str(payload.get("title") or task_id)
            self.server.tasks[task_id] = row
            self._send(201, dict(row))
            return
        if path == "/api/v1/loops":
            self.server.loop_seq += 1
            loop = {
                "id": f"loop-{self.server.loop_seq}",
                "name": str(payload.get("name") or ""),
                "project_uid": str(payload.get("project_uid") or ""),
                "team_uid": str(payload.get("team_uid") or ""),
                "goal": str(payload.get("goal") or ""),
                "prompt": str(payload.get("prompt") or ""),
                "trigger": payload.get("trigger") or {"kind": "manual"},
                "status": "active",
                "pause_sources": [],
                "max_iterations": payload.get("max_iterations") or 0,
                "current_iteration": 0,
                "task_id": str(payload.get("task_id") or ""),
                "target_kind": str(payload.get("target_kind") or ""),
                "target_id": str(payload.get("target_id") or ""),
                "target_room_id": str(payload.get("target_room_id") or ""),
            }
            self.server.loops.append(loop)
            self.server.loops_by_id[loop["id"]] = loop
            self._send(201, dict(loop))
            return
        parts = [p for p in path.split("/") if p]
        if len(parts) == 5 and parts[2] == "tasks":
            task_id, action = parts[3], parts[4]
            row = self.server.tasks.get(task_id)
            if row is None:
                self._send(404, {"error": {"code": "not_found"}})
                return
            row = dict(row)
            if action == "assign":
                row["status"] = "assigned"
            elif action == "reassign":
                row["assignee_id"] = str(payload.get("assignee_id") or row.get("assignee_id") or "")
            else:
                self._send(404, {"error": {"code": "not_found"}})
                return
            self.server.tasks[task_id] = row
            self._send(200, dict(row))
            return
        self._send(404, {"error": {"code": "not_found"}})

    def do_PUT(self) -> None:  # noqa: N802
        body = self._record()
        path = self.path.partition("?")[0]
        parts = [p for p in path.split("/") if p]
        if len(parts) == 5 and parts[2] == "tasks" and parts[4] == "meta":
            task_id = parts[3]
            row = self.server.tasks.get(task_id)
            if row is None:
                self._send(404, {"error": {"code": "not_found"}})
                return
            if_match = self.headers.get("If-Match")
            if if_match is not None and str(if_match) != str(row.get("version")):
                self._send(409, {"error": {"code": "conflict_version"}})
                return
            row = dict(row)
            row["metadata_json"] = json.loads(body or b"{}")
            row["version"] = int(row.get("version") or 1) + 1
            self.server.tasks[task_id] = row
            self._send(200, dict(row))
            return
        self._send(404, {"error": {"code": "not_found"}})


@pytest.fixture()
def stub(monkeypatch: pytest.MonkeyPatch):
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Stub)
    server.calls = []
    server.project = {
        "project_uid": PROJECT,
        "name": "P1",
        "status": "active",
        "owner_team_id": "team-a",
    }
    server.tasks: dict[str, dict[str, Any]] = {}
    server.loops: list[dict[str, Any]] = []
    server.loops_by_id: dict[str, dict[str, Any]] = {}
    server.loop_seq = 0
    server.loops_status = 200
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    # The kernel adapter's env contract (kernel_adapter.py): flag,
    # controller URL and token must all be present for it to be on.
    monkeypatch.setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", f"http://127.0.0.1:{server.server_port}")
    monkeypatch.setenv("AGENTTEAMS_AUTH_TOKEN", "test-token")
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)
    # Hermetic notifier: no Matrix homeserver / coordination endpoint, so
    # a successful delegation reports sent=False instead of doing network I/O.
    for name in (
        "AGENTTEAMS_MATRIX_URL",
        "AGENTTEAMS_WORKER_MATRIX_TOKEN",
        "TEAMHARNESS_COORDINATION_URL",
        "TEAMHARNESS_PROTOCOL_ENFORCE",
    ):
        monkeypatch.delenv(name, raising=False)
    yield server
    server.shutdown()
    server.server_close()


def _add_loop(stub: Any, loop: dict[str, Any]) -> dict[str, Any]:
    stub.loops.append(loop)
    stub.loops_by_id[loop["id"]] = loop
    return loop


def _delegate(stub: Any, task_id: str = "task-a", **extra: Any) -> dict[str, Any]:
    payload: dict[str, Any] = {
        "projectId": PROJECT,
        "taskId": task_id,
        "assignedTo": "w1",
        "title": "do it",
        "spec": "the spec",
    }
    payload.update(extra)
    out = kernel_adapter.taskflow(
        {"action": "delegate_task", "payload": payload},
        "delegate_task",
        payload,
        "leader",
    )
    assert out is not None
    return out


def _calls(stub: Any, method: str, path: str) -> list[dict[str, Any]]:
    return [
        call for call in stub.calls
        if call["method"] == method and call["path"].partition("?")[0] == path
    ]


def _paused_anchor_loop(task_id: str = "task-a", source: str = "user") -> dict[str, Any]:
    return _loop("loop-a", task_id, status="paused", sources=(source,))


def test_paused_loop_anchor_blocks_dispatch(stub: Any) -> None:
    _add_loop(stub, _paused_anchor_loop())
    out = _delegate(stub)
    assert out["ok"] is False
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert out["pause_sources"] == ["user"]
    assert "paused" in out["error"]
    # The veto resolves the loop by listing the project's loops with the
    # service GET query the handler supports.
    list_calls = _calls(stub, "GET", "/api/v1/loops")
    assert len(list_calls) >= 1
    query = urllib.parse.parse_qs(urllib.parse.urlsplit(list_calls[0]["path"]).query)
    assert query.get("project_uid") == [PROJECT]
    # A blocked dispatch must not create, assign or notify.
    assert [c for c in stub.calls if c["method"] == "POST"] == []
    assert [c for c in stub.calls if c["method"] == "PUT"] == []


def test_active_loop_leaves_delegation_unchanged(stub: Any) -> None:
    _add_loop(stub, _loop("loop-a", "task-a", status="active"))
    out = _delegate(stub)
    assert out["ok"] is True
    assert out["remote"] is True
    assert out["task"]["task_id"] == "task-a"
    assert out["task"]["status"] == "assigned"
    assert "notification" in out and out["notification"].get("sent") is False
    assert len(_calls(stub, "POST", "/api/v1/taskforge/kernel/tasks")) == 1
    assert len(_calls(stub, "PUT", "/api/v1/tasks/task-a/meta")) == 1


def test_paused_loop_blocks_ready_task_of_the_project(stub: Any) -> None:
    # The E2E-CUTOVER-MIGRATION-R101 test 5 shape: plan_loop anchors the
    # loop on task-b while the still-ready task-a is the delegated task.
    # File mode vetoes every task of the paused project, so the kernel
    # gate must too (it is not anchor-scoped).
    _add_loop(stub, _paused_anchor_loop("task-b"))
    out = _delegate(stub, "task-a")
    assert out["ok"] is False
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert out["pause_sources"] == ["user"]
    assert "paused" in out["error"]
    assert [c for c in stub.calls if c["method"] in {"POST", "PUT"}] == []


def test_paused_loop_in_another_project_does_not_block(stub: Any) -> None:
    # The project list query scopes the veto: a paused loop of another
    # project cannot hold this project's dispatch.
    _add_loop(stub, _loop("loop-p2", "", project="p2", status="paused", sources=("user",)))
    out = _delegate(stub, "task-a")
    assert out["ok"] is True and out["task"]["task_id"] == "task-a"


@pytest.mark.parametrize("key", ["loopId", "loop_id"])
def test_explicit_paused_loop_id_blocks_dispatch(stub: Any, key: str) -> None:
    # The payload may name its loop; the gate accepts both spellings.  The
    # project list already carries the row, so no extra loop GET is needed.
    _add_loop(stub, _loop("loop-z", "task-b", status="paused", sources=("team",)))
    out = _delegate(stub, "task-a", **{key: "loop-z"})
    assert out["ok"] is False
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert out["pause_sources"] == ["team"]
    assert len(_calls(stub, "GET", "/api/v1/loops")) == 1


def test_explicit_loop_id_gates_when_project_list_lacks_it(stub: Any) -> None:
    # Eventual consistency: the project list does not carry the row yet,
    # but the explicitly named loop resolves by id (service GetLoop).
    stub.loops_by_id["loop-z"] = _loop("loop-z", "task-b", status="paused", sources=("user",))
    out = _delegate(stub, "task-a", loopId="loop-z")
    assert out["code"] == "loop_paused" and out["pause_sources"] == ["user"]
    assert len(_calls(stub, "GET", "/api/v1/loops/loop-z")) == 1


def test_explicit_loop_of_another_project_is_ignored(stub: Any) -> None:
    # A loop row owned by another project cannot veto this project.
    _add_loop(stub, _loop("loop-p2", "task-a", project="p2", status="paused", sources=("user",)))
    out = _delegate(stub, loopId="loop-p2")
    assert out["ok"] is True and out["task"]["task_id"] == "task-a"


def test_status_paused_without_sources_still_blocks(stub: Any) -> None:
    # Defensive: the service invariant pairs paused status with a source,
    # but a paused row with an empty source list must not be dispatched.
    _add_loop(stub, _loop("loop-a", "task-a", status="paused"))
    out = _delegate(stub)
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert out["pause_sources"] == []


def test_project_paused_keeps_project_paused_code(stub: Any) -> None:
    stub.project = {"project_uid": PROJECT, "status": "paused", "pause_sources": ["user"]}
    _add_loop(stub, _paused_anchor_loop())
    out = _delegate(stub)
    assert out["ok"] is False
    assert out["code"] == "project_paused" and out["status"] == 409
    assert "pause_sources" not in out
    # The pre-existing project gate short-circuits before loop resolution.
    assert len(_calls(stub, "GET", "/api/v1/loops")) == 0


@pytest.mark.parametrize("status", [404, 500, 503])
def test_loop_list_failure_degrades_to_prior_behaviour(stub: Any, status: int) -> None:
    stub.loops_status = status
    out = _delegate(stub)
    assert out["ok"] is True and out["task"]["status"] == "assigned"


def test_explicit_loop_404_degrades_to_prior_behaviour(stub: Any) -> None:
    out = _delegate(stub, loopId="missing-loop")
    assert out["ok"] is True and out["task"]["status"] == "assigned"
    assert len(_calls(stub, "GET", "/api/v1/loops/missing-loop")) == 1


def _plan_loop(stub: Any) -> dict[str, Any]:
    """Drive the real kernel plan_loop with the e2e _loop_plan_payload shape.

    plan_loop's payload taskId is the loop anchor (task-b); task-a is the
    ready first iteration task.  Both service rows are pre-provisioned, as
    the migrated e2e fixture does through the service internal API.
    """
    stub.tasks["task-a"] = _task("task-a", "planned", assignee="w1")
    stub.tasks["task-b"] = _task("task-b", "planned", assignee="w1")
    payload = {
        "projectId": PROJECT,
        "goal": "e2e loop goal",
        "stopCondition": "e2e stop condition",
        "iterationTemplate": "e2e iteration {n}",
        "maxIterations": 2,
        "taskId": "task-b",
        "tasks": [
            {"taskId": "task-a", "title": "task A"},
            {"taskId": "task-b", "title": "task B", "dependsOn": ["task-a"]},
        ],
    }
    out = kernel_adapter.projectflow(
        {"action": "plan_loop", "payload": payload, "role": "leader"},
        "plan_loop",
        payload,
    )
    assert out is not None and out["ok"] is True, out
    loop = out["loop"]
    assert loop["task_id"] == "task-b"
    return loop


def _pause_loop(stub: Any, loop: dict[str, Any], source: str = "user") -> None:
    row = stub.loops_by_id[loop["id"]]
    row["status"] = "paused"
    row["pause_sources"] = [source]


def test_plan_loop_then_pause_blocks_ready_task(stub: Any) -> None:
    # E2E-CUTOVER-MIGRATION-R101 test 5 end to end at the adapter level:
    # plan_loop anchors the loop on task-b, the service pauses the loop
    # (the project stays active), and delegating the ready task-a must be
    # vetoed exactly like file mode's project-meta loop gate.
    loop = _plan_loop(stub)
    _pause_loop(stub, loop)
    stub.calls.clear()
    out = _delegate(stub, "task-a")
    assert out["ok"] is False
    assert out["code"] == "loop_paused" and out["status"] == 409
    assert out["pause_sources"] == ["user"]
    assert [c for c in stub.calls if c["method"] in {"POST", "PUT"}] == []


def test_plan_loop_active_loop_delegates_anchor_unchanged(stub: Any) -> None:
    # Positive control for the chain above: with the loop active the anchor
    # task delegates through the unchanged path (assign + meta commit, no
    # duplicate row creation).
    _plan_loop(stub)
    out = _delegate(stub, "task-b")
    assert out["ok"] is True
    assert out["task"]["task_id"] == "task-b" and out["task"]["status"] == "assigned"
    assert _calls(stub, "POST", "/api/v1/tasks") == []
    assert _calls(stub, "POST", "/api/v1/taskforge/kernel/tasks") == []
    assert len(_calls(stub, "POST", "/api/v1/tasks/task-b/assign")) == 1
