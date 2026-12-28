"""D7: project room meta matches the canonical project_uid after create.

create_task_room runs before the project row exists, so it can only write the
caller's readable key as projectId. After the service mints the 26-char ULID,
set_room_project rewrites projectId=uid + projectKey=key (preserving existing
meta fields, no-op when already correct).
"""

from __future__ import annotations

import sys
from pathlib import Path
from typing import Any

import pytest


ROOT = Path(__file__).resolve().parents[3] / "teamharness"
if str(ROOT) not in sys.path:
    sys.path.insert(0, str(ROOT))

from mcp.room import rooms  # noqa: E402


UID = "01ARZ3NDEKTSV4RRFFQ69G5FAV"


def test_room_meta_carries_project_uid_and_key(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(rooms, "_load_runtime_config", lambda: {"team": {"name": "team-x"}})
    meta = rooms._roomflow_room_meta("project_room", UID, "proj-key-1")
    assert meta["projectId"] == UID
    assert meta["projectKey"] == "proj-key-1"
    assert meta["roomKind"] == "project_room"
    # Task rooms never carry project identity.
    task_meta = rooms._roomflow_room_meta("task_room", UID, "proj-key-1")
    assert "projectId" not in task_meta and "projectKey" not in task_meta


def test_set_room_project_migrates_key_to_uid(monkeypatch: pytest.MonkeyPatch) -> None:
    existing = {
        "schemaVersion": 1,
        "roomKind": "project_room",
        "lifecycle": "persistent",
        "createdBy": "teamharness",
        "projectId": "proj-key-1",
        "teamName": "team-x",
    }
    written: dict[str, Any] = {}
    monkeypatch.setattr(rooms, "_read_matrix_room_meta", lambda room_id: dict(existing))
    monkeypatch.setattr(rooms, "_write_matrix_room_meta", lambda room_id, content: written.update(room=room_id, content=content))

    out = rooms._set_room_project({}, {"roomId": "!r:matrix.local", "projectUid": UID, "projectKey": "proj-key-1"})
    assert out["ok"] is True and out["updated"] is True
    assert written["room"] == "!r:matrix.local"
    assert written["content"]["projectId"] == UID
    assert written["content"]["projectKey"] == "proj-key-1"
    assert written["content"]["teamName"] == "team-x"


def test_set_room_project_is_idempotent(monkeypatch: pytest.MonkeyPatch) -> None:
    existing = {"schemaVersion": 1, "roomKind": "project_room", "projectId": UID, "projectKey": "proj-key-1"}
    writes: list[dict[str, Any]] = []
    monkeypatch.setattr(rooms, "_read_matrix_room_meta", lambda room_id: dict(existing))
    monkeypatch.setattr(rooms, "_write_matrix_room_meta", lambda room_id, content: writes.append(content))

    out = rooms._set_room_project({}, {"roomId": "!r:matrix.local", "projectUid": UID, "projectKey": "proj-key-1"})
    assert out["ok"] is True and out["updated"] is False
    assert writes == []


def test_set_room_project_rejects_runtime_room(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(rooms, "_read_matrix_room_meta", lambda room_id: {"roomKind": "team_room", "projectId": "x"})
    writes: list[dict[str, Any]] = []
    monkeypatch.setattr(rooms, "_write_matrix_room_meta", lambda room_id, content: writes.append(content))

    out = rooms._set_room_project({}, {"roomId": "!r:matrix.local", "projectUid": UID, "projectKey": "key"})
    assert out["ok"] is False and "not a project room" in out["error"]
    assert writes == []


def test_set_room_project_rejects_non_room_target(monkeypatch: pytest.MonkeyPatch) -> None:
    writes: list[dict[str, Any]] = []
    monkeypatch.setattr(rooms, "_write_matrix_room_meta", lambda room_id, content: writes.append(content))
    out = rooms._set_room_project({}, {"roomId": "not-a-room", "projectUid": UID})
    assert out["ok"] is False and writes == []
