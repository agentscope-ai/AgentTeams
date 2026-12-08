"""Trusted native-source binding at the shared TeamHarness MCP entry.

Two channels bind the original Human conversation to Task creation, and both
must reach the shared task CLI unchanged:

* Harness-native tool hooks (QwenPaw on_acting, Pi extension tool_call) inject
  _nativeSource into the MCP tool arguments after the model produced them.
* Runtimes without such a hook publish the identity through
  TEAMHARNESS_MATRIX_EVENT_ID/ROOM_ID/SENDER in the per-turn process
  environment (DSH headless runner); the MCP entry adds it as a fallback.

A partial environment binding must fail closed (the task CLI then reports the
canonical "native original-conversation context unavailable"), and a source
already supplied by the trusted adapter must never be overridden by env.
"""
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[3] / "teamharness" / "mcp"))
import server


SOURCE = {"eventId": "$source", "roomId": "!source:test", "userId": "@human:test"}


def _capture_task(monkeypatch):
    calls = []
    monkeypatch.setattr(server, "_task", lambda arguments: calls.append(arguments) or {"ok": True})
    return calls


def _bind_environment(monkeypatch, event="$source", room="!source:test", user="@human:test"):
    monkeypatch.setenv("TEAMHARNESS_MATRIX_EVENT_ID", event)
    monkeypatch.setenv("TEAMHARNESS_MATRIX_ROOM_ID", room)
    monkeypatch.setenv("TEAMHARNESS_MATRIX_SENDER", user)


def test_adapter_injected_source_reaches_task_cli(monkeypatch):
    calls = _capture_task(monkeypatch)
    for key in ("TEAMHARNESS_MATRIX_EVENT_ID", "TEAMHARNESS_MATRIX_ROOM_ID", "TEAMHARNESS_MATRIX_SENDER"):
        monkeypatch.delenv(key, raising=False)
    arguments = {"action": "create", "leader": "lead", "title": "work", "_nativeSource": dict(SOURCE)}
    server.call_tool("task", arguments)
    assert calls == [arguments]
    assert calls[0]["_nativeSource"] == SOURCE


def test_environment_fallback_binds_when_model_omits_source(monkeypatch):
    calls = _capture_task(monkeypatch)
    _bind_environment(monkeypatch)
    server.call_tool("task", {"action": "create", "leader": "lead", "title": "work"})
    assert calls[0]["_nativeSource"] == SOURCE


def test_environment_never_overrides_an_adapter_supplied_source(monkeypatch):
    calls = _capture_task(monkeypatch)
    _bind_environment(monkeypatch, event="$stale", user="@other:test")
    supplied = {"eventId": "$current", "roomId": "!current:test", "userId": "@human:test"}
    server.call_tool("task", {"action": "create", "leader": "lead", "title": "work", "_nativeSource": supplied})
    assert calls[0]["_nativeSource"] == supplied


def test_partial_environment_binding_fails_closed(monkeypatch):
    calls = _capture_task(monkeypatch)
    _bind_environment(monkeypatch)
    monkeypatch.delenv("TEAMHARNESS_MATRIX_ROOM_ID")
    server.call_tool("task", {"action": "create", "leader": "lead", "title": "work"})
    assert "_nativeSource" not in calls[0]


def test_native_source_binding_is_scoped_to_the_task_tool(monkeypatch):
    calls = []
    monkeypatch.setattr(server, "_message", lambda arguments: calls.append(arguments) or {"ok": True})
    _bind_environment(monkeypatch)
    arguments = {"target": "room:!room:test", "message": "hello"}
    server.call_tool("message", dict(arguments))
    assert calls == [arguments]