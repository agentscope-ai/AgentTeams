# -*- coding: utf-8 -*-
"""TH-11: report bodies sent through the message tool are capped at 5 lines.

- a body longer than 5 lines is truncated to the first 5 lines plus a
  pointer line ``…中间 N 行见 shared/reports/<digest>/report.md``;
- the full text is written to that path only when the message is
  actually sent (a dryRun shows the exact pointer without writing);
- the @target survives the truncation: mentions are computed on the
  full text before truncation and stay in m.mentions;
- bodies of 5 lines or fewer pass through unchanged with no warning;
- without a resolvable workspace the message passes through unchanged;
- self-trigger types (PROJECT_REQUESTED) keep their exact body.
"""

from __future__ import annotations

import hashlib
import json
import sys
import urllib.error
from pathlib import Path
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


ROOM = "!report-room:matrix.local"
TARGET = f"room:{ROOM}"
LEADER = "@lead:matrix.local"


class _FakeResponse:
    def __init__(self, payload: dict[str, Any]) -> None:
        self._payload = json.dumps(payload).encode("utf-8")

    def read(self) -> bytes:
        return self._payload

    def __enter__(self) -> "_FakeResponse":
        return self

    def __exit__(self, *exc: Any) -> bool:
        return False


class _SendCapture:
    """Stands in for urlopen on the Matrix send path (PUT only)."""

    def __init__(self) -> None:
        self.requests: list[tuple[str, dict[str, Any]]] = []
        self.artifacts: list[dict[str, Any]] = []

    def publish(self, arguments, **kwargs):
        assert not self.requests, "the report attachment must precede the notification"
        assert (Path(arguments["workspaceDir"]) / kwargs["source_path"]).is_file()
        self.artifacts.append(kwargs)
        return {"status": "published", "mxcUri": "mxc://matrix.local/report", "eventId": "$report"}

    def urlopen(self, request: Any, timeout: Any = None) -> _FakeResponse:
        url = request.full_url if hasattr(request, "full_url") else str(request)
        body = json.loads(request.data.decode("utf-8") or "{}")
        self.requests.append((url, body))
        return _FakeResponse({"event_id": "$evt-1"})


def _report_relpath(text: str) -> str:
    digest = hashlib.sha256(f"{ROOM}\0{text}".encode("utf-8")).hexdigest()[:16]
    return f"shared/reports/{digest}/report.md"


def test_manager_handoff_preserves_a_reply_room_the_leader_can_access(tmp_path, monkeypatch):
    capture = _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "manager")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_USER_ID", "@coordinator:matrix.local")
    monkeypatch.setattr(sys.modules["mcp.message_tool"], "_direct_message_room", lambda *a: ROOM)
    result = server._message({"target": "user:@lead:matrix.local", "channel": "matrix",
        "message": "@lead:matrix.local implement the accepted request", "workspaceDir": str(tmp_path),
        "requesterReplyRoute": {"channel": "matrix", "target_session": "!human:matrix.local", "target_user": "@human:matrix.local"}})
    assert result["ok"]
    content = capture.requests[-1][1]
    assert content["org.agentteams.coordinator_route"] == {
        "channel": "matrix", "target_session": ROOM, "target_user": "@coordinator:matrix.local"}
    assert content["org.agentteams.requester_route"]["target_session"] == "!human:matrix.local"


def test_api_coordination_messages_are_progress_not_a_second_dispatch(tmp_path, monkeypatch):
    _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("TEAMHARNESS_COORDINATION_URL", "http://controller/coordination")
    result = server._message({"target": TARGET, "channel": "matrix", "message": LEADER + " Result submitted.",
                              "workspaceDir": str(tmp_path), "dryRun": True})
    assert result["ok"] and result["projectionOnly"]
    assert result["content"]["org.agentteams.progress_only"] is True


def _pointer(text: str) -> str:
    lines = text.splitlines()
    return "\n".join(lines[:5]) + "\n…完整报告见本房间附件 report.md"


def _prepare(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    with_workspace: bool = True,
) -> _SendCapture | None:
    capture: _SendCapture | None = None
    monkeypatch.setenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", "teams/test/shared")
    for key in (
        "AGENTTEAMS_HARNESS_WORKSPACE_DIR",
        "AGENT_WORKSPACE",
        "TEAMHARNESS_WORKSPACE",
        "TEAMHARNESS_SHARED_DIR",
        "AGENTTEAMS_SHARED_DIR",
        "QWENPAW_WORKING_DIR",
        "COPAW_WORKING_DIR",
    ):
        monkeypatch.delenv(key, raising=False)
    if with_workspace:
        monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.local")
        monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
        capture = _SendCapture()
        monkeypatch.setattr(server, "_publish_workspace_artifact", capture.publish)
        monkeypatch.setattr(server.urllib.request, "urlopen", capture.urlopen)
        remote = tmp_path / "remote-shared"

        def filesync(arguments: dict[str, Any]) -> dict[str, Any]:
            target = remote / arguments["path"]
            if arguments["action"] == "push":
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes((tmp_path / arguments["path"]).read_bytes())
            return {"ok": target.is_file()}

        monkeypatch.setattr(server, "_filesync", filesync)
    monkeypatch.setattr(
        server.message,
        "_record_matrix_outbound_to_session",
        lambda *a, **k: True,
    )
    return capture


def _send(
    tmp_path: Path,
    text: str,
    dry_run: bool = False,
    with_workspace_dir: bool = True,
    **extra: Any,
) -> dict[str, Any]:
    arguments: dict[str, Any] = {
        "action": "send",
        "channel": "matrix",
        "target": TARGET,
        "message": text,
    }
    if with_workspace_dir:
        arguments["workspaceDir"] = str(tmp_path)
    if dry_run:
        arguments["dryRun"] = True
    arguments.update(extra)
    return server._message(arguments)


def test_six_lines_truncated_with_pointer_and_mentions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch)
    text = "\n".join([f"{LEADER} report ready"] + [f"line {i}" for i in range(2, 7)])

    sent = _send(tmp_path, text, dry_run=True)

    assert sent["ok"] is True
    assert sent["dryRun"] is True
    assert sent["content"]["body"] == _pointer(text)
    # The @target (line 1 here) stays in the body AND in m.mentions.
    assert sent["content"]["m.mentions"] == {"user_ids": [LEADER]}
    assert sent["fullReportPath"] == _report_relpath(text)
    assert sent["reportDelivery"]["status"] == "planned"
    assert "warning" not in sent
    # dryRun: pointer is exact, nothing written.
    assert not (tmp_path / "shared" / "reports").exists()


def test_ten_lines_pointer_reports_hidden_count(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch)
    text = "\n".join([f"{LEADER} status"] + [f"line {i}" for i in range(2, 11)])

    sent = _send(tmp_path, text, dry_run=True)

    assert sent["ok"] is True
    assert sent["content"]["body"].endswith("\n…完整报告见本房间附件 report.md")
    assert sent["content"]["body"].splitlines()[-2] == "line 5"
    assert len(sent["content"]["body"].splitlines()) == 6


def test_five_lines_pass_through_without_warning(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch)
    text = "\n".join([f"{LEADER} report ready"] + [f"line {i}" for i in range(2, 6)])

    sent = _send(tmp_path, text, dry_run=True)

    assert sent["ok"] is True
    assert sent["content"]["body"] == text
    assert "fullReportPath" not in sent
    assert "warning" not in sent


def test_real_send_writes_full_report_and_puts_truncated_body(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    capture = _prepare(tmp_path, monkeypatch)
    assert capture is not None
    text = "\n".join([f"{LEADER} report ready"] + [f"line {i}" for i in range(2, 7)])

    sent = _send(tmp_path, text)

    assert sent["ok"] is True
    assert sent["messageId"] == "$evt-1"
    url, body = capture.requests[-1]
    assert "/send/m.room.message/" in url
    assert body["body"] == _pointer(text)
    assert body["m.mentions"] == {"user_ids": [LEADER]}
    report = tmp_path / _report_relpath(text)
    assert report.read_text(encoding="utf-8") == text + "\n"


def test_mention_only_in_hidden_part_still_in_m_mentions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch)
    # The @target appears only on line 8 (hidden by the truncation).
    text = "\n".join([f"line {i}" for i in range(1, 9)] + [f"{LEADER} final"])

    sent = _send(tmp_path, text, dry_run=True)

    assert sent["ok"] is True
    assert LEADER not in sent["content"]["body"]
    assert sent["content"]["m.mentions"] == {"user_ids": [LEADER]}


@pytest.mark.parametrize("operation", ["mkdir", "write_text"])
def test_report_write_failure_returns_tool_error_without_sending(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, operation: str
) -> None:
    capture = _prepare(tmp_path, monkeypatch)
    text = "\n".join(f"line {i}" for i in range(8))

    def fail_write(*args: Any, **kwargs: Any) -> None:
        raise PermissionError("report directory is not writable")

    monkeypatch.setattr(Path, operation, fail_write)
    sent = _send(tmp_path, text)

    assert sent["ok"] is False
    assert "report" in sent["error"]
    assert capture is not None and capture.requests == []


def test_report_is_published_before_notification(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    capture = _prepare(tmp_path, monkeypatch)
    assert capture is not None
    remote = tmp_path / "remote-shared"
    receiver = tmp_path / "receiver"
    calls = []

    def filesync(arguments: dict[str, Any]) -> dict[str, Any]:
        action, rel = arguments["action"], arguments["path"]
        calls.append(action)
        assert not capture.requests, "notification preceded shared publication"
        target = remote / rel
        if action == "push":
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes((tmp_path / rel).read_bytes())
            return {"ok": True}
        assert action == "stat"
        return {"ok": target.is_file()}

    monkeypatch.setattr(server, "_filesync", filesync)
    text = "\n".join(f"line {i}" for i in range(8))
    sent = _send(tmp_path, text)
    assert sent["ok"] is True
    assert len(capture.artifacts) == 1
    assert capture.artifacts[0]["room_id"] == ROOM
    assert sent["reportAttachment"]["mxcUri"] == "mxc://matrix.local/report"
    assert calls == ["push", "stat"]
    rel = sent["fullReportPath"]
    (receiver / rel).parent.mkdir(parents=True, exist_ok=True)
    (receiver / rel).write_bytes((remote / rel).read_bytes())
    assert (receiver / rel).read_text() == text + "\n"
    assert len(capture.requests) == 1


def test_failed_report_attachment_does_not_send_inaccessible_pointer(tmp_path, monkeypatch):
    capture = _prepare(tmp_path, monkeypatch)
    monkeypatch.setattr(server, "_publish_workspace_artifact", lambda *a, **k: {"status": "failed", "error": "upload failed"})
    sent = _send(tmp_path, "\n".join(f"line {i}" for i in range(8)))
    assert sent["ok"] is False
    assert not capture.requests


@pytest.mark.parametrize("failed_action", ["push", "stat"])
def test_report_publication_failure_does_not_send_pointer(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, failed_action: str
) -> None:
    capture = _prepare(tmp_path, monkeypatch)
    assert capture is not None
    monkeypatch.setattr(server, "_filesync", lambda args: {"ok": args["action"] != failed_action})
    sent = _send(tmp_path, "\n".join(f"line {i}" for i in range(8)))
    assert sent["ok"] is False
    assert "report" in sent["error"]
    assert not capture.requests


def test_report_filesync_push_uses_single_file_copy(tmp_path: Path) -> None:
    report = tmp_path / "shared/reports/test/report.md"
    report.parent.mkdir(parents=True)
    report.write_text("full report\n")
    result = server._filesync({
        "action": "push", "path": "shared/reports/test/report.md",
        "workspaceDir": str(tmp_path), "storage": {"sharedPrefix": "test/shared"}, "dryRun": True,
    })
    assert result["ok"] is True
    assert result["command"] == ["mc", "cp", str(report), "test/shared/reports/test/report.md"]


def test_no_workspace_passes_through_unchanged(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch, with_workspace=False)
    text = "\n".join([f"{LEADER} report ready"] + [f"line {i}" for i in range(2, 7)])

    sent = _send(tmp_path, text, dry_run=True, with_workspace_dir=False)

    assert sent["ok"] is True
    assert sent["content"]["body"] == text
    assert "fullReportPath" not in sent


def test_self_trigger_type_keeps_exact_body(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    _prepare(tmp_path, monkeypatch)
    # Line 1 names the target room: the PROJECT_REQUESTED visible-route
    # contract requires replyRoute.targetSession inside the body.
    text = "\n".join([f"{ROOM} project requested"] + [f"line {i}" for i in range(2, 9)])

    sent = _send(
        tmp_path,
        "",
        dry_run=True,
        message={"type": "PROJECT_REQUESTED", "text": text},
        sender={"session": "!source:matrix.local", "agent": "@me:matrix.local"},
        agentId="@me:matrix.local",
        replyRoute={"channel": "matrix", "targetSession": ROOM, "targetUser": "@me:matrix.local"},
    )

    assert sent["ok"] is True
    assert sent["trigger"]["status"] == "requested"
    # 8 lines, but the PROJECT_REQUESTED contract keeps the exact body.
    assert sent["content"]["body"] == text
    assert "fullReportPath" not in sent


@pytest.mark.parametrize("prefix", ["", "agentteams/bucket/"])
def test_explicit_report_prefix_uses_storage_root_once(tmp_path, monkeypatch, prefix):
    from mcp.artifact.filesync import _resolve_filesync

    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", "agentteams/bucket")
    storage = {"sharedPrefix": prefix + "teams/demo/shared", "globalSharedPrefix": prefix + "shared"}
    for action, path, expected in [
        ("push", "shared/tasks/exec-a/reports/a/report.md", "teams/demo/shared/tasks/exec-a/reports/a/report.md"),
        ("stat", "shared/reports/b/report.md", "teams/demo/shared/reports/b/report.md"),
        ("cat", "global-shared/reports/c/report.md", "shared/reports/c/report.md"),
    ]:
        resolved = _resolve_filesync({"action": action, "path": path, "workspaceDir": str(tmp_path), "storage": storage})
        assert resolved[3] == "agentteams/bucket/" + expected


@pytest.mark.parametrize("explicit_storage", [True, False])
def test_global_report_pointer_resolves_from_a_team_workspace(tmp_path, monkeypatch, explicit_storage):
    _prepare(tmp_path, monkeypatch)
    from mcp.artifact.filesync import _resolve_filesync

    text = "\n".join([f"{LEADER} task handoff"] + [f"requirement {i}" for i in range(2, 9)])
    manager_storage = {"sharedPrefix": "storage/shared", "globalSharedPrefix": "storage/shared"}
    team_storage = {"sharedPrefix": "storage/teams/team-a/shared", "globalSharedPrefix": "storage/shared"}
    if explicit_storage:
        sent = _send(tmp_path, text, dry_run=True, storage=manager_storage)
    else:
        monkeypatch.delenv("AGENTTEAMS_SHARED_STORAGE_PREFIX")
        monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", "storage")
        sent = _send(tmp_path, text, dry_run=True)
    read_path = _report_relpath(text).replace("shared/", "global-shared/", 1)
    assert sent["content"]["body"].endswith(read_path)
    sender = _resolve_filesync({"action": "stat", "workspaceDir": str(tmp_path), "path": sent["fullReportPath"], "storage": manager_storage})
    receiver = _resolve_filesync({"action": "cat", "workspaceDir": str(tmp_path / "receiver"), "path": read_path, "storage": team_storage})
    assert sender[3] == receiver[3]
    assert sent["content"]["m.mentions"] == {"user_ids": [LEADER]}
    assert not (tmp_path / "shared/reports").exists()


@pytest.mark.parametrize("root", ["", "local/bucket"])
def test_report_in_task_room_is_stored_under_the_assigned_execution(tmp_path, monkeypatch, root):
    capture = _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", root)
    monkeypatch.setenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", "teams/release-team/shared")
    monkeypatch.setenv("AGENTTEAMS_CONTROLLER_URL", "http://controller")
    monkeypatch.setattr(sys.modules["mcp.message_tool"], "controller_json", lambda route, **kw: {
        "taskId": "main-id", "executionTaskId": "exec-id", "teamId": "release-team",
    })
    text = "\n".join(f"line {i}" for i in range(6))
    result = _send(tmp_path, text)
    assert result["ok"], result
    assert result["fullReportPath"].startswith("shared/tasks/exec-id/reports/")
    assert (tmp_path / result["fullReportPath"]).read_text() == text + "\n"
    assert not capture.artifacts
    assert result["fullReportPath"].removeprefix("shared/") in capture.requests[-1][1]["body"]
    assert "org.agentteams.report" not in capture.requests[-1][1]

@pytest.mark.parametrize("root", ["", "local/bucket"])
def test_cross_room_report_checks_the_explicit_task_and_uses_its_directory(tmp_path, monkeypatch, root):
    capture = _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("AGENTTEAMS_STORAGE_PREFIX", root)
    monkeypatch.setenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", "teams/own-team/shared")
    monkeypatch.setattr(sys.modules["mcp.message_tool"], "controller_json", lambda route, **kw: {
        "task": {"id": route.removeprefix("tasks/"), "team": "own-team"},
    })
    text = "\n".join(f"line {i}" for i in range(6))
    denied = _send(tmp_path, text, taskId="main-id", storage={"sharedPrefix": "teams/other-team/shared"})
    assert not denied["ok"]
    assert not capture.requests
    sent = _send(tmp_path, text, taskId="main-id")
    assert sent["ok"], sent
    assert sent["fullReportPath"].startswith("shared/tasks/main-id/reports/")
    assert not capture.artifacts
