"""#E-1 (a++): the task-write cutover's client-side contract.

The task write cutover routes PUT /api/v1/tasks/{id}/meta to the
service domain: the service putTaskMeta requires an If-Match (row
version or view-CAS digest) and answers 428 BEFORE any row lookup
when it is absent — which is exactly what a create-if-absent
(If-None-Match: *) attempt looks like to it. The client answers the
428 by registering the task (POST /api/v1/tasks, idempotent by
Idempotency-Key) and re-committing as an update; the commit ETag and
the verification ETag stay in the service domain (MD5 of the service
taskView bytes — the domain the service putTaskMeta accepts as
If-Match), never the S3 object domain. The coordination plane still
reads the S3 meta.json, but on a task-write-cutover stack the client
never writes it: the worker storage policy denies agent credentials
PutObject on teams/*/shared/tasks/*/meta.json (verified against the
live d41 RustFS IAM policy during the 2026-11-26 chain failure F4),
so the originally designed client-side S3 mirror of meta.json was
removed — the S3 object stays the controller's registration
snapshot, and keeping it current is a service-side responsibility.

Covers:
1. the service 428 on a create-if-absent commit is reported as the
   service_domain signal (not the fail-closed refusal tail);
2. the service-domain 200 carries the new version in the ETag header
   (the taskView body has no etag field) and the client reads it; the
   legacy body etag still wins when present;
3. registration POST /api/v1/tasks persists the whole protocol
   document as metadata_json under the caller-chosen id (201) and
   converges idempotently on an existing row (409 -> converged);
4. the versioned read prefers the service taskView (doc = typed
   fields + residual overlay, etag = the view domain) and falls back
   to the S3 bracket read on a legacy-shape answer (legacy stack
   stays byte-identical);
5. the full E-1 roundtrip: absent everywhere -> create-if-absent PUT
   428 -> register 201 -> versioned service read -> update commit ->
   header-ETag verification -> True, with NO client-side S3 write of
   meta.json (the F4 correction);
6. the legacy stack takes none of the new branches: the commit stays
   bound to the S3 version and no client-side S3 meta.json push
   occurs;
7. a service commit whose version moves between commit and
   verification is re-read and re-committed (bounded, converging);
8. the S3-only bootstrap state (#E-1 a+++/F3): the S3 meta.json exists
   (the controller's handoff registration wrote it) but the service
   has no row: the steady-state commit gets the service's nested
   not-found 404, the client registers the task from the document it
   just read, and the retry converges (the S3 object stays the
   controller's registration snapshot — the client does not write
   it); the legacy controller's top-level-message 404 stays
   fail-closed (no registration);
9. the F4 read-path contract: _load_authoritative_task_optional
   prefers the service taskView (the plan-carrying document) over a
   divergent plan-less S3 object and refreshes the local copy from
   it; without a service row it falls back to the S3 pull
   (byte-identical pre-cutover behaviour); and _sync_main_plan
   merges node updates through the same service-domain-first
   versioned read (its S3-only predecessor could neither see the
   task_plan nor satisfy the service view-CAS).
"""

from __future__ import annotations

import hashlib
import importlib.util
import io
import json
import sys
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

import pytest

REPO_ROOT = Path(__file__).resolve().parents[3]
MCP_DIR = REPO_ROOT / "plugins" / "teamharness" / "mcp"

BASE_URL = "http://controller.invalid:8080"


def _load_server() -> Any:
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_service_domain_test",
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


def _task_meta(**overrides: Any) -> dict[str, Any]:
    meta = {
        "task_id": "t1",
        "project_id": "p1",
        "status": "in_progress",
        "assigned_to": "worker:alpha",
        "room_id": "!room:example.org",
    }
    meta.update(overrides)
    return meta


def _write_task(workspace: Path, meta: dict[str, Any], files: dict[str, str] | None = None) -> None:
    task_dir = workspace / "shared" / "tasks" / "t1"
    task_dir.mkdir(parents=True, exist_ok=True)
    (task_dir / "meta.json").write_text(json.dumps(meta), encoding="utf-8")
    for name, content in (files or {}).items():
        (task_dir / name).write_text(content, encoding="utf-8")


def _arguments(workspace: Path) -> dict[str, Any]:
    return {"workspaceDir": str(workspace), "action": "taskflow", "payload": {"taskId": "t1"}}


class FakeS3:
    """The filesync surface _sync_task uses, against an in-memory remote
    (stat/cat/etag/pull/push; the local tree is the real one under the
    workspace so the mirror writes are observable)."""

    META_PATH = "shared/tasks/t1/meta.json"

    def __init__(self) -> None:
        self.remote: dict[str, bytes] = {}
        self.versions: dict[str, int] = {}
        self.calls: list[tuple[str, str]] = []
        self.read_error: str | None = None

    def put(self, path: str, payload: dict[str, Any]) -> str:
        self.remote[path] = json.dumps(payload).encode("utf-8")
        self.versions[path] = self.versions.get(path, 0) + 1
        return self.etag_of(path)

    def etag_of(self, path: str) -> str:
        return f"v{self.versions.get(path, 0)}"

    def body(self, path: str) -> dict[str, Any]:
        return json.loads(self.remote[path].decode("utf-8"))

    def __call__(self, arguments: dict[str, Any]) -> dict[str, Any]:
        action = str(arguments.get("action") or "")
        path = str(arguments.get("path") or "")
        self.calls.append((action, path))
        if action == "etag":
            if self.read_error is not None:
                return {"ok": False, "error": self.read_error}
            if path not in self.remote:
                return {"ok": False, "error": "object does not exist"}
            return {"ok": True, "etag": self.etag_of(path)}
        if action == "cat":
            if path not in self.remote:
                return {"ok": False, "error": "object does not exist"}
            return {"ok": True, "content": self.remote[path].decode("utf-8")}
        if action == "stat":
            return {"ok": path in self.remote}
        if action == "pull":
            # Directory pull (filesync mirror of the prefix into the
            # local workspace tree) — the semantics _pull_task relies
            # on; absent prefixes report the absence phrasing the
            # _remote_task_absent probe matches.
            matched = {
                key: data
                for key, data in self.remote.items()
                if key == path or key.startswith(path + "/")
            }
            if not matched:
                return {"ok": False, "error": "object does not exist"}
            workspace = Path(str(arguments["workspaceDir"]))
            for key, data in matched.items():
                # The local mirror lands at workspace/<remote key>
                # (filesync local = workspace + path), symmetric with
                # the push branch above.
                target = workspace / key
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(data)
            return {"ok": True}
        if action == "push":
            workspace = Path(str(arguments["workspaceDir"]))
            exclude = set(arguments.get("exclude") or [])
            local = workspace / path
            if local.is_file():
                self.remote[path] = local.read_bytes()
                self.versions[path] = self.versions.get(path, 0) + 1
                return {"ok": True}
            if not local.is_dir():
                return {"ok": True}
            for candidate in sorted(local.rglob("*")):
                if not candidate.is_file():
                    continue
                if candidate.name in exclude:
                    continue
                key = f"{path}/{candidate.relative_to(local).as_posix()}"
                self.remote[key] = candidate.read_bytes()
                self.versions[key] = self.versions.get(key, 0) + 1
            return {"ok": True}
        return {"ok": False, "error": f"unsupported action {action}"}

    def pushed_meta(self) -> list[str]:
        return [p for action, p in self.calls if action == "push" and p.endswith("/meta.json")]


class _HttpResponse:
    def __init__(self, status: int, body: bytes, headers: dict[str, str]) -> None:
        self.status = status
        self._body = body
        self.headers = headers

    def read(self) -> bytes:
        return self._body

    def __enter__(self) -> Any:
        return self

    def __exit__(self, *args: Any) -> bool:
        return False


class FakeCutoverController:
    """The Controller meta endpoint as seen through the gateway.

    service_mode=True models the cutover stack (ROUTES_CUTOVER=1): the
    PUT goes to the service putTaskMeta (428 before any row lookup,
    row-version CAS or view-CAS digest, 200 = taskView body + ETag
    header) and the POST goes to the service createTask (caller-chosen
    id, metadata_json residual, Idempotency-Key replay).
    service_mode=False models the legacy controller: the PUT is the
    local PutTaskMeta (create-if-absent answered directly, 200 body =
    {"etag": version}) and the GET reads S3 directly.

    The view ETag is the MD5 of the response bytes — the same domain
    the service putTaskMeta accepts as If-Match. The S3 etag is a
    version string ("vN") that can never equal it: comparing the two
    domains is exactly the E-1 trap this contract exists to close.
    """

    def __init__(self, s3: FakeS3, service_mode: bool = True) -> None:
        self.s3 = s3
        self.service_mode = service_mode
        self.row: dict[str, Any] | None = None
        self.version = 0
        # A peer write (e.g. the Controller's CancelTask) applied after
        # TH's first successful commit: moves the version between the
        # commit and the verification read.
        self.peer_after_first_commit: dict[str, Any] | None = None
        self.peer_applied = False

    def _task_id_from(self, url: str) -> str:
        return url.split("/tasks/")[1].split("/")[0]

    def _s3_path(self, task_id: str) -> str:
        return f"shared/tasks/{task_id}/meta.json"

    def view_payload(self) -> dict[str, Any]:
        # The taskView: the typed view fields plus the residual document
        # under metadata_json (the document the client sent verbatim at
        # registration).
        doc = dict(self.row)
        return {"metadata_json": doc, **doc}

    def view_bytes(self) -> bytes:
        return json.dumps(self.view_payload(), ensure_ascii=False).encode("utf-8")

    def view_etag(self) -> str:
        # contentETag(svc) = MD5 of the response bytes.
        return hashlib.md5(self.view_bytes()).hexdigest()

    def get_meta(self, url: str) -> tuple[int, bytes, dict[str, str]]:
        task_id = self._task_id_from(url)
        path = self._s3_path(task_id)
        if self.service_mode and self.row is not None:
            return 200, self.view_bytes(), {"ETag": self.view_etag()}
        # Legacy answer, or the service domain with no row yet: the
        # controller's own resolver stats the S3 object.
        if path in self.s3.remote:
            return 200, self.s3.remote[path], {"ETag": self.s3.etag_of(path)}
        return (
            404,
            json.dumps({"message": "task not found"}).encode("utf-8"),
            {},
        )

    def put_meta(self, url: str, headers: dict[str, str], body: bytes) -> tuple[int, bytes, dict[str, str]]:
        task_id = self._task_id_from(url)
        path = self._s3_path(task_id)
        if self.service_mode:
            # The service putTaskMeta requires If-Match BEFORE any row
            # lookup: a create-if-absent (If-None-Match: *) attempt is a
            # 428 even when the row is absent (the F1 root cause).
            if_match = _hdr(headers, "If-Match")
            if not if_match:
                return 428, b'{"error": "If-Match required"}', {}
            if self.row is None:
                # The service putTaskMeta view-CAS path looks the row
                # up before the CAS and answers the nested not-found
                # envelope (verified against the live service answer).
                return (
                    404,
                    json.dumps({
                        "error": {
                            "code": "not_found",
                            "message": f'task: get "{task_id}": task: not found',
                        }
                    }).encode("utf-8"),
                    {},
                )
            # Row-version CAS or view-CAS digest; anything else conflicts.
            if if_match not in (str(self.version), self.view_etag()):
                return 409, b'{"code": "conflict"}', {}
            self.row = dict(json.loads(body.decode("utf-8")))
            self.version += 1
            # The commit answer is computed from the state the commit
            # landed on — before any peer write that follows it (a
            # peer commit between the answer and the verification read
            # is exactly what moves the live ETag).
            resp = self.view_bytes()
            resp_etag = self.view_etag()
            if self.peer_after_first_commit is not None and not self.peer_applied:
                self.peer_applied = True
                self.row = dict(self.peer_after_first_commit)
                self.version += 1
            return 200, resp, {"ETag": resp_etag}
        # Legacy controller PutTaskMeta: create-if-absent answered
        # directly, etag in the body.
        if_match = _hdr(headers, "If-Match")
        if_none_match = _hdr(headers, "If-None-Match")
        if if_none_match:
            if path in self.s3.remote:
                return 409, b'{"code": "conflict"}', {}
            self.s3.remote[path] = body
            self.s3.versions[path] = self.s3.versions.get(path, 0) + 1
            return 200, json.dumps({"etag": self.s3.etag_of(path)}).encode("utf-8"), {}
        if if_match:
            current = self.s3.versions.get(path)
            if current is None or if_match != f"v{current}":
                return 409, b'{"code": "conflict"}', {}
            self.s3.remote[path] = body
            self.s3.versions[path] = current + 1
            return 200, json.dumps({"etag": f"v{current + 1}"}).encode("utf-8"), {}
        return 428, b'{"error": "If-Match or If-None-Match required"}', {}

    def post_task(self, url: str, headers: dict[str, str], body: bytes) -> tuple[int, bytes, dict[str, str]]:
        payload = json.loads(body.decode("utf-8"))
        if self.row is None:
            self.row = dict(payload.get("metadata_json") or payload)
            self.version = 1
            return 201, b"", {}
        # Idempotent replay: same Idempotency-Key + same payload -> the
        # original 201; same key, different payload -> 409.
        if json.dumps(payload.get("metadata_json"), sort_keys=True) == json.dumps(
            self.row, sort_keys=True
        ):
            return 201, b"", {}
        return 409, b'{"code": "idempotency_conflict"}', {}


def _hdr(headers: dict[str, str], name: str) -> str | None:
    # urllib capitalizes header names ("If-Match" -> "If-match");
    # HTTP header names are case-insensitive on the wire.
    for key, value in headers.items():
        if key.lower() == name.lower():
            return value
    return None


def _install_controller(monkeypatch: Any, server: Any, controller: FakeCutoverController) -> None:
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", BASE_URL)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN", raising=False)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)

    def fake_urlopen(request: Any, timeout: float | None = None) -> Any:
        url = request.full_url
        method = request.get_method()
        if method == "GET" and url.endswith("/meta"):
            status, body, headers = controller.get_meta(url)
            if status >= 400:
                raise urllib.error.HTTPError(url, status, "error", {}, io.BytesIO(body))
            return _HttpResponse(status, body, headers)
        if method == "PUT" and url.endswith("/meta"):
            status, body, headers = controller.put_meta(url, dict(request.headers), request.data or b"")
            if status >= 400:
                raise urllib.error.HTTPError(url, status, "error", {}, io.BytesIO(body))
            return _HttpResponse(status, body, headers)
        if method == "POST" and url.endswith("/api/v1/tasks"):
            status, body, headers = controller.post_task(url, dict(request.headers), request.data or b"")
            if status >= 400:
                raise urllib.error.HTTPError(url, status, "error", {}, io.BytesIO(body))
            return _HttpResponse(status, body, headers)
        raise AssertionError(f"unexpected request {method} {url}")

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen)


def test_commit_task_meta_reports_the_service_428(server: Any, monkeypatch: Any) -> None:
    """A create-if-absent PUT against the service domain answers 428
    before any row lookup; the client reports it as the service_domain
    signal (the register-then-retry path), not as the fail-closed
    refusal."""
    controller = FakeCutoverController(FakeS3())
    _install_controller(monkeypatch, server, controller)

    result = server.sync._commit_task_meta("t1", _task_meta(), None, team="", if_none_match=True)

    assert result.get("ok") is False, result
    assert result.get("service_domain") is True, result
    assert "428" in result["error"], result
    assert "endpoint_missing" not in result, result


def test_commit_task_meta_reads_the_etag_from_the_response_header(server: Any, monkeypatch: Any) -> None:
    """The service-domain 200 carries the new version in the ETag
    header (the taskView body has no etag field): the client reads it."""
    controller = FakeCutoverController(FakeS3(), service_mode=True)
    controller.row = _task_meta()
    controller.version = 1
    _install_controller(monkeypatch, server, controller)

    result = server.sync._commit_task_meta("t1", _task_meta(), controller.view_etag(), team="")

    assert result.get("ok") is True, result
    # The commit landed (the version moved): the returned etag is the
    # NEW view etag from the response header, not the one sent.
    assert result["etag"] == controller.view_etag(), result


def test_commit_task_meta_body_etag_wins_over_the_header(server: Any, monkeypatch: Any) -> None:
    """Legacy controller answer (etag in the body) + a header as well:
    the body value wins, byte-identical to the pre-cutover client."""
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", BASE_URL)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN", raising=False)
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)

    def fake_urlopen(request: Any, timeout: float | None = None) -> Any:
        return _HttpResponse(200, b'{"etag": "v9"}', {"ETag": "d41serviceviewetag"})

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen)
    result = server.sync._commit_task_meta("t1", _task_meta(), "v1", team="")
    assert result == {"ok": True, "etag": "v9"}, result


def test_register_task_on_controller_creates_the_row(server: Any, monkeypatch: Any) -> None:
    """POST /api/v1/tasks with the caller-chosen id persists the whole
    protocol document as metadata_json (201)."""
    controller = FakeCutoverController(FakeS3())
    _install_controller(monkeypatch, server, controller)
    doc = _task_meta()

    result = server.sync._register_task_on_controller("t1", doc, "d41-team")

    assert result.get("ok") is True, result
    assert controller.row == doc
    assert controller.version == 1


def test_register_task_on_controller_converges_on_the_existing_row(
    server: Any, monkeypatch: Any
) -> None:
    """An id already registered with a different payload answers 409:
    the caller converges (ok + converged) — the next attempt re-reads
    the authoritative version and commits as an update."""
    controller = FakeCutoverController(FakeS3())
    controller.row = _task_meta(description="earlier registration")
    controller.version = 5
    _install_controller(monkeypatch, server, controller)

    result = server.sync._register_task_on_controller(
        "t1", _task_meta(description="mine"), "d41-team"
    )

    assert result == {"ok": True, "converged": True}, result


def test_task_meta_versioned_read_prefers_the_service_domain(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """A service row answers in the taskView shape: the read returns
    the reconstructed document (typed fields + residual overlay) with
    the view-domain ETag — the S3 object (even at a divergent version)
    is never the authority."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=True)
    controller.row = _task_meta(status="in_progress", assigned_to="worker:alpha")
    controller.version = 2
    # The S3 object carries a divergent record: it must lose.
    s3.put(FakeS3.META_PATH, _task_meta(status="cancelled"))
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    doc, etag, error, is_service = server.sync._task_meta_versioned_read(
        _arguments(tmp_path), "t1", "", FakeS3.META_PATH
    )

    assert is_service is True
    assert error is None
    assert doc["status"] == "in_progress"
    assert etag == controller.view_etag()


def test_task_meta_versioned_read_falls_back_to_the_s3_read(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """No service row (a legacy stack, or a task the service does not
    know): the legacy-shape controller answer is ignored and the S3
    bracket read decides — byte-identical to the pre-cutover read."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=False)
    etag = s3.put(FakeS3.META_PATH, _task_meta())
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    doc, got_etag, error, is_service = server.sync._task_meta_versioned_read(
        _arguments(tmp_path), "t1", "", FakeS3.META_PATH
    )

    assert is_service is False
    assert error is None
    assert doc["status"] == "in_progress"
    assert got_etag == etag


def test_sync_task_e1_register_then_commit_roundtrip(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """Absent everywhere: the create-if-absent PUT gets the service
    428, the client registers the task (201), re-reads the service
    row, commits as an update bound to the view ETag, and verifies
    against the same domain — True. No client-side S3 write of
    meta.json occurs (F4): on a task-write-cutover stack the worker
    storage policy denies agent credentials PutObject on the meta.json
    objects, so the S3 object stays whatever the controller registered.
    """
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=True)
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    seen: list[dict[str, Any]] = []
    real_commit = server.sync._commit_task_meta

    def spy_commit(task_id: str, meta: dict[str, Any], etag: str | None,
                   team: str = "", if_none_match: bool = False) -> dict[str, Any]:
        seen.append({"etag": etag, "if_none_match": if_none_match, "meta": dict(meta)})
        return real_commit(task_id, meta, etag, team=team, if_none_match=if_none_match)

    monkeypatch.setattr(server.sync, "_commit_task_meta", spy_commit)
    _write_task(tmp_path, _task_meta(), {"result.md": "done"})

    assert server._sync_task(_arguments(tmp_path), "t1") is True

    # Commit sequence: create-if-absent (the 428 that triggered the
    # registration) then the update commit bound to the service view
    # ETag the versioned read observed after registration.
    assert len(seen) == 2, seen
    assert seen[0]["if_none_match"] is True and seen[0]["etag"] is None
    assert seen[1]["if_none_match"] is False
    # The service row is the write authority: the committed document
    # landed there.
    assert controller.row is not None
    assert controller.row["status"] == "in_progress"
    assert controller.row["task_id"] == "t1"
    # F4: the client never writes the S3 meta.json object — the worker
    # storage policy denies agent credentials PutObject on it (the
    # original F2 mirror was removed for exactly this reason); the
    # derived-file push excludes meta.json by construction, so nothing
    # pushed it either.
    assert s3.pushed_meta() == [], s3.calls
    assert FakeS3.META_PATH not in s3.remote
    # The derived file still reached storage.
    assert "shared/tasks/t1/result.md" in s3.remote


def test_sync_task_legacy_stack_takes_none_of_the_new_branches(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """No service row, legacy controller: the commit stays bound to the
    S3 version (body etag), nothing is registered, and no client-side
    S3 meta.json push occurs — the pre-cutover behaviour, byte for
    byte."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=False)
    etag = s3.put(FakeS3.META_PATH, _task_meta())
    _write_task(tmp_path, _task_meta(), {"result.md": "done"})
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    seen: list[dict[str, Any]] = []
    real_commit = server.sync._commit_task_meta

    def spy_commit(task_id: str, meta: dict[str, Any], etag: str | None,
                   team: str = "", if_none_match: bool = False) -> dict[str, Any]:
        seen.append({"etag": etag, "if_none_match": if_none_match})
        return real_commit(task_id, meta, etag, team=team, if_none_match=if_none_match)

    monkeypatch.setattr(server.sync, "_commit_task_meta", spy_commit)

    assert server._sync_task(_arguments(tmp_path), "t1") is True

    assert len(seen) == 1
    assert seen[0]["etag"] == etag            # bound to the S3 version
    assert controller.row is None             # nothing registered
    assert s3.pushed_meta() == []             # no client-side meta.json write
    final = s3.body(FakeS3.META_PATH)
    assert final["status"] == "in_progress"


def test_sync_task_service_verification_mismatch_converges(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """A peer commit (the Controller's CancelTask) lands between TH's
    service commit and its verification read: the verification fails
    (the live view ETag moved), the retry re-reads the peer's version,
    merges the cancellation, re-commits and converges — the cancelled
    state must survive the sync."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=True)
    controller.row = _task_meta()
    controller.version = 1
    controller.peer_after_first_commit = _task_meta(
        status="cancelled",
        cancel_reason="operator stop",
        cancelled_at="2026-11-01T00:00:00Z",
        continuation={"status": "resolved", "resolution": "cancelled"},
    )
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)
    _write_task(tmp_path, _task_meta(), {"result.md": "done"})

    assert server._sync_task(_arguments(tmp_path), "t1") is True

    # The cancellation survived the sync, verbatim, in the service row
    # (the write authority). The S3 meta.json object stays untouched by
    # the client (F4): on a task-write-cutover stack agent credentials
    # are policy-denied from writing it, so it is whatever the
    # controller registered — here, nothing at all.
    assert controller.row["status"] == "cancelled"
    assert controller.row["cancel_reason"] == "operator stop"
    assert s3.pushed_meta() == [], s3.calls
    assert FakeS3.META_PATH not in s3.remote


def test_commit_task_meta_reports_the_service_not_found_404(
    server: Any, monkeypatch: Any
) -> None:
    """The S3-only bootstrap state (#E-1 a+++/F3): a steady-state
    commit's If-Match reaches the service putTaskMeta's view-CAS path,
    which looks the row up before the CAS and answers the nested
    not-found 404 when no service row exists. The client reports the
    same "no row yet" signal as the 428 create-if-absent answer (the
    service_domain marker plus the not_found tag), so the caller can
    bootstrap the row from the document it just read."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=True)
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    result = server.sync._commit_task_meta("t1", _task_meta(), "d" * 32)

    assert result["ok"] is False
    assert result.get("service_domain") is True
    assert result.get("not_found") is True
    assert "not found" in result["error"]


def test_sync_task_s3_only_bootstrap_registers_then_commits(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """The S3-only bootstrap state (#E-1 a+++/F3), end to end: the S3
    meta.json exists (the controller's handoff registration wrote it,
    legacy shape, "vN" etag) but the service has no row. The
    steady-state commit gets the service's nested not-found 404; the
    client registers the task from the document it just read (POST
    /api/v1/tasks, Idempotency-Key = the task id) and the retry commits
    against the service view ETag, verifies in the same domain — True.
    The S3 object stays the controller's registration snapshot (F4):
    the client never writes meta.json there."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=True)
    etag = s3.put(FakeS3.META_PATH, _task_meta(status="planned"))
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    seen: list[dict[str, Any]] = []
    real_commit = server.sync._commit_task_meta

    def spy_commit(task_id: str, meta: dict[str, Any], etag2: str | None,
                   team: str = "", if_none_match: bool = False) -> dict[str, Any]:
        seen.append({"etag": etag2, "if_none_match": if_none_match})
        return real_commit(task_id, meta, etag2, team=team, if_none_match=if_none_match)

    monkeypatch.setattr(server.sync, "_commit_task_meta", spy_commit)
    _write_task(tmp_path, _task_meta(), {"result.md": "done"})

    assert server._sync_task(_arguments(tmp_path), "t1") is True

    # Commit sequence: the steady-state PUT bound to the S3 version
    # (the not-found 404 that triggered the bootstrap) then the update
    # commit bound to the service view ETag read after registration.
    assert len(seen) == 2, seen
    assert seen[0]["etag"] == etag and seen[0]["if_none_match"] is False
    assert seen[1]["if_none_match"] is False
    # The bootstrap registered the service row from the document TH
    # read (metadata_json = the merged document), and the converged
    # commit landed on that row.
    assert controller.row is not None
    assert controller.row["task_id"] == "t1"
    assert controller.row["status"] == "in_progress"
    # F4: the S3 object stays the controller's registration snapshot
    # (status "planned") — the client never writes meta.json there,
    # so the coordination-plane object is untouched by this bootstrap.
    assert s3.pushed_meta() == [], s3.calls
    assert s3.body(FakeS3.META_PATH)["status"] == "planned"


def test_commit_task_meta_legacy_not_found_stays_fail_closed(
    server: Any, monkeypatch: Any
) -> None:
    """The legacy controller's own 404 refusals carry a top-level
    "message" (not the service's nested error envelope): a
    steady-state commit answered that way is a genuinely-unknown-task
    refusal — fail closed, no service_domain signal, no
    registration. A plain-text 404 (the old mux default) still
    signals endpoint_missing / controller_upgrade_required."""
    s3 = FakeS3()
    controller = FakeCutoverController(s3, service_mode=False)
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    legacy_404 = json.dumps({"message": "task not found"}).encode("utf-8")

    def fake_urlopen_legacy(request: Any, timeout: float | None = None) -> Any:
        if request.get_method() == "PUT":
            raise urllib.error.HTTPError(
                request.full_url, 404, "error", {}, io.BytesIO(legacy_404)
            )
        raise AssertionError(f"unexpected request {request.get_method()}")

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen_legacy)

    result = server.sync._commit_task_meta("t1", _task_meta(), "v1")

    assert result["ok"] is False
    assert "service_domain" not in result
    assert "not_found" not in result
    assert "endpoint_missing" not in result
    assert "rejected the conditional task meta commit (404)" in result["error"]

    plain_404 = b"404 page not found"

    def fake_urlopen_plain(request: Any, timeout: float | None = None) -> Any:
        if request.get_method() == "PUT":
            raise urllib.error.HTTPError(
                request.full_url, 404, "error", {}, io.BytesIO(plain_404)
            )
        raise AssertionError(f"unexpected request {request.get_method()}")

    monkeypatch.setattr(urllib.request, "urlopen", fake_urlopen_plain)

    result2 = server.sync._commit_task_meta("t1", _task_meta(), "v1")

    assert result2["ok"] is False
    assert result2.get("endpoint_missing") is True
    assert result2.get("code") == "controller_upgrade_required"


def test_load_authoritative_task_prefers_the_service_task_view(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """F4 (2026-11-26 d41 chain failure): on a task-write-cutover stack
    the S3 meta.json is the controller's plan-less registration snapshot
    (agent credentials are storage-policy-denied from writing it), while
    the service row carries the full protocol document. The authoritative
    read must take the service taskView — not the S3 object — and refresh
    the local copy from it, so dispatch-side reads find the task_plan.
    """
    planless_registration = _task_meta(
        task_id="t1",
        status="planned",
        task_kind="main",
        tasks=[],
    )
    plan_document = _task_meta(
        task_id="t1",
        status="planned",
        task_kind="main",
        tasks=[
            {
                "task_id": "t1-write-ok",
                "status": "planned",
                "assigned_to": "worker:beta",
                "parent_task_id": "t1",
            }
        ],
    )
    s3 = FakeS3()
    s3.put(FakeS3.META_PATH, planless_registration)
    controller = FakeCutoverController(s3, service_mode=True)
    controller.row = plan_document
    controller.version = 2
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    doc = server.sync._load_authoritative_task_optional(
        _arguments(tmp_path), "t1"
    )

    assert doc is not None
    assert doc["task_id"] == "t1"
    assert doc["status"] == "planned"
    # The plan-carrying document won over the plan-less S3 snapshot.
    assert doc["tasks"][0]["task_id"] == "t1-write-ok"
    # The local copy was refreshed from the service document ...
    local = json.loads(
        (tmp_path / "shared" / "tasks" / "t1" / "meta.json").read_text("utf-8")
    )
    assert local["tasks"][0]["task_id"] == "t1-write-ok"
    # ... and no S3 pull happened at all (the fallback path was not
    # taken).
    assert not any(action == "pull" for action, _p in s3.calls), s3.calls


def test_load_authoritative_task_falls_back_to_s3_without_a_service_row(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """F4 legacy-compatibility guarantee: without a service row the
    Controller answers from its S3 resolver in legacy shape (no
    metadata_json), the task_view signal stays off, and the read falls
    back to the S3 pull — byte-identical pre-cutover behaviour."""
    s3 = FakeS3()
    s3.put(FakeS3.META_PATH, _task_meta(task_id="t1", status="in_progress"))
    controller = FakeCutoverController(s3, service_mode=True)
    # No service row: the GET is answered from the S3 object (legacy
    # shape, no metadata_json) -> task_view=False -> S3 fallback.
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    doc = server.sync._load_authoritative_task_optional(
        _arguments(tmp_path), "t1"
    )

    assert doc is not None
    assert doc["task_id"] == "t1"
    assert doc["status"] == "in_progress"
    # The S3 pull ran (only the fallback path supplies the document).
    assert any(action == "pull" for action, _p in s3.calls), s3.calls


def test_sync_main_plan_reads_the_service_domain(
    server: Any, tmp_path: Path, monkeypatch: Any
) -> None:
    """F4: _sync_main_plan's read is service-domain-first. Its S3-only
    predecessor could neither see the task_plan (the S3 object is the
    plan-less registration snapshot -> missing node -> False) nor satisfy
    the service putTaskMeta's view-CAS with an S3-domain ETag (a
    permanent 409 loop). The versioned read takes the service taskView
    (plan present, view-domain ETag) and the node-update commit lands on
    the service row."""
    plan_document = _task_meta(
        task_id="t1",
        status="assigned",
        task_kind="main",
        tasks=[
            {
                "task_id": "t1-write-ok",
                "status": "planned",
                "assigned_to": "worker:beta",
                "parent_task_id": "t1",
            }
        ],
    )
    s3 = FakeS3()
    s3.put(FakeS3.META_PATH, _task_meta(task_id="t1", status="planned", tasks=[]))
    controller = FakeCutoverController(s3, service_mode=True)
    controller.row = plan_document
    controller.version = 2
    _install_controller(monkeypatch, server, controller)
    monkeypatch.setattr(server, "_filesync", s3)

    from mcp.lifecycle import plans as th_plans

    ok = th_plans._sync_main_plan(
        _arguments(tmp_path),
        "t1",
        task_update=("t1-write-ok", {"status": "assigned", "assigned_to": "worker:beta"}),
    )

    assert ok is True
    # The node update landed on the service row (the write authority),
    # through the view-CAS the versioned read supplied.
    node = next(n for n in controller.row["tasks"] if n["task_id"] == "t1-write-ok")
    assert node["status"] == "assigned"
    # The S3 object stays the controller's registration snapshot.
    assert s3.body(FakeS3.META_PATH)["tasks"] == []

