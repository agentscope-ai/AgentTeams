"""Manager user-target sends enter the coordination handoff only with task state.

A bare manager-to-user message (retry/resend, probe, ordinary conversation)
must fall through to the sender-owned direct room, not fail the controller's
handoff gate with a 403 for a missing origin event id.
"""
import json
import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "teamharness"))
from mcp import message_tool
from mcp.common import refs


def _deps():
    return message_tool.MessageToolDeps(
        reply_route=lambda arguments: {},
        qwenpaw_message=lambda *a, **k: pytest.fail("unexpected qwenpaw channel"),
        matrix_target=lambda value: ("user", "@leader:test"),
        mentions=lambda text, target: [],
        ping_pong_error=lambda text, mentions: None,
        matrix_content=lambda text, mentions: {"msgtype": "m.text", "body": text},
        record_matrix_outbound_to_session=lambda *a, **k: True,
    )


def _matrix_env(monkeypatch):
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "tok")
    monkeypatch.setenv("AGENTTEAMS_MATRIX_DOMAIN", "test")


class _FakeResponse:
    def __init__(self): self._data = json.dumps({"event_id": "$evt-1:test"}).encode()
    def __enter__(self): return self
    def __exit__(self, *args): return False
    def read(self): return self._data


def _clear_bound_server_copy(monkeypatch):
    """server.py binds refs._current at import time (refs.bind(globals()));
    any co-collected test module that imports server leaves it bound, which
    would shadow refs._defined['_runtime_role'] (resolve() checks _current
    first).  Clearing it makes the role monkeypatch below take effect.
    """
    monkeypatch.setattr(refs, "_current", None)


def test_bare_manager_user_send_reaches_direct_room(monkeypatch):
    """A bare manager-to-user send (retry/resend, probe, ordinary
    conversation) produces no coordination handoff delivery and falls
    through to the sender-owned direct room.

    Under main's message_tool semantics (33cb8663c payload gate yielded to
    main during the int-line rebase), a bare send calls
    deliver_event("handoff", tasks=None, origin_event_id=None); with no
    TEAMHARNESS_COORDINATION_URL / AGENTTEAMS_CONTROLLER_URL endpoint and no
    tasks, deliver_event returns None, so the send is delivered to the direct
    room rather than failing a handoff gate for a missing origin event id.
    """
    monkeypatch.setitem(refs._defined, "_runtime_role", lambda: "manager")
    _clear_bound_server_copy(monkeypatch)
    _matrix_env(monkeypatch)
    monkeypatch.setattr(message_tool, "_direct_message_room", lambda *a, **k: "!pair:test")
    monkeypatch.setattr(message_tool.urllib.request, "urlopen", lambda request, timeout: _FakeResponse())

    calls = []
    def record_handoff(kind, **kwargs):
        calls.append((kind, kwargs))
        # main's deliver_event returns None for a bare send (no endpoint, no
        # tasks); mirror that so the send falls through to the direct room.
        return None

    monkeypatch.setattr(message_tool, "deliver_event", record_handoff)
    result = message_tool.message(
        {"target": "user:@leader:test", "text": "plain probe"}, _deps())
    assert result["ok"] is True
    assert result["targetKind"] == "room"
    assert result["target"] == "room:!pair:test"
    assert result["messageId"] == "$evt-1:test"
    # bare send reached deliver_event (main semantics) but carried no tasks,
    # so it produced no handoff delivery and landed in the direct room.
    assert len(calls) == 1
    assert calls[0][0] == "handoff"
    assert calls[0][1].get("tasks") is None


def test_manager_task_handoff_still_uses_coordination(monkeypatch):
    monkeypatch.setitem(refs._defined, "_runtime_role", lambda: "manager")
    _clear_bound_server_copy(monkeypatch)
    monkeypatch.setenv("TEAMHARNESS_COORDINATION_URL", "http://controller:8090")
    monkeypatch.setattr(message_tool, "_direct_message_room", lambda *a, **k: "!pair:test")
    calls = []

    def fake_handoff(action, **kwargs):
        calls.append((action, kwargs))
        return {"sent": True, "eventId": "evt-1"}

    monkeypatch.setattr(message_tool, "deliver_event", fake_handoff)
    result = message_tool.message(
        {"target": "user:@leader:test", "text": "handoff",
         "tasks": [{"taskId": "t-1", "title": "T", "spec": "S"}]}, _deps())
    assert result["ok"] is True
    assert result["transport"] == "agent-api"
    assert result["messageId"] == "evt-1"
    assert len(calls) == 1
    action, kwargs = calls[0]
    assert action == "handoff"
    assert kwargs["recipient"] == "@leader:test"
    assert kwargs["tasks"] == [{"taskId": "t-1", "title": "T", "spec": "S"}]


def test_worker_user_send_is_unaffected(monkeypatch):
    monkeypatch.setitem(refs._defined, "_runtime_role", lambda: "worker")
    _matrix_env(monkeypatch)
    monkeypatch.setattr(message_tool, "_direct_message_room", lambda *a, **k: "!pair:test")
    monkeypatch.setattr(message_tool.urllib.request, "urlopen", lambda request, timeout: _FakeResponse())

    def fail_handoff(*args, **kwargs):
        pytest.fail("worker user send must not enter the manager handoff branch")

    monkeypatch.setattr(message_tool, "deliver_event", fail_handoff)
    result = message_tool.message(
        {"target": "user:@leader:test", "text": "plain probe"}, _deps())
    assert result["ok"] is True
    assert result["targetKind"] == "room"
    assert result["target"] == "room:!pair:test"
