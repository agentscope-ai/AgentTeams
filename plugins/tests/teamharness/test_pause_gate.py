"""#1402 refactor B: the Python-side pause gate (#1431 acceptance).

Once a pause takes effect: no new tasks are delegated, no downstream is
released, no next round opens; in-flight tasks can still ack/submit and
land their result. ``resume_project`` (agent-callable) only clears the
legacy ``status`` — ``loop.pause_sources`` is cleared by the Go API admin
action alone, an agent cannot self-resolve.

Authoritative state is ``loop.pause_sources`` in the project meta (written
by the Go side); the legacy ``project.status == "paused"`` stays
compatible and contributes the ``"project"`` source.

Covers (spec 3):
1. ``pause_sources=["user"]`` -> delegate_task rejected
2. ``pause_sources=["user","project"]`` -> delegate rejected, ack/submit succeed
3. ready_loop_nodes -> readyLoopNodes=[], paused=true, pauseSources=["user"]
4. plan_loop -> rejected
5. record_loop_iteration -> recorded but paused=true, readyLoopNodes=[]
6. legacy ``status="paused"`` (no sources) -> same effect as 1/3
7. resume_project (agent) -> the authoritative merge re-pauses against the
   durable remote state, sources remain, delegate still rejected; the
   Go-side clear of the sources unblocks delegation
8. pause persisted during membership validation (after the initial read,
   before the send) -> send suppressed, task stays prepared

Covers (#1402 conditional commit, the overlap between the entry pull and
the submit write-back):
9. pause lands on the remote between the worker's pull and its submit
   write-back -> the conditional commit (If-Match on the observed ETag)
   merges the pause state and the committed remote meta keeps the full
   pause state (status, pause_sources, paused_by_project, extra loop
   keys) while the worker's task update lands
10. the conditional commit conflicts once (a second pause source drifts
    in between the read and the commit) -> the bounded retry
    re-snapshots, re-merges and converges with every source preserved
11. storage drifts the meta during every commit window -> the bounded
    budget (3 attempts) is exhausted and _sync_project returns False
12. no remote pause -> the commit is verified against the committed ETag
    (the empty expectation must not early-return over the re-read) and
    the worker-authored fields land in the final remote meta

Covers (#1402 conditional commit, the later boundary and fail-closed):
13. no pause in the snapshot, but the remote is paused before the commit
    (the 409 path) -> the retry re-snapshots and the committed meta
    keeps the pause
14. no pause in the merged meta, but a pause lands between the commit
    and the verify re-read (the removed early-return pin) -> the
    committed-ETag re-check catches the new version and the retry keeps
    the pause in both the committed meta and the local copy
15. the maintainer's #1402 P1 overlap (snapshot -> human pause ->
    ETag/commit): the remote serves the unpaused body first, the pause
    lands immediately after that read (new body, new ETag) -> the
    versioned read (stat -> cat -> stat) detects the version change,
    discards the stale read, re-reads, merges the pause and commits the
    paused body — the final remote meta keeps pause_sources=["user"] and
    status="paused", the worker's task update is present, and a fresh
    pull reports paused
16. the remote version flips between the bracketing stats on every read
    (a writer in flight on every attempt) -> the bounded versioned read
    discards every body and exhausts its attempts, and _sync_project
    returns False without ever attempting a commit (no stale commit)
17. the controller rejects the conditional commit (404/405 = the
    controller predates the endpoint, 428, 503) -> fail closed:
    _sync_project returns False and the meta is never written through an
    unconditional filesync push
18. the remote meta object is absent (no ETag to match) -> the normal
    first push: the directory push INCLUDING meta.json (no conditional
    commit, no exclusion) is the commit, and the sync returns its result
19. the ETag probe fails (a storage error, not an absent object) ->
    fail closed: no commit attempted, and no directory push that omits
    meta.json either (an unknown remote version is never half-written)

Covers (#1402 round 13, the reverse direction — release resurrected):
20. a cache pulled while ``pause_sources=["user"]`` survives an admin
    resume: the next progress sync commits the stale copy, and the
    durable source set must stay released (``[]``), not be unioned back;
21. the remote loop carries no ``pause_sources`` key at all -> the absent
    controller-owned key means "no pause"; the stale local source is
    dropped, not written back;
22. no remote loop object -> both controller-owned keys
    (``pause_sources``, ``paused_by_project``) are dropped while the
    worker-owned loop content still lands.

Covers (#1402 round 14, project-level status is controller-owned too —
``PauseProject`` / ``ResumeProject`` write it under the strict CAS):
23. pause -> cache -> controller resume -> ordinary progress sync: the
    durable status stays ``active`` (the stale cache cannot restore
    ``paused``), while the progress field lands;
24. the same rule for a terminal status: a stale local ``active`` cannot
    reopen a completed project;
25. positive control: MCP ``pause_project`` / ``resume_project`` are
    deliberate control actions and still author the status.
"""

from __future__ import annotations

import hashlib
import importlib
import importlib.util
import json
import sys
from pathlib import Path
from typing import Any

import pytest


REPO_ROOT = Path(__file__).resolve().parents[3]
MCP_DIR = REPO_ROOT / "plugins" / "teamharness" / "mcp"

WORKER = "@worker-a:example.test"
ROOM = "!pause-gate:example.test"


def _load_server() -> Any:
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_pause_gate_test",
        MCP_DIR / "server.py",
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(MCP_DIR))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(MCP_DIR))
    return module


@pytest.fixture()
def server() -> Any:
    return _load_server()


def _arguments(workspace: Path, action: str, **payload: Any) -> dict[str, Any]:
    return {"workspaceDir": str(workspace), "action": action, "payload": payload}


def _write_project(workspace: Path, project_id: str, meta: dict[str, Any]) -> None:
    path = workspace / "shared" / "projects" / project_id / "meta.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")


def _read_project(workspace: Path, project_id: str) -> dict[str, Any]:
    path = workspace / "shared" / "projects" / project_id / "meta.json"
    return json.loads(path.read_text(encoding="utf-8"))


def _write_task(workspace: Path, task_id: str, meta: dict[str, Any]) -> None:
    path = workspace / "shared" / "tasks" / task_id / "meta.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")


def _read_task(workspace: Path, task_id: str) -> dict[str, Any]:
    path = workspace / "shared" / "tasks" / task_id / "meta.json"
    return json.loads(path.read_text(encoding="utf-8"))


def _meta_etag(meta: dict[str, Any]) -> str:
    """A deterministic per-content etag: models the object store's
    content-derived ETag, so a version is addressed by what it contains
    — the same property the controller's strict CAS (If-Match) relies on."""
    return hashlib.sha256(
        json.dumps(meta, sort_keys=True, ensure_ascii=False).encode("utf-8")
    ).hexdigest()


class FakeProjectStorage:
    """The filesync + conditional-commit fake behind one remote meta store.

    Models the #1402 conflict windows under the conditional commit flow:

    - ``pull`` writes the current remote object to the local file, then
      applies ``pull_mutation`` once (the concurrent Controller write
      that lands right after the worker's pull);
    - ``cat`` reads the remote object without touching local state, then
      applies ``cat_mutation`` once (the concurrent Controller write that
      lands right after the worker's body read — the maintainer's
      snapshot -> pause -> ETag window);
    - ``etag`` returns the store's content-derived etag (absent object
      -> the does-not-exist error ``mc stat --json`` produces;
      ``etag_read_error`` forces a non-absent probe failure) and, when
      ``stat_mutation`` is set, applies it after every etag read (a
      writer in flight between the bracketing stats);
    - a single-file push of a project meta is a hard test error
      (tripwire): the #1402 flow must commit the meta through the
      controller's conditional endpoint, never through an unconditional
      filesync push;
    - ``commit(project_id, meta, etag)`` (installed over
      ``server.sync._commit_project_meta``) is the strict CAS: it
      applies ``window_mutation`` first (drift landing between the
      worker's read and its commit), a mismatch with the store's current
      etag returns the 409 shape, a match writes the meta and returns
      its new etag, then ``commit_mutation`` is applied (drift landing
      between the commit and the verify re-read); ``fail_closed``
      returns a scripted non-409 endpoint failure (428/503/404/405)
      instead of touching the store;
    - a directory push WITHOUT an exclusion mirrors the local meta.json
      into the store (the first push: the directory push including
      meta.json is the commit); one that excludes meta.json (the
      conditional-commit path) never touches the meta object; both are
      recorded and succeed;
    - task pushes are recorded and succeed.

    In the real system the Controller's CreateProject writes the meta to
    object storage, so a live project normally has a remote meta (and
    therefore an ETag); tests of the conditional-commit path seed the
    store accordingly. The store is left empty only for the first-push
    case (spec 18): the remote object is absent, and the directory push
    including meta.json is the commit.
    """

    def __init__(
        self,
        remote: dict[str, dict[str, Any]] | None = None,
        *,
        pull_mutation: Any = None,
        cat_mutation: Any = None,
        stat_mutation: Any = None,
        window_mutation: Any = None,
        commit_mutation: Any = None,
        drift_always: bool = False,
        fail_closed: dict[str, Any] | None = None,
        etag_read_error: str | None = None,
    ) -> None:
        self.remote: dict[str, dict[str, Any]] = {
            key: dict(value) for key, value in (remote or {}).items()
        }
        self.pull_mutation = pull_mutation
        self.cat_mutation = cat_mutation
        self.stat_mutation = stat_mutation
        self.window_mutation = window_mutation
        self.commit_mutation = commit_mutation
        self.drift_always = drift_always
        self.fail_closed = fail_closed
        self.etag_read_error = etag_read_error
        self.calls: list[dict[str, Any]] = []
        self.commit_calls = 0
        self.commits: list[tuple[str, dict[str, Any]]] = []

    @staticmethod
    def _is_directory(path: str) -> bool:
        return "." not in path.rsplit("/", 1)[-1]

    def _etag(self, path: str) -> str | None:
        meta = self.remote.get(path)
        return _meta_etag(meta) if meta is not None else None

    def __call__(self, arguments: dict[str, Any]) -> dict[str, Any]:
        action = str(arguments.get("action") or "")
        path = str(arguments.get("path") or "")
        local = Path(arguments["workspaceDir"]) / Path(*path.split("/"))
        self.calls.append(dict(arguments))
        if action == "cat":
            meta = self.remote.get(path)
            if meta is None:
                return {
                    "ok": False,
                    "error": f"<ERROR> The object {path} does not exist.",
                }
            result = {"ok": True, "content": json.dumps(meta)}
            if self.cat_mutation is not None:
                # The concurrent Controller write lands immediately after
                # this body read: the body is served, THEN the store
                # changes (new body, new etag).
                self.remote[path] = self.cat_mutation(self.remote[path])
                if not self.drift_always:
                    self.cat_mutation = None
            return result
        if action == "etag":
            if self.etag_read_error is not None:
                return {"ok": False, "error": self.etag_read_error}
            etag = self._etag(path)
            if etag is None:
                return {
                    "ok": False,
                    "error": f"<ERROR> The object {path} does not exist.",
                }
            result = {"ok": True, "etag": etag}
            if self.stat_mutation is not None:
                # A writer in flight between the bracketing stats: the
                # version the caller just read is already stale.
                self.remote[path] = self.stat_mutation(self.remote[path])
                if not self.drift_always:
                    self.stat_mutation = None
            return result
        if action == "pull":
            meta = self.remote.get(path)
            if meta is None:
                return {
                    "ok": False,
                    "error": f"<ERROR> The object {path} does not exist.",
                }
            local.parent.mkdir(parents=True, exist_ok=True)
            local.write_text(json.dumps(meta), encoding="utf-8")
            if self.pull_mutation is not None:
                self.remote[path] = self.pull_mutation(self.remote[path])
                if not self.drift_always:
                    self.pull_mutation = None
            return {"ok": True}
        if action == "push":
            if self._is_directory(path):
                if "exclude" not in arguments:
                    # The first push: the directory mirror carries no
                    # exclusion, so the local meta.json lands in the
                    # store — the directory push IS the commit.
                    meta_local = local / "meta.json"
                    if meta_local.is_file():
                        self.remote[f"{path}/meta.json"] = json.loads(
                            meta_local.read_text(encoding="utf-8")
                        )
                return {"ok": True}
            if path.startswith("shared/projects/") and path.endswith("meta.json"):
                raise AssertionError(
                    "tripwire: the project meta was pushed through filesync; the #1402 "
                    "flow must commit it through the controller's conditional endpoint"
                )
            self.remote[path] = json.loads(local.read_text(encoding="utf-8"))
            return {"ok": True}
        if action == "stat":
            return {"ok": True, "exists": path in self.remote}
        return {"ok": True}

    def commit_task(
        self,
        task_id: str,
        meta: dict[str, Any],
        etag: str | None,
        team: str = "",
        if_none_match: bool = False,
    ) -> dict[str, Any]:
        """The fake ``_commit_task_meta``: a strict CAS on the task object
        (create-if-absent when ``if_none_match``: an existing object is a
        conflict, an absent one is created)."""
        path = f"shared/tasks/{task_id}/meta.json"
        self.commit_calls += 1
        self.commits.append((task_id, dict(meta)))
        current = self._etag(path)
        if current is not None and current != etag:
            return {"ok": False, "conflict": True, "error": "409"}
        self.remote[path] = dict(meta)
        return {"ok": True, "etag": self._etag(path)}

    def commit(self, project_id: str, meta: dict[str, Any], etag: str) -> dict[str, Any]:
        """The fake ``_commit_project_meta``: a strict CAS against the
        store, in the read -> commit -> verify window order."""
        path = f"shared/projects/{project_id}/meta.json"
        self.commit_calls += 1
        self.commits.append((etag, json.loads(json.dumps(meta))))
        if self.fail_closed is not None:
            return dict(self.fail_closed)
        if self.window_mutation is not None:
            self.remote[path] = self.window_mutation(self.remote[path])
            if not self.drift_always:
                self.window_mutation = None
        if etag != self._etag(path):
            return {
                "ok": False,
                "conflict": True,
                "error": "the project meta changed after the read (409); re-snapshot and re-commit",
            }
        self.remote[path] = json.loads(json.dumps(meta))
        committed_etag = self._etag(path)
        if self.commit_mutation is not None:
            self.remote[path] = self.commit_mutation(self.remote[path])
            if not self.drift_always:
                self.commit_mutation = None
        return {"ok": True, "etag": committed_etag}


def _install_sync_fakes(
    monkeypatch: Any, server: Any, storage: FakeProjectStorage
) -> None:
    """Install the storage fake as both halves of the #1402 write path:
    the filesync actions (refs proxy on the server module) and the
    controller's conditional commit (module global on server.sync)."""
    monkeypatch.setattr(server, "_filesync", storage)
    monkeypatch.setattr(server.sync, "_commit_project_meta", storage.commit)
    # The Task guards pull the authoritative task before a cross-actor
    # write (ack/submit/review). These tests model a task that already
    # exists in shared storage, so the pull succeeds as a no-op and the
    # local copy stays authoritative: the pause semantics under test are
    # the project gate, not the task-read failure path (covered by the
    # protocol-guard suite).
    monkeypatch.setattr(server, "_pull_task", lambda arguments, task_id: True)
    monkeypatch.setattr(server, "_remote_task_absent", lambda arguments, task_id: False)
    # The task meta commit is the conditional, version-bound path too; the
    # fake models both endpoints so a delegate/ack/submit in these tests
    # never reaches the real controller client.
    monkeypatch.setattr(server.sync, "_commit_task_meta", storage.commit_task)


def _loop(
    pause_sources: list[str] | None = None,
    *,
    tasks: list[dict[str, Any]] | None = None,
    current_iteration: int = 0,
) -> dict[str, Any]:
    if tasks is None:
        tasks = [
            {
                "task_id": "pg-task-01",
                "title": "In-flight pass",
                "assigned_to": WORKER,
                "depends_on": [],
                "status": "in_progress",
            },
        ]
    loop: dict[str, Any] = {
        "goal": "iterate until done",
        "stop_condition": "all checks green",
        "iteration_template": "run the checks",
        "max_iterations": 3,
        "current_iteration": current_iteration,
        "status": "running",
        "tasks": tasks,
    }
    if pause_sources is not None:
        loop["pause_sources"] = pause_sources
    return loop


def _project(
    project_id: str, *, status: str, loop: dict[str, Any] | None = None
) -> dict[str, Any]:
    meta: dict[str, Any] = {
        "project_id": project_id,
        "title": f"Pause gate {project_id}",
        "status": status,
        "plan_type": "loop" if loop is not None else "dag",
        "tasks": [],
    }
    if loop is not None:
        meta["loop"] = loop
    return meta


def _delegate_args(workspace: Path, project_id: str, task_id: str) -> dict[str, Any]:
    return _arguments(
        workspace,
        "delegate_task",
        projectId=project_id,
        taskId=task_id,
        roomId=ROOM,
        assignedTo=WORKER,
    )


def _taskflow_module() -> Any:
    return importlib.import_module("mcp.lifecycle.taskflow")


@pytest.mark.parametrize("status", ["waiting_user", "blocked", "completed"])
@pytest.mark.parametrize("during_membership", [False, True])
def test_delegate_honors_loop_decision_before_preparation_and_send(
    server: Any, tmp_path: Path, monkeypatch: Any, status: str, during_membership: bool
) -> None:
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    key = "shared/projects/p/meta.json"
    loop = _loop(tasks=[{"task_id": "p-next", "status": "planned"}])
    if not during_membership:
        loop["status"] = status
    storage = FakeProjectStorage({key: _project("p", status="active", loop=loop)})
    _install_sync_fakes(monkeypatch, server, storage)
    sent = []

    def membership(*args: Any, **kwargs: Any) -> dict[str, Any]:
        if during_membership:
            storage.remote[key]["loop"]["status"] = status
        return {"ok": True}

    monkeypatch.setattr(server, "_validate_assignee_membership", membership)
    monkeypatch.setattr(
        server, "_send_delegate_notification",
        lambda *a, **kw: sent.append(kw["task_id"]) or {"sent": True, "eventId": "$dispatch"},
    )
    args = _delegate_args(tmp_path, "p", "p-next")
    result = server._taskflow(args)

    assert sent == []
    assert result["ok"] is False
    assert status in result["error"]
    assert storage.remote[key]["loop"]["tasks"][0]["status"] == "planned"
    if during_membership:
        assert _read_task(tmp_path, "p-next")["status"] == "prepared"
    else:
        assert not (tmp_path / "shared/tasks/p-next").exists()

    # A fresh decision to continue must allow a prepared assignment to resume.
    storage.remote[key]["loop"]["status"] = "running"
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *a, **kw: {"ok": True})
    assert server._taskflow(args)["ok"] is True
    assert sent == ["p-next"]


def test_delegate_rejected_when_paused_via_sources(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 1: loop.pause_sources=["user"] blocks a new delegation."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    workspace = tmp_path / "agent"
    meta = _project("pg-1", status="active", loop=_loop(pause_sources=["user"]))
    _write_project(workspace, "pg-1", meta)
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-1/meta.json": meta})
    )

    result = server._taskflow(_delegate_args(workspace, "pg-1", "pg-1-next"))

    assert result["ok"] is False
    assert result["action"] == "delegate_task"
    assert result["error"] == "project is paused (sources: user)"


def test_inflight_ack_submit_succeed_while_delegate_blocked(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 2: ["user","project"] blocks delegation; the in-flight task
    still acks and submits and its result lands in the project node."""
    monkeypatch.setattr(
        _taskflow_module(),
        "_task_completion_notification",
        lambda *args, **kwargs: {"sent": True, "eventId": "$pg-completion"},
    )
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    workspace = tmp_path / "agent"
    task_id = "pg-2-inflight"
    loop_tasks = [
        {
            "task_id": task_id,
            "title": "In-flight pass",
            "assigned_to": WORKER,
            "depends_on": [],
            "status": "assigned",
        },
    ]
    meta = _project(
        "pg-2",
        status="active",
        # Canonical Go-side order: lowercased, deduped, sorted.
        loop=_loop(pause_sources=["project", "user"], tasks=loop_tasks),
    )
    _write_project(workspace, "pg-2", meta)
    _write_task(
        workspace,
        task_id,
        {
            "task_id": task_id,
            "project_id": "pg-2",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
        },
    )
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-2/meta.json": meta})
    )

    # New dispatch is blocked; both sources are reported (sorted).
    delegate = server._taskflow(_delegate_args(workspace, "pg-2", "pg-2-next"))
    assert delegate["ok"] is False
    assert delegate["error"] == "project is paused (sources: project, user)"

    # The in-flight task still acks (assigned -> in_progress).
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    ack = server._taskflow(_arguments(workspace, "ack_task", taskId=task_id))
    assert ack["ok"] is True
    assert ack["task"]["status"] == "in_progress"

    # ...and submits (in_progress -> submitted); the result lands.
    submit = server._taskflow(
        _arguments(workspace, "submit_task", taskId=task_id, status="SUCCESS", summary="done")
    )
    assert submit["ok"] is True
    assert submit["task"]["status"] == "submitted"
    meta = _read_project(workspace, "pg-2")
    assert meta["loop"]["tasks"][0]["status"] == "submitted"
    assert meta["loop"]["pause_sources"] == ["project", "user"]


def test_ready_loop_nodes_reports_paused(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 3: paused -> readyLoopNodes=[] with paused/pauseSources exposed.
    The second task is dependency-ready, so the empty list proves the gate."""
    workspace = tmp_path / "agent"
    loop_tasks = [
        {
            "task_id": "pg-3-a",
            "title": "Done pass",
            "assigned_to": WORKER,
            "depends_on": [],
            "status": "completed",
        },
        {
            "task_id": "pg-3-b",
            "title": "Next pass",
            "assigned_to": WORKER,
            "depends_on": ["pg-3-a"],
            "status": "planned",
        },
    ]
    meta = _project(
        "pg-3", status="active", loop=_loop(pause_sources=["user"], tasks=loop_tasks)
    )
    _write_project(workspace, "pg-3", meta)
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-3/meta.json": meta})
    )

    result = server._projectflow(_arguments(workspace, "ready_loop_nodes", projectId="pg-3"))

    assert result["ok"] is True
    assert result["readyLoopNodes"] == []
    assert result["paused"] is True
    assert result["pauseSources"] == ["user"]


def test_plan_loop_rejected_when_paused(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 4: plan_loop is refused while paused and writes nothing."""
    workspace = tmp_path / "agent"
    meta = _project("pg-4", status="active", loop=_loop(pause_sources=["user"]))
    _write_project(workspace, "pg-4", meta)
    meta_before = _read_project(workspace, "pg-4")
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-4/meta.json": meta})
    )

    result = server._projectflow(
        _arguments(
            workspace,
            "plan_loop",
            projectId="pg-4",
            goal="iterate",
            stopCondition="done",
            iterationTemplate="run",
            maxIterations=3,
            tasks=[
                {
                    "taskId": "pg-4-x",
                    "title": "x",
                    "assignedTo": WORKER,
                    "dependsOn": [],
                    "status": "planned",
                },
            ],
        )
    )

    assert result["ok"] is False
    assert result["error"] == "project is paused (sources: user)"
    assert _read_project(workspace, "pg-4") == meta_before


def test_iteration_waits_for_sync_before_signalling_or_releasing_work(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    key = "shared/projects/p/meta.json"
    loop = _loop(tasks=[{"task_id": "next", "status": "planned"}])
    storage = FakeProjectStorage(
        {key: _project("p", status="active", loop=loop)},
        fail_closed={"ok": False, "error": "503"},
    )
    _install_sync_fakes(monkeypatch, server, storage)
    args = _arguments(
        tmp_path, "record_loop_iteration", projectId="p", iteration=1,
        decision="continue", verdict={"passed": True},
    )
    failed = server._projectflow(args)

    assert failed["ok"] is False
    assert failed["retryable"] and failed["statePersisted"] and not failed["synced"]
    assert failed["readyLoopNodes"] == []
    assert "notificationNeeded" not in failed
    assert storage.remote[key]["loop"]["current_iteration"] == 0
    assert not list((tmp_path / "shared/events").glob("*/*.json"))

    storage.fail_closed = None
    retried = server._projectflow(args)
    assert retried["ok"] is True
    assert [n["task_id"] for n in retried["readyLoopNodes"]] == ["next"]
    assert server._projectflow(args)["idempotent"] is True
    assert len(storage.remote[key]["loop"]["history"]) == 1
    events = (tmp_path / "shared/events").glob("*/*.json")
    assert sorted(json.loads(f.read_text())["event_type"] for f in events) == [
        "SIG-DECISION", "SIG-VERDICT",
    ]


def test_iteration_returns_pause_merged_during_conditional_commit(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    key = "shared/projects/p/meta.json"
    loop = _loop(tasks=[{"task_id": "next", "status": "planned"}])
    storage = FakeProjectStorage(
        {key: _project("p", status="active", loop=loop)},
        window_mutation=lambda meta: {**meta, "loop": {**meta["loop"], "pause_sources": ["user"]}},
    )
    _install_sync_fakes(monkeypatch, server, storage)
    result = server._projectflow(_arguments(
        tmp_path, "record_loop_iteration", projectId="p", iteration=1, decision="continue",
    ))

    assert result["ok"] is True
    assert storage.commit_calls == 2
    assert storage.remote[key]["loop"]["current_iteration"] == 1
    assert result["paused"] is True
    assert result["pauseSources"] == ["user"]
    assert result["loop"] == result["project"]["loop"] == storage.remote[key]["loop"]
    assert result["readyLoopNodes"] == []


def test_record_iteration_lands_but_releases_nothing_when_paused(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 5: the in-flight iteration is recorded, but nothing is released
    downstream and no next round opens (readyLoopNodes=[])."""
    workspace = tmp_path / "agent"
    meta = _project(
        "pg-5", status="active", loop=_loop(pause_sources=["user"], current_iteration=0)
    )
    _write_project(workspace, "pg-5", meta)
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-5/meta.json": meta})
    )

    result = server._projectflow(
        _arguments(
            workspace,
            "record_loop_iteration",
            projectId="pg-5",
            iteration=1,
            decision="continue",
            summary="iteration one",
        )
    )

    assert result["ok"] is True
    assert result["paused"] is True
    assert result["pauseSources"] == ["user"]
    assert result["readyLoopNodes"] == []
    # The in-flight iteration still landed in the project state.
    meta = _read_project(workspace, "pg-5")
    assert meta["loop"]["current_iteration"] == 1
    # The recorded entry may carry newer additive fields (e.g. revision);
    # assert the fields this contract owns instead of exact-dict equality.
    entry = meta["loop"]["history"][0]
    for key, value in {
        "iteration": 1,
        "decision": "continue",
        "summary": "iteration one",
        "next_action": "",
    }.items():
        assert entry[key] == value
    assert meta["loop"]["pause_sources"] == ["user"]


def test_legacy_paused_status_gates_like_sources(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 6: legacy status="paused" (no pause_sources) gates delegation and
    ready nodes the same way, reporting the "project" source."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    workspace = tmp_path / "agent"
    meta = _project("pg-6", status="paused", loop=_loop())
    _write_project(workspace, "pg-6", meta)
    _install_sync_fakes(
        monkeypatch, server, FakeProjectStorage({"shared/projects/pg-6/meta.json": meta})
    )

    delegate = server._taskflow(_delegate_args(workspace, "pg-6", "pg-6-next"))
    assert delegate["ok"] is False
    assert delegate["error"] == "project is paused (sources: project)"

    ready = server._projectflow(_arguments(workspace, "ready_loop_nodes", projectId="pg-6"))
    assert ready["ok"] is True
    assert ready["readyLoopNodes"] == []
    assert ready["paused"] is True
    assert ready["pauseSources"] == ["project"]


def test_resume_keeps_sources_and_admin_clear_unblocks(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 7: the agent's resume_project clears only the legacy status
    locally, but the authoritative merge re-pauses it against the durable
    remote state (a remote paused status is never written over with
    active) — pause_sources remain, delegation stays blocked, and only
    the Go API admin action (a durable clear of status + sources)
    unblocks it. An agent cannot self-resolve."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *args, **kwargs: {
            "sent": True,
            "eventId": "$pg-fresh",
            "roomId": kwargs.get("room_id", ""),
            "assignee": kwargs.get("assignee", ""),
        },
    )
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *args, **kwargs: {"ok": True})
    workspace = tmp_path / "agent"
    meta_path = "shared/projects/pg-7/meta.json"
    meta = _project("pg-7", status="paused", loop=_loop(pause_sources=["user"]))
    _write_project(workspace, "pg-7", meta)
    storage = FakeProjectStorage({meta_path: meta})
    _install_sync_fakes(monkeypatch, server, storage)

    # The agent resume clears the legacy status locally; the write-back's
    # authoritative merge re-pauses it against the durable remote state.
    resumed = server._projectflow(_arguments(workspace, "resume_project", projectId="pg-7"))
    assert resumed["ok"] is True
    assert resumed["synced"] is True
    meta = _read_project(workspace, "pg-7")
    assert meta["status"] == "paused"
    assert meta["loop"]["pause_sources"] == ["user"]

    # ...so the project is still paused: delegation stays blocked. The
    # legacy status contributes the "project" source alongside the
    # explicit one (spec 6 rule).
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    still = server._taskflow(_delegate_args(workspace, "pg-7", "pg-7-next"))
    assert still["ok"] is False
    assert still["error"] == "project is paused (sources: project, user)"

    # The Go API admin action clears the pause durably (status + sources)
    # -> dispatch unblocks.
    meta = _read_project(workspace, "pg-7")
    cleared = {**meta, "status": "active", "loop": {**meta["loop"], "pause_sources": []}}
    _write_project(workspace, "pg-7", cleared)
    storage.remote[meta_path] = cleared
    freed = server._taskflow(
        _arguments(
            workspace,
            "delegate_task",
            projectId="pg-7",
            taskId="pg-7-next",
            roomId=ROOM,
            assignedTo=WORKER,
            title="Next round",
            spec="do it",
        )
    )
    assert freed["ok"] is True
    assert freed["task"]["status"] == "assigned"


def test_presend_refresh_failure_suppresses_send(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 8b: the pre-send refresh is authoritative — if shared storage
    cannot be read, nothing is sent (never dispatch on an unreadable state)."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    workspace = tmp_path / "agent"
    meta = _project("pg-8b", status="active", loop=_loop())
    _write_project(workspace, "pg-8b", meta)
    storage = FakeProjectStorage({"shared/projects/pg-8b/meta.json": meta})
    _install_sync_fakes(monkeypatch, server, storage)
    sent: list[dict[str, Any]] = []

    def _membership_with_outage(*args: Any, **kwargs: Any) -> dict[str, Any]:
        # The pull the pre-send refresh needs now fails (storage outage).
        storage.remote.pop("shared/projects/pg-8b/meta.json", None)
        return {"ok": True}

    monkeypatch.setattr(server, "_validate_assignee_membership", _membership_with_outage)
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *args, **kwargs: sent.append(dict(kwargs)) or {"sent": True, "eventId": "$x"},
    )

    result = server._taskflow(_delegate_args(workspace, "pg-8b", "pg-8b-next"))

    assert sent == []
    assert result["ok"] is False
    assert "cannot refresh the authoritative project state" in result["error"]
    assert _read_task(workspace, "pg-8b-next")["status"] == "prepared"


def test_pause_during_membership_validation_suppresses_send(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 8: a pause persisted during membership validation - after
    delegate_task's initial pause read, before the send - is already
    effective at the pre-send re-check: the assignment is suppressed,
    the task stays prepared, and nothing is committed to assigned."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    workspace = tmp_path / "agent"
    meta = _project("pg-8", status="active", loop=_loop())
    _write_project(workspace, "pg-8", meta)
    storage = FakeProjectStorage({"shared/projects/pg-8/meta.json": meta})
    _install_sync_fakes(monkeypatch, server, storage)
    sent: list[dict[str, Any]] = []

    def _membership_with_pause(*args: Any, **kwargs: Any) -> dict[str, Any]:
        # Storage interleaving: the Controller's PauseProject lands in
        # SHARED STORAGE while room membership is being validated — after
        # the initial read, before the pre-send decision. The local copy
        # is deliberately left stale: only the authoritative refresh can
        # see this pause (the maintainer's round-16 repro).
        remote = dict(storage.remote["shared/projects/pg-8/meta.json"])
        remote["loop"] = {**remote["loop"], "pause_sources": ["user"]}
        storage.remote["shared/projects/pg-8/meta.json"] = remote
        return {"ok": True}

    monkeypatch.setattr(server, "_validate_assignee_membership", _membership_with_pause)
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *args, **kwargs: sent.append(dict(kwargs))
        or {
            "sent": True,
            "eventId": "$pg-never-sent",
            "roomId": kwargs.get("room_id", ""),
            "assignee": kwargs.get("assignee", ""),
        },
    )

    result = server._taskflow(_delegate_args(workspace, "pg-8", "pg-8-next"))

    # The send was suppressed and the failure matches the pre-check shape.
    assert sent == []
    assert result["ok"] is False
    assert result["action"] == "delegate_task"
    assert "paused" in result["error"]
    # The task stays prepared - it was never committed to assigned.
    task = _read_task(workspace, "pg-8-next")
    assert task["status"] == "prepared"
    # The project task state was not marked assigned either.
    meta = _read_project(workspace, "pg-8")
    nodes = meta["tasks"] + meta["loop"]["tasks"]
    assert not any(
        isinstance(item, dict) and item.get("task_id") == "pg-8-next" for item in nodes
    )
    assert all(item.get("status") != "assigned" for item in nodes)


def test_pause_between_pull_and_submit_survives_write_back(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 9 (the maintainer's #1402 overlap): the worker pulls an active
    meta, a human pause (status=paused, loop.pause_sources=["user"]) lands
    on the remote between that pull and the submit write-back.  The
    conditional commit must merge the pause state into the write and the
    committed remote meta must keep the full pause state while the
    worker's task update lands."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    monkeypatch.setattr(
        _taskflow_module(),
        "_task_completion_notification",
        lambda *args, **kwargs: {"sent": True, "eventId": "$pg9-completion"},
    )
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    workspace = tmp_path / "agent"
    task_id = "pg-9-inflight"
    loop_tasks = [
        {
            "task_id": task_id,
            "title": "In-flight pass",
            "assigned_to": WORKER,
            "depends_on": [],
            "status": "assigned",
        },
    ]
    base_meta = _project("pg-9", status="active", loop=_loop(tasks=loop_tasks))
    storage = FakeProjectStorage(
        {"shared/projects/pg-9/meta.json": base_meta},
        pull_mutation=lambda meta: {
            **meta,
            "status": "paused",
            "loop": {
                **meta["loop"],
                "pause_sources": ["user"],
                "paused_by_project": False,
                "last_paused_at": "2026-10-31T00:00:00Z",
            },
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, "pg-9", base_meta)
    _write_task(
        workspace,
        task_id,
        {
            "task_id": task_id,
            "project_id": "pg-9",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
        },
    )

    submit = server._taskflow(
        _arguments(workspace, "submit_task", taskId=task_id, status="SUCCESS", summary="done")
    )

    assert submit["ok"] is True
    assert submit["task"]["status"] == "submitted"
    # Two commits: the create-if-absent task meta (its first write-back —
    # the P1 shape, conditional since #1498 instead of an unguarded push)
    # and the project meta (the #1402 conditional commit under the pause
    # merge).
    assert storage.commit_calls == 2
    task_meta = storage.remote["shared/tasks/pg-9-inflight/meta.json"]
    assert task_meta["status"] == "submitted"
    final = storage.remote["shared/projects/pg-9/meta.json"]
    assert final["status"] == "paused"
    loop = final["loop"]
    assert loop["pause_sources"] == ["user"]
    assert loop["paused_by_project"] is False
    assert loop["last_paused_at"] == "2026-10-31T00:00:00Z"
    # The worker's update landed alongside the preserved pause state.
    assert loop["tasks"][0]["task_id"] == task_id
    assert loop["tasks"][0]["status"] == "submitted"
    # The directory mirror must never have written meta.json.
    dir_pushes = [
        call
        for call in storage.calls
        if call.get("action") == "push" and call.get("path") == "shared/projects/pg-9"
    ]
    assert dir_pushes
    assert all(call.get("exclude") == ["meta.json"] for call in dir_pushes)
    # A fresh pull reports the pause to the reader: the explicit source plus
    # the "project" source contributed by the legacy status (spec 6 rule).
    assert server.sync._pull_project(_arguments(workspace, "noop"), "pg-9") is True
    state_module = importlib.import_module("mcp.project.state")
    paused, sources = state_module._loop_pause_state(_read_project(workspace, "pg-9"))
    assert paused is True
    assert sources == ["project", "user"]


@pytest.mark.parametrize("window", [
    "healthy", "recover", "first_assignment", "unavailable", "peer_conflict", "cancel_conflict",
    "new_owner", "advanced", "removed", "cancel_before_retry",
    "ack_conflict", "receipt_conflict", "task_cancel_conflict", "audit_conflict",
    "deleted_project", "different_project", "invalid_base", "legacy",
    "txn_conflict", "event_conflict", "read_error", "local_only", "cross_project_reassignment",
])
def test_assignment_project_retry(server, tmp_path, monkeypatch, window):
    """A delivered assignment and its plan update can succeed independently."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "synthetic")
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0, 0))
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *a: {"ok": True})
    sends = []
    monkeypatch.setattr(server, "_send_delegate_notification",
                        lambda *a, **kw: sends.append(kw) or {"sent": True, "eventId": "$new"})
    project_path = "shared/projects/p1/meta.json"
    task_path = "shared/tasks/t1/meta.json"
    old = "@old:example.test"
    task = {"task_id": "t1", "project_id": "p1", "status": "assigned",
            "assigned_to": old, "eventId": "$old", "room_id": ROOM}
    node = {"task_id": "t1", "status": "assigned", "assigned_to": old}
    peer = {"task_id": "other", "status": "planned"}
    if window == "first_assignment":
        node.update(status="planned", assigned_to=WORKER)
    project = {"project_id": "p1", "status": "active", "tasks": [dict(node), dict(peer)],
               "source_room_id": "!source:example.test"}
    storage = FakeProjectStorage({project_path: project, task_path: task})
    _install_sync_fakes(monkeypatch, server, storage)

    if window == "first_assignment":
        del storage.remote[task_path]

    def pull(args, task_id):
        if task_path in storage.remote:
            _write_task(Path(args["workspaceDir"]), task_id, storage.remote[task_path])
        return True

    monkeypatch.setattr(server, "_pull_task", pull)
    if window != "healthy":
        storage.fail_closed = {"ok": False, "error": "HTTP 503"}
    first = server._taskflow(_delegate_args(tmp_path / "first", "p1", "t1"))
    receipt = json.loads(json.dumps(storage.remote[task_path]))
    assert receipt["assigned_to"] == WORKER and receipt["eventId"] == "$new"
    assert receipt["status"] == "assigned"
    if window == "healthy":
        assert first["ok"] and first["synced"]
    else:
        assert not first["ok"] and not first["synced"] and first["retryable"]
        assert first["notification"]["eventId"] == "$new"
        assert "notificationNeeded" not in first
        assert storage.remote[project_path] == project
    if window != "unavailable":
        storage.fail_closed = None

    def intervene(meta):
        if window == "ack_conflict":
            receipt.update(status="in_progress", history=[{"action": "ack_task"}])
        if window == "receipt_conflict":
            receipt.update(eventId="$newer", notifyTxn="other", assigned_to="@newer:example.test")
        if window == "task_cancel_conflict":
            receipt.update(status="cancelled", cancel_reason="stop", replacement_task_id="t2",
                           history=[{"action": "cancel_task"}])
        if window == "txn_conflict":
            receipt.update(notifyTxn="other")
        if window == "event_conflict":
            receipt.update(eventId="$newer")
        if window == "audit_conflict":
            receipt.update(history=[{"action": "keep"}])
        storage.remote[task_path] = json.loads(json.dumps(receipt))
        meta["tasks"][1]["status"] = "completed"
        if window == "cancel_conflict":
            meta["tasks"][0].update(status="cancelled", cancellation={"reason": "stop"})
        if window == "new_owner":
            meta["tasks"][0]["assigned_to"] = "@newer:example.test"
        if window == "advanced":
            meta["tasks"][0]["status"] = "in_progress"
        if window == "removed":
            meta["tasks"].pop(0)
        return meta

    if window.endswith("_conflict") or window in {"new_owner", "advanced", "removed"}:
        storage.window_mutation = intervene
    if window == "cancel_before_retry":
        storage.remote[task_path].update(status="cancelled", cancel_reason="stop")
        receipt.update(status="cancelled", cancel_reason="stop")
    if window == "deleted_project":
        # Pull the plan, then delete it before the repair's versioned read.
        def delete_after_pull(args, task_id):
            storage.remote.pop(project_path)
            return pull(args, task_id)
        monkeypatch.setattr(server, "_pull_task", delete_after_pull)
    if window == "invalid_base":
        receipt["project_assignment_base"] = None
        storage.remote[task_path] = dict(receipt)
        storage.remote[project_path]["tasks"][0]["assigned_to"] = "@newer:example.test"
    if window == "legacy":
        receipt.pop("project_assignment_base")
        storage.remote[task_path] = dict(receipt)
    if window in {"different_project", "cross_project_reassignment"}:
        receipt["project_id"] = "p2"
        storage.remote[task_path] = dict(receipt)
    if window == "read_error":
        def filesync(call):
            if call["action"] == "cat" and call["path"] == task_path:
                return {"ok": False, "error": "HTTP 503"}
            return storage(call)
        monkeypatch.setattr(server, "_filesync", filesync)
    if window == "local_only":
        _write_task(tmp_path / "retry", "t1", receipt)
        del storage.remote[task_path]
        monkeypatch.setattr(server, "_pull_task", lambda *args: False)
        monkeypatch.setattr(server.sync, "_remote_task_absent", lambda *args: True)
    args = _delegate_args(tmp_path / "retry", "p1", "t1")
    if window == "cross_project_reassignment":
        args["payload"]["assignedTo"] = "@other:example.test"
    retry = server._taskflow(args)
    # A byte-identical rewrite can still race a Worker ACK. Only the
    # prepare and the original receipt may touch task metadata.
    assert [meta["status"] for key, meta in storage.commits if key == "t1"] == [
        "prepared", "assigned",
    ]
    assert len(sends) == 1 and sends[0]["assignee"] == WORKER
    if window == "local_only":
        assert not retry["ok"] and task_path not in storage.remote
        assert storage.remote[project_path]["tasks"] == [node, peer]
        return
    assert storage.remote[task_path] == receipt
    if window == "deleted_project":
        assert not retry["ok"] and project_path not in storage.remote
        return
    final = storage.remote[project_path]["tasks"]
    if window == "legacy":
        assert retry["ok"] and retry["notification"]["reused"]
        assert final == [node, peer]
        return
    if window in {"healthy", "recover", "first_assignment", "peer_conflict", "audit_conflict"}:
        assert retry["ok"] and retry["synced"] and retry["notification"]["reused"]
        assert final[0] == {**node, "status": "assigned", "assigned_to": WORKER,
                            "source_room_id": "!source:example.test"}
    else:
        assert not retry["ok"]
        if window in {"ack_conflict", "receipt_conflict", "task_cancel_conflict", "txn_conflict", "event_conflict"}:
            assert _read_project(tmp_path / "retry", "p1") == storage.remote[project_path]
            assert _read_task(tmp_path / "retry", "t1") == receipt
        if window in {"unavailable", "read_error"}:
            assert retry["retryable"] and not retry["synced"]
        if window == "cancel_conflict":
            assert final[0] == {**node, "status": "cancelled", "cancellation": {"reason": "stop"}}
        elif window == "advanced":
            assert final[0] == {**node, "status": "in_progress"}
        elif window in {"new_owner", "invalid_base"}:
            assert final[0] == {**node, "assigned_to": "@newer:example.test"}
        elif window == "removed":
            assert len(final) == 1
        else:
            assert final[0] == node
    progressed = window.endswith("_conflict") or window in {"new_owner", "advanced", "removed"}
    assert final[-1] == {"task_id": "other", "status": "completed" if progressed else "planned"}


@pytest.mark.parametrize("outcome", ["cancelled", "in_progress", "assigned"])
def test_late_assignment_receipt_preserves_newer_task(server, tmp_path, monkeypatch, outcome):
    """The project write fails after the send and another writer wins the task CAS."""
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "synthetic")
    monkeypatch.setattr(server.sync, "_SYNC_TASK_RETRY_BACKOFFS", (0, 0))
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *a: {"ok": True})
    monkeypatch.setattr(server, "_send_delegate_notification",
                        lambda *a, **kw: {"sent": True, "eventId": "$late"})
    path = "shared/tasks/t1/meta.json"
    project = {"project_id": "p1", "status": "active",
               "tasks": [{"task_id": "t1", "status": "planned", "assigned_to": WORKER}]}
    storage = FakeProjectStorage({"shared/projects/p1/meta.json": project},
                                 fail_closed={"ok": False, "error": "HTTP 503"})
    _install_sync_fakes(monkeypatch, server, storage)
    latest = {"task_id": "t1", "project_id": "p1", "status": outcome,
              "assigned_to": WORKER, "history": [{"action": "keep"}]}
    if outcome == "cancelled":
        latest.update(cancel_reason="operator stop", replacement_task_id="t2")
    if outcome == "assigned":
        latest.update(assigned_to="@newer:example.test", eventId="$new", notifyTxn="new")

    def commit(task_id, meta, *args, **kwargs):
        if meta["status"] == "assigned":
            storage.remote[path] = dict(latest)
        return storage.commit_task(task_id, meta, *args, **kwargs)

    monkeypatch.setattr(server.sync, "_commit_task_meta", commit)
    result = server._taskflow(_delegate_args(tmp_path, "p1", "t1"))
    assert not result["ok"]
    assert storage.remote[path] == latest == _read_task(tmp_path, "t1")
    assert "notificationNeeded" not in result


@pytest.mark.parametrize("concurrent", [False, True])
def test_task_update_preserves_other_nodes_and_remote_plan(
    server: Any, tmp_path: Path, monkeypatch: Any, concurrent: bool
) -> None:
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "peer-progress"
    path = f"shared/projects/{project_id}/meta.json"
    local = {"project_id": project_id, "status": "active", "title": "old title", "tasks": [
        {"task_id": "own", "status": "assigned"},
        {"task_id": "peer", "status": "planned"},
    ]}
    remote = json.loads(json.dumps(local))
    remote["title"] = "current title"
    remote["tasks"].append({"task_id": "new-node", "status": "planned"})
    if not concurrent:
        remote["tasks"][1]["status"] = "completed"
    def advance_peer(meta):
        meta["tasks"][1]["status"] = "completed"
        return meta
    storage = FakeProjectStorage({path: remote}, window_mutation=advance_peer if concurrent else None)
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, local)

    assert server._update_project_task(_arguments(workspace, "noop"), project_id, "own", status="submitted")

    final = storage.remote[path]
    assert final["title"] == "current title"
    assert [(t["task_id"], t["status"]) for t in final["tasks"]] == [
        ("own", "submitted"), ("peer", "completed"), ("new-node", "planned")]
    assert storage.commit_calls == (2 if concurrent else 1)


def test_sync_project_retries_conflict_and_converges(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 10: the conditional commit returns 409 once because a second
    pause source drifts in between the worker's read and its commit; the
    bounded retry re-snapshots, re-merges and converges with every source
    preserved."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-10"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop(pause_sources=["user"]))
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        window_mutation=lambda meta: {
            **meta,
            "loop": {**meta["loop"], "pause_sources": ["audit", "user"]},
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    assert storage.commit_calls == 2
    final = storage.remote[meta_path]
    assert final["status"] == "active"
    assert final["loop"]["pause_sources"] == ["audit", "user"]


def test_sync_project_exhausted_retries_return_false(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 11: storage drifts the meta during every commit window, so the
    conditional commit conflicts on all attempts and the bounded budget
    (3 attempts) is exhausted; _sync_project returns False — an exhausted
    retry is an error, never a silent success."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-11"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    drifted = iter((["audit"], ["audit", "cron"], ["audit", "cron", "system"]))

    def _drift(meta: dict[str, Any]) -> dict[str, Any]:
        return {**meta, "loop": {**meta["loop"], "pause_sources": next(drifted)}}

    storage = FakeProjectStorage(
        {meta_path: base_meta},
        window_mutation=_drift,
        drift_always=True,
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is False
    assert storage.commit_calls == 3


def test_submit_without_pause_keeps_worker_fields(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 12: with no remote pause the commit is verified against the
    committed ETag (the empty expectation must still re-read, not
    early-return) and the worker-authored fields (assignment, loop task
    update) land in the final remote meta."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    monkeypatch.setattr(
        _taskflow_module(),
        "_task_completion_notification",
        lambda *args, **kwargs: {"sent": True, "eventId": "$pg12-completion"},
    )
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    workspace = tmp_path / "agent"
    task_id = "pg-12-inflight"
    loop_tasks = [
        {
            "task_id": task_id,
            "title": "In-flight pass",
            "assigned_to": WORKER,
            "depends_on": [],
            "status": "assigned",
        },
    ]
    base_meta = _project("pg-12", status="active", loop=_loop(tasks=loop_tasks))
    storage = FakeProjectStorage({"shared/projects/pg-12/meta.json": base_meta})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, "pg-12", base_meta)
    _write_task(
        workspace,
        task_id,
        {
            "task_id": task_id,
            "project_id": "pg-12",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
        },
    )

    submit = server._taskflow(
        _arguments(workspace, "submit_task", taskId=task_id, status="SUCCESS", summary="done")
    )

    assert submit["ok"] is True
    final = storage.remote["shared/projects/pg-12/meta.json"]
    assert final["status"] == "active"
    loop = final["loop"]
    assert "pause_sources" not in loop
    assert loop["tasks"][0]["status"] == "submitted"
    assert loop["tasks"][0]["assigned_to"] == WORKER
    assert final["title"] == "Pause gate pg-12"
    # Two commits: the create-if-absent task meta (its first write-back)
    # and the project meta.
    assert storage.commit_calls == 2
    assert storage.remote["shared/tasks/pg-12-inflight/meta.json"]["status"] == "submitted"
    # The verify step re-read the live ETag after the commit (the removed
    # early-return pin): at least the commit's If-Match read plus the
    # verify re-read, never just the commit's.
    etag_reads = [call for call in storage.calls if call.get("action") == "etag"]
    assert len(etag_reads) >= 2


def test_pause_landing_before_commit_is_kept_on_retry(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 13: the snapshot carries no pause, but the remote is paused
    between the worker's read and its commit (the 409 path) -> the bounded
    retry re-snapshots, re-merges and the committed meta keeps the
    pause that the first snapshot did not see."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-13"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        window_mutation=lambda meta: {
            **meta,
            "status": "paused",
            "loop": {**meta["loop"], "pause_sources": ["user"]},
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    assert storage.commit_calls == 2
    final = storage.remote[meta_path]
    assert final["status"] == "paused"
    assert final["loop"]["pause_sources"] == ["user"]


def test_pause_between_commit_and_verify_is_caught_by_etag_reread(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 14 (the removed early-return pin): the merged meta carries no
    pause state, but a pause lands on the remote between the commit and
    the verify re-read.  The empty expectation must not early-return
    over the re-read: the committed-ETag re-check sees the new version
    and the retry re-merges the pause, which the committed meta and the
    local copy keep.  (The pre-#1402 verify would have returned True
    after one commit with the local copy still active.)"""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-14"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        commit_mutation=lambda meta: {
            **meta,
            "status": "paused",
            "loop": {**meta["loop"], "pause_sources": ["user"]},
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    assert storage.commit_calls == 2
    final = storage.remote[meta_path]
    assert final["status"] == "paused"
    assert final["loop"]["pause_sources"] == ["user"]
    local = _read_project(workspace, project_id)
    assert local["status"] == "paused"
    assert local["loop"]["pause_sources"] == ["user"]


def test_pause_between_body_read_and_etag_is_caught_by_versioned_read(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 15 (the maintainer's #1402 P1 overlap): the remote serves the
    unpaused body first; the human pause (status=paused,
    loop.pause_sources=["user"]) lands immediately after that body read
    (new body, new ETag).  The versioned read (stat -> cat -> stat) must
    detect the version change, discard the stale read, re-read, merge
    the pause and commit the paused body under the version it read with:
    the final remote meta keeps the full pause state while the worker's
    task update lands, and a fresh pull reports paused."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    monkeypatch.setattr(
        _taskflow_module(),
        "_task_completion_notification",
        lambda *args, **kwargs: {"sent": True, "eventId": "$pg15-completion"},
    )
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "worker")
    workspace = tmp_path / "agent"
    task_id = "pg-15-inflight"
    loop_tasks = [
        {
            "task_id": task_id,
            "title": "In-flight pass",
            "assigned_to": WORKER,
            "depends_on": [],
            "status": "assigned",
        },
    ]
    base_meta = _project("pg-15", status="active", loop=_loop(tasks=loop_tasks))
    storage = FakeProjectStorage(
        {"shared/projects/pg-15/meta.json": base_meta},
        cat_mutation=lambda meta: {
            **meta,
            "status": "paused",
            "loop": {**meta["loop"], "pause_sources": ["user"]},
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, "pg-15", base_meta)
    _write_task(
        workspace,
        task_id,
        {
            "task_id": task_id,
            "project_id": "pg-15",
            "room_id": ROOM,
            "status": "assigned",
            "assigned_to": WORKER,
        },
    )

    submit = server._taskflow(
        _arguments(workspace, "submit_task", taskId=task_id, status="SUCCESS", summary="done")
    )

    assert submit["ok"] is True
    assert submit["task"]["status"] == "submitted"
    # Two commits: the create-if-absent task meta (its first write-back)
    # plus ONE project commit — the pause was merged into the first
    # project conditional commit (via the re-read), not lost to a stale
    # body committed under a fresh ETag, and not papered over by a 409
    # retry.
    assert storage.commit_calls == 2
    final = storage.remote["shared/projects/pg-15/meta.json"]
    assert final["status"] == "paused"
    loop = final["loop"]
    assert loop["pause_sources"] == ["user"]
    # The worker's update landed alongside the preserved pause state.
    assert loop["tasks"][0]["task_id"] == task_id
    assert loop["tasks"][0]["status"] == "submitted"
    # The versioned read bracketed the body with two stats, and the flip
    # forced the re-read (a single cat / a single bracket would mean the
    # pause landed after the read the commit was built from).
    etag_reads = [call for call in storage.calls if call.get("action") == "etag"]
    cat_reads = [call for call in storage.calls if call.get("action") == "cat"]
    assert len(etag_reads) >= 4
    assert len(cat_reads) >= 2
    # The directory mirror must never have written meta.json.
    dir_pushes = [
        call
        for call in storage.calls
        if call.get("action") == "push" and call.get("path") == "shared/projects/pg-15"
    ]
    assert dir_pushes
    assert all(call.get("exclude") == ["meta.json"] for call in dir_pushes)
    # A fresh pull reports the pause to the reader: the explicit source
    # plus the "project" source contributed by the legacy status (spec 6
    # rule).
    assert server.sync._pull_project(_arguments(workspace, "noop"), "pg-15") is True
    state_module = importlib.import_module("mcp.project.state")
    paused, sources = state_module._loop_pause_state(_read_project(workspace, "pg-15"))
    assert paused is True
    assert sources == ["project", "user"]


def test_versioned_read_exhausts_on_persistent_flip_no_stale_commit(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 16: the remote version flips between the bracketing stats on
    every read (a writer is in flight on every attempt) -> the first
    versioned read must discard the body and retry, the bounded read
    exhausts its attempts, and _sync_project returns False without ever
    attempting a commit — a body unbound from its version is never
    committed (no stale commit)."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-16"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    flips = 0

    def _flip(meta: dict[str, Any]) -> dict[str, Any]:
        nonlocal flips
        flips += 1
        return {**meta, "loop": {**meta["loop"], "flip": flips}}

    storage = FakeProjectStorage(
        {meta_path: base_meta},
        stat_mutation=_flip,
        drift_always=True,
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is False
    # The version really flipped on every stat (the test is not vacuous):
    # at least one full read was discarded for it.
    assert flips >= 2
    assert storage.remote[meta_path] != base_meta
    # ...yet no commit was ever attempted, and no discarded body reached
    # the local state.
    assert storage.commit_calls == 0
    assert _read_project(workspace, project_id) == base_meta


@pytest.mark.parametrize("status", [428, 503])
def test_sync_project_fails_closed_on_endpoint_rejection(
    server: Any, tmp_path: Path, monkeypatch: Any, status: int
) -> None:
    """Spec 17 (revised for U4-4): the controller rejects the conditional
    commit with a genuine WRITE failure (428 = If-Match rejected, 503 = the
    backend cannot strict-CAS) -> _sync_project fails closed; the remote
    store is untouched and the meta is never written through an
    unconditional filesync push (the tripwire would fire on a
    regression). 404/405 no longer fail closed: they mean the project meta
    WRITE endpoint is absent from the Controller (pre-#1402 or removed in
    U4-4), and that absence is exactly the configuration in which no
    Controller-side writer exists for the project meta — see
    test_sync_project_degrades_on_removed_write_endpoint."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = f"pg-15-{status}"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        fail_closed={"ok": False, "error": f"simulated controller rejection ({status})"},
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is False
    assert storage.commit_calls == 1
    # No commit landed and no unconditional push replaced it.
    assert storage.remote[meta_path] == base_meta


@pytest.mark.parametrize("status", [404, 405])
def test_sync_project_degrades_on_removed_write_endpoint(
    server: Any, tmp_path: Path, monkeypatch: Any, status: int
) -> None:
    """U4-4: the Controller answers 404/405 for PUT /api/v1/projects/{id}/meta
    (the write endpoint is absent — pre-#1402 Controllers never wrote the
    project meta, post-U4-4 Controllers moved the loop pause surface off the
    S3 meta). _commit_project_meta classifies that as registry_miss, and
    _sync_project degrades to the unconditional directory push INCLUDING
    meta.json — safe because no Controller-side writer can race it. The
    commit is attempted exactly once, and the pushed meta lands in the
    store."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = f"pg-18-{status}"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    updated = dict(base_meta)
    # A worker-owned field (progress): the merge keeps worker-owned fields
    # and the unconditional push must land it in the store. status stays
    # "active" on both sides — it is controller-owned and the remote
    # snapshot is authoritative for it.
    updated["progress"] = 0.9
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        fail_closed={
            "ok": False,
            "registry_miss": True,
            "error": f"write endpoint absent ({status})",
        },
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, updated)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True
    assert storage.commit_calls == 1
    # The degradation is a full directory push (meta.json included). The
    # conditional path's exclusion push goes out first — the registry miss
    # is only knowable after the commit attempt — so exactly one
    # UNCONDITIONAL push must carry the meta into the store.
    unconditional = [
        call
        for call in storage.calls
        if call.get("action") == "push"
        and call.get("path") == f"shared/projects/{project_id}"
        and "exclude" not in call
    ]
    assert len(unconditional) == 1
    assert storage.remote[meta_path].get("progress") == 0.9


@pytest.mark.parametrize(
    ("status", "body"),
    [
        (404, b'{"error": {"code": "not_found", "message": "task: project not found"}}\n'),
        (404, b"Not Found\n"),
        (405, b"Method Not Allowed\n"),
    ],
)
def test_commit_project_meta_classifies_absent_endpoint(
    server: Any, monkeypatch: Any, status: int, body: bytes
) -> None:
    """U4-4 classification at the HTTP boundary: ANY 404/405 — the endpoint's
    own JSON refusal or the mux default text — means the project meta WRITE
    endpoint is absent from the Controller, which is exactly the
    configuration in which no Controller-side writer exists for the project
    meta (pre-#1402: no pause feature; post-U4-4: loop state moved to the
    service DB). Both shapes must classify as registry_miss so the caller
    degrades to the safe unconditional push."""
    import urllib.error
    import urllib.request

    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test:8090")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_TOKEN", "test-token")

    def fake_urlopen(request, timeout=None):
        raise urllib.error.HTTPError(
            request.full_url, status, "simulated", {}, __import__("io").BytesIO(body)
        )

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen)
    result = server.sync._commit_project_meta("u44-probe", {"status": "active"}, "etag-x")
    assert result["ok"] is False
    assert result.get("registry_miss") is True
    assert "write endpoint is absent" in result["error"]


@pytest.mark.parametrize("status", [428, 503])
def test_commit_project_meta_keeps_fail_closed_on_write_failure(
    server: Any, monkeypatch: Any, status: int
) -> None:
    """A genuine write failure (428 = If-Match rejected, 503 = the backend
    cannot strict-CAS) keeps the fail-closed shape: no registry_miss flag,
    so the caller fails closed instead of degrading to an unconditional
    push — a clobbered meta would be worse than a reported failure."""
    import urllib.error
    import urllib.request

    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller.test:8090")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_TOKEN", "test-token")

    def fake_urlopen(request, timeout=None):
        raise urllib.error.HTTPError(
            request.full_url, status, "simulated", {}, __import__("io").BytesIO(b"failure\n")
        )

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen)
    result = server.sync._commit_project_meta("u44-probe", {"status": "active"}, "etag-x")
    assert result["ok"] is False
    assert not result.get("registry_miss")


def test_sync_project_first_push_when_remote_meta_absent(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 18: the remote meta object is absent (no ETag to match) ->
    the normal first push: there is nothing to match against, so the
    directory push INCLUDING meta.json (no conditional commit, no
    exclusion) is the commit, and _sync_project returns its result."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-16"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage()  # the remote object does not exist
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True
    # The first push is the commit: no conditional commit was attempted.
    assert storage.commit_calls == 0
    # ...and exactly one directory push went out, WITHOUT the
    # conditional path's exclusion — meta.json is part of the push.
    dir_pushes = [
        call
        for call in storage.calls
        if call.get("action") == "push" and call.get("path") == f"shared/projects/{project_id}"
    ]
    assert len(dir_pushes) == 1
    assert "exclude" not in dir_pushes[0]
    # The meta landed in the store under the first push.
    assert storage.remote[meta_path] == base_meta


def test_sync_project_fails_closed_on_etag_read_failure(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 19: the ETag probe fails with a storage error (not an absent
    object) -> still fail closed: an unmatchable commit must not degrade
    to an unconditional push, and the remote version is unknown, so the
    conditional path's directory push (the one that omits meta.json)
    must not go out either — the project is never half-written."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-17"
    meta_path = f"shared/projects/{project_id}/meta.json"
    base_meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage(
        {meta_path: base_meta},
        etag_read_error="remote stat probe failed: connection refused",
    )
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, base_meta)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is False
    assert storage.commit_calls == 0
    assert storage.remote[meta_path] == base_meta
    # No directory push at all — neither the conditional path's push
    # (excluding meta.json) nor a first-push-style push including it:
    # the remote state could not even be probed.
    dir_pushes = [
        call
        for call in storage.calls
        if call.get("action") == "push" and call.get("path") == f"shared/projects/{project_id}"
    ]
    assert dir_pushes == []


# --- Spec 20-22 (#1402 round 13): the reverse direction — a cache pulled
# before an admin resume must not write the released pause back. The
# snapshot is authoritative for the controller-owned pause keys; the local
# copy only owns the fields the worker writes. ---


def test_sync_after_admin_resume_does_not_resurrect_stale_pause(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 20 (the maintainer's P1): pull while ``pause_sources=["user"]``,
    admin ResumeLoop clears the source, then the worker syncs the unchanged
    cached project plus a progress field. The durable source set must stay
    released — the stale cache never re-adds it."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-20"
    meta_path = f"shared/projects/{project_id}/meta.json"
    # The stale local cache: pulled while the human pause was still active.
    stale_local = _project(
        project_id, status="active", loop=_loop(pause_sources=["user"], current_iteration=1)
    )
    # After ResumeLoop(source=user): the Go writer keeps the exact key, so
    # the remote carries [] rather than a missing key.
    resumed_remote = _project(project_id, status="active", loop=_loop(pause_sources=[]))
    storage = FakeProjectStorage({meta_path: resumed_remote})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, stale_local)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    assert storage.commit_calls == 1
    final = storage.remote[meta_path]
    assert final["loop"]["pause_sources"] == []
    # The worker-authored progress field still landed.
    assert final["loop"]["current_iteration"] == 1
    # The local cache is re-written from the authoritative snapshot, so the
    # next gate read in this worker no longer sees the released pause.
    assert _read_project(workspace, project_id)["loop"]["pause_sources"] == []


def test_sync_drops_stale_pause_when_remote_has_no_pause_key(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 21: the remote loop carries no ``pause_sources`` key at all (an
    older writer, or a meta cleaned outside the Go CAS). The absent
    controller-owned key means "no pause": the stale local source is
    dropped instead of being written back."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-21"
    meta_path = f"shared/projects/{project_id}/meta.json"
    stale_local = _project(
        project_id, status="active", loop=_loop(pause_sources=["user"], current_iteration=2)
    )
    remote_without_key = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage({meta_path: remote_without_key})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, stale_local)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    final = storage.remote[meta_path]
    assert "pause_sources" not in final["loop"]
    assert final["loop"]["current_iteration"] == 2
    assert "pause_sources" not in _read_project(workspace, project_id)["loop"]


def test_sync_drops_stale_pause_and_flag_when_remote_has_no_loop(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 22: the remote meta has no loop object, so both controller-owned
    keys are absent. The stale local ``pause_sources`` and
    ``paused_by_project`` are dropped while the worker-owned loop content
    (iteration, task plan) is still committed."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-22"
    meta_path = f"shared/projects/{project_id}/meta.json"
    stale_local = _project(
        project_id,
        status="active",
        loop=_loop(pause_sources=["project"], current_iteration=3),
    )
    stale_local["loop"]["paused_by_project"] = True
    remote_without_loop = _project(project_id, status="active")
    storage = FakeProjectStorage({meta_path: remote_without_loop})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, stale_local)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    final = storage.remote[meta_path]
    assert "pause_sources" not in final["loop"]
    assert "paused_by_project" not in final["loop"]
    assert final["loop"]["current_iteration"] == 3
    assert final["loop"]["tasks"][0]["task_id"] == "pg-task-01"
    local = _read_project(workspace, project_id)
    assert "pause_sources" not in local["loop"]
    assert "paused_by_project" not in local["loop"]


# --- Spec 23-25 (#1402 round 14): project-level ``status`` is controller-owned
# too (PauseProject/ResumeProject write it under the strict CAS). A stale
# cache must not restore it on a progress sync, while the deliberate MCP
# control actions keep authoring it. ---


def test_sync_after_controller_resume_does_not_restore_stale_paused_status(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 23 (the maintainer's P1): PauseProject persists ``paused``, the
    worker caches that meta, ResumeProject writes ``active``, then an
    ordinary progress sync commits the unchanged cache. The durable status
    must stay ``active`` — the status is the Controller's, not the cache's."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-23"
    meta_path = f"shared/projects/{project_id}/meta.json"
    stale_local = _project(
        project_id, status="paused", loop=_loop(pause_sources=[], current_iteration=1)
    )
    resumed_remote = _project(project_id, status="active", loop=_loop(pause_sources=[]))
    storage = FakeProjectStorage({meta_path: resumed_remote})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, stale_local)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    assert storage.commit_calls == 1
    final = storage.remote[meta_path]
    assert final["status"] == "active"
    assert final["loop"]["current_iteration"] == 1  # progress still landed
    # The local cache is rewritten from the authoritative snapshot.
    assert _read_project(workspace, project_id)["status"] == "active"


def test_sync_keeps_remote_completed_status(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 24: the rule is "the snapshot owns status", not "remote paused
    wins" — a stale local ``active`` cannot reopen a completed project."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-24"
    meta_path = f"shared/projects/{project_id}/meta.json"
    stale_local = _project(project_id, status="active", loop=_loop(current_iteration=2))
    completed_remote = _project(project_id, status="completed", loop=_loop())
    storage = FakeProjectStorage({meta_path: completed_remote})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, stale_local)

    assert server.sync._sync_project(_arguments(workspace, "noop"), project_id) is True

    final = storage.remote[meta_path]
    assert final["status"] == "completed"
    assert final["loop"]["current_iteration"] == 2
    assert _read_project(workspace, project_id)["status"] == "completed"


def test_mcp_pause_resume_control_actions_still_author_status(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Spec 25 (positive control): the deliberate MCP pause keeps writing the
    status (``authored_status="paused"``), and the MCP resume still only
    clears the local legacy status — it never releases the durable pause
    (spec 7), which the Controller's ResumeProject owns."""
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0.0, 0.0))
    workspace = tmp_path / "agent"
    project_id = "pg-25"
    meta_path = f"shared/projects/{project_id}/meta.json"
    meta = _project(project_id, status="active", loop=_loop())
    storage = FakeProjectStorage({meta_path: meta})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_project(workspace, project_id, meta)

    paused = server._projectflow(_arguments(workspace, "pause_project", projectId=project_id))
    assert paused["ok"] is True
    assert storage.remote[meta_path]["status"] == "paused"

    # resume_project clears the local legacy status but cannot release the
    # durable pause: the merge keeps the remote ``paused`` (spec 7 rule).
    resumed = server._projectflow(_arguments(workspace, "resume_project", projectId=project_id))
    assert resumed["ok"] is True
    assert storage.remote[meta_path]["status"] == "paused"


@pytest.mark.parametrize("action", ["plan_dag", "plan_loop"])
def test_project_plan_sync_failure_does_not_release_work(server, tmp_path, monkeypatch, action):
    workspace = tmp_path / "agent"
    pid = "sync-plan"
    _write_project(workspace, pid, {"project_id": pid, "status": "active", "tasks": []})
    monkeypatch.setattr(server, "_pull_project", lambda *args: True)
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: False)
    monkeypatch.setattr(server, "_sync_task", lambda *args, **kwargs: True)
    payload = dict(projectId=pid, title="bounded task")
    if action.startswith("plan_"):
        payload["tasks"] = [{"taskId": pid + "-01", "title": "execute", "assignedTo": WORKER, "dependsOn": []}]
        if action == "plan_loop":
            payload.update(goal="finish", stopCondition="accepted", iterationTemplate="execute", maxIterations=2)
    result = server._projectflow(_arguments(workspace, action, **payload))
    assert result["ok"] is False
    assert result.get("synced") is False, result
    assert result["statePersisted"] is True
    assert result["retryable"] is True
    assert "notificationNeeded" not in result
    assert "readyNodes" not in result
    assert "readyLoopNodes" not in result
    # Retrying the same request after storage recovers can proceed; no reset
    # of unrelated state or manual metadata edit is needed.
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: True)
    retry = server._projectflow(_arguments(workspace, action, **payload))
    assert retry["ok"] is True


@pytest.mark.parametrize("action", ["plan_dag", "plan_loop"])
def test_project_planning_refuses_an_unreadable_authoritative_state(server, tmp_path, monkeypatch, action):
    workspace = tmp_path / "agent"
    pid = "sync-read"
    original = {"project_id": pid, "status": "paused", "tasks": []}
    _write_project(workspace, pid, original)
    monkeypatch.setattr(server, "_pull_project", lambda *args: False)
    writes = []
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: writes.append(args) or True)
    result = server._projectflow(_arguments(workspace, action, projectId=pid, tasks=[]))
    assert result["ok"] is False
    assert result.get("retryable") is True
    assert _read_project(workspace, pid) == original
    assert writes == []


@pytest.mark.parametrize("action", ["create_project", "create_quick_project"])
def test_project_creation_sync_failure_cannot_announce_success(server, tmp_path, monkeypatch, action):
    workspace = tmp_path / "agent"
    monkeypatch.setattr(server, "_sync_project", lambda *args, **kwargs: False)
    task_sync = []
    monkeypatch.setattr(server, "_sync_task", lambda *args, **kwargs: task_sync.append(args) or True)
    payload = dict(projectId="create-sync", title="bounded task")
    if action == "create_quick_project":
        payload.update(assignedTo=WORKER, roomId=ROOM, spec="Implement the requested function.")
    result = server._projectflow(_arguments(workspace, action, **payload))
    assert result["ok"] is False
    assert result["synced"] is False
    assert result["statePersisted"] is True
    assert "notificationNeeded" not in result
    assert task_sync == []
    assert not (workspace / "shared" / "tasks" / "create-sync-01" / "meta.json").exists()


@pytest.mark.parametrize("replay", [False, True], ids=["first", "replay"])
@pytest.mark.parametrize("window", [
    "project_only", "project_conflict", "before_task_read", "task_conflict", "after_task_commit",
    "last_verification", "unrelated_conflict", "exhausted",
    "split_before_put", "split_after_put", "forbidden", "last_conflict",
    "last_project_conflict", "project_read_error", "project_verify_error",
])
def test_submit_cancellation_windows(server, tmp_path, monkeypatch, window, replay):
    """Run the same submission through both metadata commits and the public result."""
    project_path = "shared/projects/p1/meta.json"
    task_path = "shared/tasks/t1/meta.json"
    peer = {"task_id": "other", "status": "completed", "summary": "keep"}
    task = {"task_id": "t1", "project_id": "p1", "status": "in_progress",
            "assigned_to": WORKER, "room_id": ROOM}
    if replay:
        task.update(status="submitted", submission_id="existing", result_status="SUCCESS",
                    summary="done", deliverables=[], continuation={"status": "pending"})
    node = {"task_id": "t1", "status": task["status"]}
    project = {"project_id": "p1", "status": "active", "tasks": [node, peer]}
    storage = FakeProjectStorage({project_path: project, task_path: task})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_task(tmp_path, "t1", task)
    monkeypatch.setattr(server.sync, "_SYNC_TASK_RETRY_BACKOFFS", (0, 0))
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0, 0))
    notifications = []
    monkeypatch.setattr(_taskflow_module(), "_task_completion_notification",
                        lambda *args: notifications.append(args) or {"sent": True})
    cancelled = {}

    def cancel():
        current = storage.remote[task_path]
        cancelled.update(current, status="cancelled", cancel_reason="operator stop",
                         cancelled_at="2026-11-01T00:00:00Z", replacement_task_id="t2",
                         history=[*current.get("history", []), {"action": "cancel_task"}])
        if "continuation" in current:
            cancelled["continuation"] = {"status": "resolved", "resolution": "cancelled"}
        if window not in {"project_only", "split_before_put", "split_after_put"}:
            storage.remote[task_path] = dict(cancelled)
        storage.remote[project_path]["tasks"][0].update(
            status="cancelled", cancellation={"reason": "operator stop"})

    def commit_project(*args):
        if window == "last_project_conflict":
            if storage.commit_calls == 2:
                cancel()
            else:
                storage.remote[project_path]["title"] = f"edit {storage.commit_calls}"
        if window in {"project_only", "project_conflict"} and not cancelled:
            cancel()
        return storage.commit(*args)

    attempts = []
    committed = {}

    def commit_task(*args, **kwargs):
        attempts.append(args[2])
        if window == "forbidden":
            cancel()
            return {"ok": False, "error": "HTTP 403"}
        if window == "last_conflict":
            if len(attempts) == 3:
                cancel()
            return {"ok": False, "conflict": True}
        if window == "task_conflict" and len(attempts) == 1:
            cancel()
        if window == "last_verification" and len(attempts) < 3:
            return {"ok": False, "conflict": True}
        if window == "exhausted" or (window == "unrelated_conflict" and len(attempts) == 1):
            return {"ok": False, "conflict": True}
        result = storage.commit_task(*args, **kwargs)
        if window == "split_after_put" and result["ok"] and not cancelled:
            committed.update(json.loads(json.dumps(storage.remote[task_path])))
            cancel()
        if window in {"after_task_commit", "last_verification"} and result["ok"] and not cancelled:
            cancel()
        return result

    def sync_task(*args, **kwargs):
        if window in {"project_read_error", "project_verify_error"}:
            def filesync(call):
                if (call["action"] == "cat" and call["path"] == project_path
                        and (window == "project_read_error" or attempts)):
                    return {"ok": False, "error": "HTTP 503"}
                return storage(call)
            monkeypatch.setattr(server, "_filesync", filesync)
        if window in {"before_task_read", "split_before_put"}:
            cancel()
        return server.sync._sync_task(*args, **kwargs)

    monkeypatch.setattr(server.sync, "_commit_project_meta", commit_project)
    monkeypatch.setattr(server.sync, "_commit_task_meta", commit_task)
    monkeypatch.setattr(server, "_sync_task", sync_task)
    args = _arguments(tmp_path, "submit_task", taskId="t1", status="SUCCESS", summary="done")
    result = server._taskflow({**args, "role": "worker"})
    signals = [v["event_type"] for k, v in storage.remote.items() if k.startswith("shared/events/")]
    assert storage.remote[project_path]["tasks"][1] == peer
    if window == "unrelated_conflict":
        assert result["ok"] and result["synced"] and len(attempts) == 2
        assert storage.remote[task_path]["status"] == "submitted"
        assert notifications and signals == ["SIG-COMPLETE"]
        if replay:
            assert result["task"]["submission_id"] == "existing"
        return
    assert not result["ok"], result
    assert not notifications and "SIG-COMPLETE" not in signals
    assert "notificationNeeded" not in result
    if window == "project_verify_error":
        assert result["retryable"] and not result["synced"]
        assert len(attempts) == 1 and storage.remote[task_path]["status"] == "submitted"
        return
    if window == "project_read_error":
        assert result["retryable"] and not result["synced"]
        assert not attempts and storage.remote[task_path] == task
        return
    if window == "exhausted":
        assert result["retryable"] and not result["synced"]
        assert len(attempts) == 3 and storage.remote[task_path] == task
        return
    assert result["error"] == "illegal_transition" and result["from"] == "cancelled"
    assert not result.get("retryable")
    if window == "last_project_conflict":
        assert storage.commit_calls == 3 and storage.remote[project_path]["title"] == "edit 1"
    if window in {"last_project_conflict", "split_before_put", "split_after_put"}:
        assert _read_project(tmp_path, "p1") == storage.remote[project_path]
    assert signals == ["SIG-MISMATCH"]
    assert len(attempts) == {
        "task_conflict": 1, "after_task_commit": 1, "last_verification": 3,
        "forbidden": 1, "last_conflict": 3, "split_after_put": 1,
    }.get(window, 0)
    expected = task if window in {"project_only", "split_before_put"} else cancelled
    if window == "split_after_put":
        # The Worker cannot undo an already committed submission.
        assert committed["status"] == "submitted"
        expected = committed
    assert storage.remote[task_path] == expected == _read_task(tmp_path, "t1")
    assert storage.remote[project_path]["tasks"][0]["status"] == "cancelled"
    assert storage.remote[project_path]["tasks"][0]["cancellation"] == {"reason": "operator stop"}


@pytest.mark.parametrize("window", ["snapshot", "conflict", "split", "loop", "last", "unrelated", "exhausted"])
def test_accept_task_result_rechecks_cancellation(server, tmp_path, monkeypatch, window):
    """A Leader must not bind a stale acceptance to the cancellation's ETag."""
    project_path = "shared/projects/p1/meta.json"
    task_path = "shared/tasks/t1/meta.json"
    task = {"task_id": "t1", "project_id": "p1", "status": "submitted",
            "submission_id": "s1", "summary": "Done", "result_status": "SUCCESS",
            "continuation": {"status": "pending"}}
    node = {"task_id": "t1", "status": "submitted"}
    project = _project("p1", status="active")
    if window == "loop":
        project.update(plan_type="loop", loop={"tasks": [node]})
    else:
        project["tasks"] = [node]
    storage = FakeProjectStorage({project_path: project, task_path: task})
    _install_sync_fakes(monkeypatch, server, storage)
    _write_task(tmp_path, "t1", task)
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0, 0))
    decision = {"reason": "operator stop", "submission_id": "s1"}

    def intervene(current):
        if window in {"unrelated", "exhausted"} or (window == "last" and storage.commit_calls < 3):
            return dict(current, title=f"edit {storage.commit_calls}")
        # CancelTask commits the project first. Its task write can fail.
        current.get("loop", current)["tasks"] = [dict(node, status="cancelled", cancellation=decision)]
        if window != "split":
            storage.remote[task_path] = dict(task, status="cancelled", history=[{"action": "cancel_task"}],
                                             continuation={"status": "resolved", "resolution": "cancelled"})
        return current

    if window == "snapshot":
        storage.pull_mutation = intervene
    else:
        storage.window_mutation = intervene
        storage.drift_always = window in {"exhausted", "last"}
    args = _arguments(tmp_path, "accept_task_result", projectId="p1", taskId="t1",
                      submissionId="s1", resultStatus="SUCCESS", summary="Done")
    result = server._projectflow(dict(args, role="leader"))
    remote = storage.remote[project_path]
    if window == "unrelated":
        assert result["ok"] and result["accepted"] and result["synced"]
        assert remote["tasks"][0]["status"] == storage.remote[task_path]["status"] == "completed"
        assert remote["requester_report"]["pending"]
        return
    if window == "exhausted":
        assert not result["ok"] and result["retryable"]
        assert storage.commit_calls == 3 and storage.remote[task_path] == task
        return
    assert not result["ok"] and result["error"] == "task result already decided as cancelled"
    assert not result.get("accepted") and not result.get("retryable") and "dispatch" not in result
    assert storage.commit_calls == {"snapshot": 0, "last": 3}.get(window, 1)
    assert remote.get("loop", remote)["tasks"][0] == dict(node, status="cancelled", cancellation=decision)
    assert "requester_report" not in remote
    assert _read_project(tmp_path, "p1") == remote
    assert not any(key.startswith("shared/events/") for key in storage.remote)
    assert _read_task(tmp_path, "t1") == storage.remote[task_path]
    if window == "split":
        assert storage.remote[task_path] == task
    else:
        assert storage.remote[task_path]["history"] == [{"action": "cancel_task"}]


@pytest.mark.parametrize("plan", ["dag", "loop"])
@pytest.mark.parametrize("window", ["pull_mutation", "window_mutation", "commit_mutation"])
def test_accept_preserves_concurrent_sibling_cancellation(server, tmp_path, monkeypatch, plan, window):
    """A retry accepting t1 must not put cancelled t2 back in the ready list."""
    project_path = "shared/projects/p1/meta.json"
    task_path = "shared/tasks/t1/meta.json"
    task = {"task_id": "t1", "project_id": "p1", "status": "submitted",
            "submission_id": "s1", "summary": "Done", "result_status": "SUCCESS",
            "continuation": {"status": "pending"}}
    project = _project("p1", status="active", loop={} if plan == "loop" else None)
    nodes = [{"task_id": "t1", "status": "submitted"},
             {"task_id": "t2", "status": "assigned", "depends_on": ["t1"]}]
    project.get("loop", project)["tasks"] = nodes
    cancelled = dict(nodes[1], status="cancelled", cancellation={"reason": "operator stop"})

    def cancel_sibling(current):
        current.get("loop", current)["tasks"][1] = cancelled
        current["audit_seq"] = 42
        return current

    storage = FakeProjectStorage({project_path: project, task_path: task})
    setattr(storage, window, cancel_sibling)
    _install_sync_fakes(monkeypatch, server, storage)
    _write_task(tmp_path, "t1", task)
    monkeypatch.setattr(server.sync, "_SYNC_PROJECT_RETRY_BACKOFFS", (0, 0))
    args = _arguments(tmp_path, "accept_task_result", projectId="p1", taskId="t1",
                      submissionId="s1", resultStatus="SUCCESS", summary="Done")
    result = server._projectflow(dict(args, role="leader"))
    remote = storage.remote[project_path]
    assert remote.get("loop", remote)["tasks"][1] == cancelled
    assert remote["audit_seq"] == 42
    assert "requester_report" not in remote
    assert result["ok"] and result["accepted"]
    assert not result["readyNodes"] and not result["readyLoopNodes"]
    assert result["project"] == remote == _read_project(tmp_path, "p1")
    assert remote.get("loop", remote)["tasks"][0]["status"] == "completed"
