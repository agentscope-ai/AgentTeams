# -*- coding: utf-8 -*-
"""AgentTeams ISSUE-A L1 (adjudication 2026-11-28, option a): REVISION_REQUEST skips progress_only.

In API coordination mode the leader's Matrix sends are progress projections
(`org.agentteams.progress_only=true`) and the receiving worker's matrix
channel drops them silently (Gate 0). A rejected submission (task status
revision) emits no task event, so a plain revision-request message was the
worker's only wake path and was dropped (revision deadlock). Wake-semantic
message types are delivered without the progress_only flag so the receiving
worker's channel processes them as ordinary mention-gated wake events.
"""

from __future__ import annotations

import sys
from pathlib import Path

import pytest


MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


ROOM = "!revision-room:matrix.local"
TARGET = f"room:{ROOM}"
WORKER = "@worker-1:matrix.local"


def _prepare(tmp_path, monkeypatch) -> None:
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.local")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    monkeypatch.setenv("AGENTTEAMS_SHARED_STORAGE_PREFIX", "teams/test/shared")
    for key in ("TEAMHARNESS_SHARED_DIR", "AGENTTEAMS_SHARED_DIR", "QWENPAW_WORKING_DIR", "COPAW_WORKING_DIR"):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setattr(server.message, "_record_matrix_outbound_to_session", lambda *a, **k: True)


def test_revision_request_skips_progress_only_in_api_coordination(tmp_path, monkeypatch) -> None:
    _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("TEAMHARNESS_COORDINATION_URL", "http://controller/coordination")
    result = server._message({"target": TARGET, "channel": "matrix",
                             "message": WORKER + " the submission was rejected: fix the digest fence and resubmit",
                             "type": "REVISION_REQUEST", "workspaceDir": str(tmp_path), "dryRun": True})
    assert result["ok"] and result["projectionOnly"]
    assert "org.agentteams.progress_only" not in result["content"]


def test_plain_message_stays_progress_only_in_api_coordination(tmp_path, monkeypatch) -> None:
    _prepare(tmp_path, monkeypatch)
    monkeypatch.setenv("TEAMHARNESS_COORDINATION_URL", "http://controller/coordination")
    result = server._message({"target": TARGET, "channel": "matrix",
                             "message": WORKER + " heads up: result submitted",
                             "workspaceDir": str(tmp_path), "dryRun": True})
    assert result["ok"] and result["projectionOnly"]
    assert result["content"]["org.agentteams.progress_only"] is True


def test_revision_request_without_coordination_url_is_unmarked(tmp_path, monkeypatch) -> None:
    _prepare(tmp_path, monkeypatch)
    monkeypatch.delenv("TEAMHARNESS_COORDINATION_URL", raising=False)
    result = server._message({"target": TARGET, "channel": "matrix",
                             "message": WORKER + " please rework the deliverable",
                             "type": "REVISION_REQUEST", "workspaceDir": str(tmp_path), "dryRun": True})
    assert result["ok"] and "projectionOnly" not in result
    assert "org.agentteams.progress_only" not in result["content"]
