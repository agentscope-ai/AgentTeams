"""Task artifact storage-ref registration (T4a).

When the kernel TaskForge adapter is on, a successful publish of a file
under ``shared/tasks/<task_id>/`` must also register the artifact's
storage identity (object key, sha256, size, provider, bucket) with
``POST /api/v1/tasks/<id>/artifacts`` so the task service's
``task_artifacts`` table carries the storage reference. Registration is
best-effort (sync/publish defensive line): a failed register must not
fail the publish, and a 409 (already registered) counts as success.
"""
from __future__ import annotations

import hashlib
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import sys
import urllib.parse
from typing import Any

import pytest

MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402
from artifact import publish as publish_mod  # noqa: E402

ROOM = "!task:example.test"
TASK_ID = "t4a-task-01"
PROJECT_ID = "t4a-project-01"


class _MatrixState:
    def __init__(self) -> None:
        self.events: list[dict[str, Any]] = []
        self.seen_txns: dict[str, str] = {}


def _make_matrix_server(monkeypatch: pytest.MonkeyPatch, workspace: Path, state: _MatrixState) -> ThreadingHTTPServer:
    """Minimal fake homeserver: stable media URIs plus txn dedup on /send."""

    class _Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args: Any) -> None:
            pass

        def _reply(self, code: int, payload: dict[str, Any]) -> None:
            data = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length)
            parsed = urllib.parse.urlparse(self.path)
            if parsed.path != "/_matrix/media/v3/upload":
                self._reply(404, {})
                return
            query = urllib.parse.parse_qs(parsed.query)
            filename = query.get("filename", ["artifact"])[0]
            digest = hashlib.sha256(
                f"{filename}:{body.decode('utf-8', 'replace')}".encode("utf-8")
            ).hexdigest()[:16]
            self._reply(200, {"content_uri": f"mxc://example.test/{digest}"})

        def do_PUT(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length)
            txn = urllib.parse.unquote(self.path.rsplit("/", 1)[-1])
            if txn in state.seen_txns:
                self._reply(200, {"event_id": state.seen_txns[txn]})
                return
            event_id = f"$evt-{len(state.events) + 1}"
            state.seen_txns[txn] = event_id
            state.events.append({"txn": txn, "content": json.loads(body.decode("utf-8") or "{}")})
            self._reply(200, {"event_id": event_id})

    httpd = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", f"http://127.0.0.1:{httpd.server_address[1]}")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    monkeypatch.setenv("TEAMHARNESS_MATRIX_CONTEXT_FILE", str(workspace / "no-matrix-context.json"))
    return httpd


class _TaskForgeState:
    """Fake controller gateway: records every artifact registration."""

    def __init__(self) -> None:
        self.register_calls: list[dict[str, Any]] = []
        self.status = 201
        self.response: dict[str, Any] = {"artifact_id": "art-t4a-0001"}


def _make_taskforge_server(state: _TaskForgeState) -> ThreadingHTTPServer:
    class _Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args: Any) -> None:
            pass

        def _reply(self, code: int, payload: dict[str, Any]) -> None:
            data = json.dumps(payload).encode("utf-8")
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length") or 0)
            body = self.rfile.read(length)
            parts = [p for p in urllib.parse.urlparse(self.path).path.split("/") if p]
            if (
                len(parts) == 5
                and parts[0] == "api"
                and parts[1] == "v1"
                and parts[2] == "tasks"
                and parts[4] == "artifacts"
            ):
                state.register_calls.append({
                    "task_id": parts[3],
                    "payload": json.loads(body.decode("utf-8") or "{}"),
                    "idempotency_key": self.headers.get("Idempotency-Key", ""),
                    "authorization": self.headers.get("Authorization", ""),
                })
                self._reply(state.status, state.response)
                return
            self._reply(404, {"error": {"code": "not_found"}})

    httpd = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    return httpd


@pytest.fixture()
def matrix(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    state = _MatrixState()
    httpd = _make_matrix_server(monkeypatch, tmp_path, state)
    (tmp_path / "reports").mkdir(parents=True, exist_ok=True)
    (tmp_path / "reports" / "summary.md").write_text("The result is ready.\n", encoding="utf-8")
    yield state
    httpd.shutdown()


@pytest.fixture()
def taskforge(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    state = _TaskForgeState()
    httpd = _make_taskforge_server(state)
    # The kernel adapter's env contract (kernel_adapter.py): flag,
    # controller URL and token must all be present for it to be on.
    monkeypatch.setenv("AGENTTEAMS_KERNEL_TASKFORGE", "1")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", f"http://127.0.0.1:{httpd.server_address[1]}")
    monkeypatch.setenv("AGENTTEAMS_AUTH_TOKEN", "tf-token")
    monkeypatch.delenv("AGENTTEAMS_AUTH_TOKEN_FILE", raising=False)
    # Keep the object key in its default shape (shared/tasks/...): no
    # storage root, no custom shared prefix, no runtime storage section.
    monkeypatch.delenv("AGENTTEAMS_STORAGE_PREFIX", raising=False)
    monkeypatch.delenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", raising=False)
    # Deterministic runtime config: an empty team roster so mention
    # resolution never resolves a leader (plain-text summaries).
    config = tmp_path / "runtime-config.json"
    config.write_text(json.dumps({"team": {"members": []}}), encoding="utf-8")
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    yield state
    httpd.shutdown()


def _task_files(tmp_path: Path) -> dict[str, bytes]:
    task_dir = tmp_path / "shared" / "tasks" / TASK_ID
    task_dir.mkdir(parents=True, exist_ok=True)
    result_bytes = "# Result\n\nDone.\n".encode("utf-8")
    notes_bytes = "deliverable notes\n".encode("utf-8")
    (task_dir / "result.md").write_bytes(result_bytes)
    (task_dir / "notes.md").write_bytes(notes_bytes)
    return {"result.md": result_bytes, "notes.md": notes_bytes}


def _submit_task_artifacts(tmp_path: Path) -> tuple[list[dict[str, Any]], dict[str, bytes]]:
    files = _task_files(tmp_path)
    task = {"task_id": TASK_ID, "project_id": PROJECT_ID, "room_id": ROOM, "status": "in_progress"}
    results = server._publish_task_artifacts(
        {"workspaceDir": str(tmp_path)},
        task,
        TASK_ID,
        [f"shared/tasks/{TASK_ID}/notes.md"],
        "",
    )
    return results, files


@pytest.mark.parametrize(
    ("name", "expected"),
    [
        ("notes.md", "text/markdown"),
        ("plan.txt", "text/plain"),
        ("data.json", "application/json"),
        ("config.yaml", "application/yaml"),
        ("archive.unknownext", "application/octet-stream"),
    ],
)
def test_artifact_mimetype_survives_hosts_without_mime_db(
    monkeypatch: pytest.MonkeyPatch, name: str, expected: str
) -> None:
    """Slim container images ship without /etc/mime.types, so
    mimetypes.guess_type returns None for .md and friends; the suffix
    fallback must still classify the common text/structured types (and
    only those) correctly."""
    import mimetypes

    monkeypatch.setattr(mimetypes, "guess_type", lambda _p: (None, None))
    assert publish_mod._artifact_mimetype(Path(name)) == expected


def test_publish_success_registers_storage_ref(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """(a) a successful publish sends the register call with the full
    storage identity, and the result carries registered + artifact_id."""
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PROVIDER", "minio")
    monkeypatch.setenv("AGENTTEAMS_FS_BUCKET", "t4a-bucket")
    results, files = _submit_task_artifacts(tmp_path)

    # The publish itself is unchanged and successful.
    assert [r["status"] for r in results] == ["published", "published"]
    for r in results:
        assert r["registered"] is True
        assert r["artifact_id"] == "art-t4a-0001"
        assert "registrationError" not in r

    # One register call per artifact, for this task, with the kernel auth.
    assert [c["task_id"] for c in taskforge.register_calls] == [TASK_ID, TASK_ID]
    for c in taskforge.register_calls:
        assert c["authorization"] == "Bearer tf-token"
        assert c["idempotency_key"].startswith("teamharness-artifact-")
    by_name = {c["payload"]["name"]: c for c in taskforge.register_calls}
    result_call = by_name[f"{TASK_ID}-result.md"]
    assert result_call["payload"] == {
        "name": f"{TASK_ID}-result.md",
        "object_key": f"shared/tasks/{TASK_ID}/result.md",
        "provider": "minio",
        "bucket": "t4a-bucket",
        "version_id": "",
        "etag": "",
        "snapshot_id": "",
        "content_type": "text/markdown",
        "sha256": hashlib.sha256(files["result.md"]).hexdigest(),
        "size": len(files["result.md"]),
    }
    notes_call = by_name[f"{TASK_ID}-notes.md"]
    assert notes_call["payload"]["object_key"] == f"shared/tasks/{TASK_ID}/notes.md"
    assert notes_call["payload"]["sha256"] == hashlib.sha256(files["notes.md"]).hexdigest()
    assert notes_call["payload"]["size"] == len(files["notes.md"])

    # The idempotency key is deterministic per (task, object, content):
    # a re-publish of unchanged content reuses the same keys.
    first_keys = [c["idempotency_key"] for c in taskforge.register_calls]
    rerun, _files = _submit_task_artifacts(tmp_path)
    assert [r["status"] for r in rerun] == ["published", "published"]
    assert [c["idempotency_key"] for c in taskforge.register_calls[2:]] == first_keys


def test_register_failure_keeps_publish_success(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
) -> None:
    """(b) a 503 from the task service must not fail the publish; the
    result carries registrationError instead."""
    taskforge.status = 503
    taskforge.response = {"error": {"code": "unavailable"}}
    results, _files = _submit_task_artifacts(tmp_path)

    assert [r["status"] for r in results] == ["published", "published"]
    assert len(taskforge.register_calls) == 2
    for r in results:
        assert r["registered"] is False
        assert "artifact_id" not in r
        assert r["registrationError"]
        assert "503" in r["registrationError"]


def test_register_conflict_counts_as_success(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
) -> None:
    """(c) a 409 (already registered / idempotent conflict) is a
    success, not an error."""
    taskforge.status = 409
    taskforge.response = {"error": {"code": "idempotency_conflict"}}
    results, _files = _submit_task_artifacts(tmp_path)

    assert [r["status"] for r in results] == ["published", "published"]
    assert len(taskforge.register_calls) == 2
    for r in results:
        assert r["registered"] is True
        # The conflict response carries no artifact id.
        assert r["artifact_id"] == ""
        assert r["registrationConflict"] == "idempotency_conflict"
        assert "registrationError" not in r


def test_no_task_id_no_register_call(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
) -> None:
    """(d) without a task id the publish must not touch the task
    service at all."""
    response = server.call_tool("artifact", {
        "workspaceDir": str(tmp_path),
        "action": "publish_file",
        "path": "reports/summary.md",
        "target": f"room:{ROOM}",
        "filename": "summary.md",
    })
    data = json.loads(response["content"][0]["text"])
    assert data["ok"] is True
    assert data["artifact"]["status"] == "published"
    assert "registered" not in data["artifact"]
    assert taskforge.register_calls == []


def test_task_id_outside_task_dir_not_registered(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
) -> None:
    """A task id alone does not make a file a task artifact: a publish
    of a file outside the task's shared directory registers nothing
    (the object would not land under the task's storage path)."""
    response = server.call_tool("artifact", {
        "workspaceDir": str(tmp_path),
        "action": "publish_file",
        "path": "reports/summary.md",
        "target": f"room:{ROOM}",
        "filename": "summary.md",
        "taskId": TASK_ID,
    })
    data = json.loads(response["content"][0]["text"])
    assert data["ok"] is True
    assert data["artifact"]["status"] == "published"
    assert "registered" not in data["artifact"]
    assert taskforge.register_calls == []


def test_project_artifact_with_task_id_not_registered(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
) -> None:
    """A project result is not a task artifact: even with a task id,
    files under the project directory are not registered on the task."""
    project_dir = tmp_path / "shared" / "projects" / PROJECT_ID
    project_dir.mkdir(parents=True, exist_ok=True)
    (project_dir / "result.md").write_text("# project result\n", encoding="utf-8")
    project = {
        "project_id": PROJECT_ID,
        "status": "active",
        "reply_route": {"channel": "matrix", "target_session": ROOM},
    }
    results = server._publish_project_artifacts(
        {"workspaceDir": str(tmp_path)},
        project,
        PROJECT_ID,
        TASK_ID,
        "",
    )
    assert results[0]["status"] == "published"
    assert "registered" not in results[0]
    assert taskforge.register_calls == []


def test_default_shared_prefix_prefers_runtime_global_shared(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    """Embedded-S3 agent layout (d41): AGENTTEAMS_STORAGE_PREFIX is the
    mc alias path (alias/bucket), NOT an in-bucket prefix.  The object
    key filesync writes is the worker's shared_prefix from runtime.yaml
    storage.globalSharedPrefix, so the register key must derive from it,
    otherwise task_artifacts.object_key points at a key that never exists.
    """
    from common import paths as th_paths

    config = tmp_path / "runtime.yaml"
    config.write_text(
        "storage:\n  globalSharedPrefix: shared\n  memberPrefix: agents/d41-w2\n",
        encoding="utf-8",
    )
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config))
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", "agentteams/agentteams-storage")
    monkeypatch.delenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", raising=False)
    assert th_paths._default_shared_prefix() == "shared"

    # The live controller runtime.yaml carries BOTH keys (sharedPrefix and
    # globalSharedPrefix); sharedPrefix is consulted first and must not be
    # wrapped in the mc alias root either.
    config.write_text(
        "storage:\n  sharedPrefix: shared\n  globalSharedPrefix: shared\n"
        "  memberPrefix: agents/d41-w2\n",
        encoding="utf-8",
    )
    assert th_paths._default_shared_prefix() == "shared"


def test_default_shared_prefix_standalone_storage_root(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    """Without a runtime config the mc-style storage root remains the
    last resort (standalone deployments without a controller)."""
    from common import paths as th_paths

    monkeypatch.delenv("TEAMHARNESS_RUNTIME_CONFIG", raising=False)
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", "agentteams/agentteams-storage")
    monkeypatch.delenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", raising=False)
    assert th_paths._default_shared_prefix() == "agentteams/agentteams-storage/shared"

def test_explicit_mc_form_shared_prefix_stripped(
    matrix: _MatrixState,
    taskforge: _TaskForgeState,
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """An explicit storage.sharedPrefix that carries the mc alias root
    (AGENTTEAMS_STORAGE_PREFIX, e.g. "alias/bucket/teams/...") must still be
    registered as the in-bucket key — the value filesync actually writes.
    Skills document mc targets, so models can pass the mc form; the register
    contract must not store a key that never exists in the bucket (T4b
    live row postmortem: d41 t4b-art-e2e-001)."""
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PROVIDER", "s3")
    monkeypatch.setenv("AGENTTEAMS_FS_BUCKET", "t4a-bucket")
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", "agentteams/agentteams-storage")
    _task_files(tmp_path)
    task = {"task_id": TASK_ID, "project_id": PROJECT_ID, "room_id": ROOM, "status": "in_progress"}
    server._publish_task_artifacts(
        {
            "workspaceDir": str(tmp_path),
            "storage": {"sharedPrefix": "agentteams/agentteams-storage/teams/d41-team/shared"},
        },
        task,
        TASK_ID,
        [f"shared/tasks/{TASK_ID}/notes.md"],
        "",
    )
    keys = {c["payload"]["name"]: c["payload"]["object_key"] for c in taskforge.register_calls}
    assert keys[f"{TASK_ID}-notes.md"] == f"teams/d41-team/shared/tasks/{TASK_ID}/notes.md"
    assert keys[f"{TASK_ID}-result.md"] == f"teams/d41-team/shared/tasks/{TASK_ID}/result.md"

