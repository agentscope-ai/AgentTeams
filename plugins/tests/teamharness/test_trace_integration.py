#!/usr/bin/env python3
"""Observe prepared and active Task contexts through the real tracing SDK."""

from __future__ import annotations

import importlib.util
import json
import os
from contextlib import contextmanager
from pathlib import Path
import sys
from typing import Any

import pytest

# ---------------------------------------------------------------------------
# OTel SDK imports — skip entire module when SDK is absent
# ---------------------------------------------------------------------------
otel_sdk = pytest.importorskip("opentelemetry.sdk")

from opentelemetry import trace as trace_api
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

REPO_ROOT = Path(__file__).resolve().parents[3]
TRACE_MODULE_PATH = (
    REPO_ROOT / "qwenpaw/adapters/teamharness" / "task_trace.py"
)


def _load_module(name: str, path: Path):
    module_dir = str(path.parent)
    inserted = module_dir not in sys.path
    if inserted:
        sys.path.insert(0, module_dir)
    spec = importlib.util.spec_from_file_location(name, path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    try:
        spec.loader.exec_module(module)
    finally:
        if inserted:
            sys.path.remove(module_dir)
    return module


# ===================================================================
# Fixtures
# ===================================================================


@pytest.fixture()
def otel_env(tmp_path: Path):
    """Set up a fresh OTel TracerProvider + InMemorySpanExporter and
    install the AgentTeamsTaskSpanProcessor on it.

    Uses the provider directly (via provider.get_tracer) instead of the
    global set_tracer_provider — avoids the "already set" warning and keeps
    tests isolated.
    """
    workspace = tmp_path / "workspaces" / "default"
    workspace.mkdir(parents=True)
    old_worker_name = os.environ.get("AGENTTEAMS_WORKER_NAME")
    os.environ["AGENTTEAMS_WORKER_NAME"] = "worker-a"

    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))

    trace_mod = _load_module("teamharness_trace", TRACE_MODULE_PATH)

    processor = trace_mod.AgentTeamsTaskSpanProcessor(workspace, cache_ttl=0)
    provider.add_span_processor(processor)

    tracer = provider.get_tracer("agentteams.test")

    class Env:
        pass

    env = Env()
    env.provider = provider
    env.exporter = exporter
    env.tracer = tracer
    env.workspace = workspace
    env.trace_mod = trace_mod
    env.processor = processor

    yield env

    if old_worker_name is None:
        os.environ.pop("AGENTTEAMS_WORKER_NAME", None)
    else:
        os.environ["AGENTTEAMS_WORKER_NAME"] = old_worker_name
    provider.shutdown()


# ===================================================================
# Helpers
# ===================================================================


def _write_task(workspace: Path, task_id: str, meta: dict, *, write_project: bool = True) -> None:
    meta = dict(meta)
    if (
        meta.get("status") in {"assigned", "in_progress"}
        and not meta.get("assigned_to")
        and not meta.get("assignee")
    ):
        meta["assigned_to"] = "worker-a"
    task_dir = workspace / "shared" / "tasks" / task_id
    task_dir.mkdir(parents=True, exist_ok=True)
    (task_dir / "meta.json").write_text(
        json.dumps(meta, ensure_ascii=False, indent=2), encoding="utf-8",
    )
    project_id = str(meta.get("project_id") or "")
    if not write_project or not project_id:
        return
    project_path = workspace / "shared" / "projects" / project_id / "meta.json"
    project_path.parent.mkdir(parents=True, exist_ok=True)
    try:
        project = json.loads(project_path.read_text(encoding="utf-8"))
    except (json.JSONDecodeError, OSError):
        project = {}
    if not isinstance(project, dict):
        project = {}
    project["project_id"] = project_id
    tasks = project.get("tasks")
    if not isinstance(tasks, list):
        tasks = []
    tasks = [item for item in tasks if not isinstance(item, dict) or item.get("task_id") != task_id]
    tasks.append({"task_id": task_id, "status": meta.get("status")})
    project["tasks"] = tasks
    project_path.write_text(
        json.dumps(project, ensure_ascii=False, indent=2), encoding="utf-8",
    )


def _spans_with_task(exporter: InMemorySpanExporter, task_id: str):
    """Return exported spans that carry the given agentteams.task.id."""
    return [
        s for s in exporter.get_finished_spans()
        if s.attributes and s.attributes.get("agentteams.task.id") == task_id
    ]


@contextmanager
def _room(trace_mod: Any, room_id: str):
    token = trace_mod.set_current_room(room_id)
    try:
        yield
    finally:
        trace_mod.reset_current_room(token)


# ===================================================================
# Integration tests
# ===================================================================


class TestBeforeAck:
    """Only the task turn entry span carries task attributes."""

    def test_health_span_has_no_task_attrs(self, otel_env) -> None:
        with otel_env.tracer.start_as_current_span("health-check"):
            pass  # simulates an Agent turn with no active task

        spans = otel_env.exporter.get_finished_spans()
        assert len(spans) == 1
        assert "agentteams.task.id" not in (spans[0].attributes or {})

    def test_assigned_task_entry_span_is_picked_up(self, otel_env) -> None:
        _write_task(otel_env.workspace, "t1", {
            "task_id": "t1", "project_id": "p1",
            "room_id": "!r:m.org", "status": "assigned",
        })

        with _room(otel_env.trace_mod, "!r:m.org"):
            with otel_env.tracer.start_as_current_span("enter_ai_application_system"):
                with otel_env.tracer.start_as_current_span("llm-call"):
                    pass

        tagged = _spans_with_task(otel_env.exporter, "t1")
        assert len(tagged) == 1
        assert tagged[0].name == "enter_ai_application_system"

    def test_entry_span_started_before_room_context_is_backfilled(self, otel_env) -> None:
        """Covers OTel wrapping outside the QwenPaw TeamHarness wrapper."""
        _write_task(otel_env.workspace, "t1", {
            "task_id": "t1", "project_id": "p1",
            "room_id": "!r:m.org", "status": "assigned",
        })

        with otel_env.tracer.start_as_current_span("enter_ai_application_system"):
            with _room(otel_env.trace_mod, "!r:m.org"):
                result = otel_env.trace_mod.tag_current_entry_span(otel_env.workspace)
                assert result["ok"] is True

        tagged = _spans_with_task(otel_env.exporter, "t1")
        assert len(tagged) == 1
        assert tagged[0].name == "enter_ai_application_system"
        assert tagged[0].attributes["agentteams.project.id"] == "p1"


class TestDuringWork:
    """The per-turn entry span carries task attributes during work."""

    def test_multiple_turn_entries_tagged(self, otel_env) -> None:
        ws = otel_env.workspace
        _write_task(ws, "active-task", {
            "task_id": "active-task",
            "project_id": "active-proj",
            "room_id": "!r:m.org",
            "status": "in_progress",
        })

        # Simulate 3 Agent turns
        for i in range(3):
            with _room(otel_env.trace_mod, "!r:m.org"):
                with otel_env.tracer.start_as_current_span("enter_ai_application_system"):
                    with otel_env.tracer.start_as_current_span(f"llm-{i}"):
                        pass
                    with otel_env.tracer.start_as_current_span(f"tool-{i}"):
                        pass

        all_spans = otel_env.exporter.get_finished_spans()
        assert len(all_spans) == 9  # 3 turns × (entry + llm + tool)

        tagged = _spans_with_task(otel_env.exporter, "active-task")
        assert len(tagged) == 3
        for span in tagged:
            assert span.name == "enter_ai_application_system"
            assert span.attributes["agentteams.task.id"] == "active-task"
            assert span.attributes["agentteams.project.id"] == "active-proj"

    def test_nested_spans_tag_entry_only(self, otel_env) -> None:
        ws = otel_env.workspace
        _write_task(ws, "deep-task", {
            "task_id": "deep-task",
            "project_id": "deep-proj",
            "room_id": "!r:m.org",
            "status": "in_progress",
        })

        with _room(otel_env.trace_mod, "!r:m.org"):
            with otel_env.tracer.start_as_current_span("enter_ai_application_system"):
                with otel_env.tracer.start_as_current_span("llm-call"):
                    with otel_env.tracer.start_as_current_span("http-request"):
                        with otel_env.tracer.start_as_current_span("dns-resolve"):
                            pass

        all_spans = otel_env.exporter.get_finished_spans()
        assert len(all_spans) == 4
        tagged = _spans_with_task(otel_env.exporter, "deep-task")
        assert len(tagged) == 1
        assert tagged[0].name == "enter_ai_application_system"


class TestRegisterViaRealProvider:
    """Verify register_task_trace_processor works with the real OTel SDK."""

    def test_register_and_verify_attributes(self, tmp_path: Path) -> None:
        workspace = tmp_path / "workspaces" / "default"
        workspace.mkdir(parents=True)

        exporter = InMemorySpanExporter()
        provider = TracerProvider()
        provider.add_span_processor(SimpleSpanProcessor(exporter))
        old_worker_name = os.environ.get("AGENTTEAMS_WORKER_NAME")
        os.environ["AGENTTEAMS_WORKER_NAME"] = "worker-a"

        # Temporarily set global provider so register_task_trace_processor() can find it
        trace_api._TRACER_PROVIDER_SET_ONCE = trace_api.Once()
        trace_api.set_tracer_provider(provider)

        try:
            trace_mod = _load_module("teamharness_trace_reg", TRACE_MODULE_PATH)
            result = trace_mod.register_task_trace_processor(workspace, cache_ttl=0)
            assert result["ok"] is True

            tracer = provider.get_tracer("test")

            # No task yet — span should be clean
            with tracer.start_as_current_span("no-task"):
                pass
            spans = exporter.get_finished_spans()
            assert len(spans) == 1
            assert "agentteams.task.id" not in (spans[0].attributes or {})

            exporter.clear()

            # Write active task — next span should be tagged
            _write_task(workspace, "reg-task", {
                "task_id": "reg-task",
                "project_id": "reg-proj",
                "room_id": "!r:m.org",
                "status": "in_progress",
            })

            with _room(trace_mod, "!r:m.org"):
                with tracer.start_as_current_span("enter_ai_application_system"):
                    pass
            spans = exporter.get_finished_spans()
            assert len(spans) == 1
            assert spans[0].attributes["agentteams.task.id"] == "reg-task"
            assert spans[0].attributes["agentteams.project.id"] == "reg-proj"
        finally:
            if old_worker_name is None:
                os.environ.pop("AGENTTEAMS_WORKER_NAME", None)
            else:
                os.environ["AGENTTEAMS_WORKER_NAME"] = old_worker_name
            trace_api._TRACER_PROVIDER_SET_ONCE = trace_api.Once()
            provider.shutdown()
