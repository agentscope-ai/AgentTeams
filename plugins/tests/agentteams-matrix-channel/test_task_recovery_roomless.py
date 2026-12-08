"""Roomless task documents must not poison the native recovery pass.

Regression (stg-w2 recovery loop, 2026-11-22): task t6 was created via the
controller API (no Matrix room of origin), assigned to stg-w2 and
execution-claimed through the task/v1 protocol, then cancelled in the task
store while the frozen meta window (AGENTTEAMS_TASKFORGE_STOP_META_WRITES)
left the protocol document at status=in_progress with its claimed execution
and no room_id key. The recovery daemon retried recover() every 10 s and
task["room_id"] raised KeyError on the roomless document, deferring the
worker's entire recovery pass (one malformed document blocking every task).

The fix skips roomless documents before claiming: native recovery resumes
the turn through the origin Matrix room (shared input keying, reply
delivery), so a document without room_id cannot be natively recovered.
"""
import asyncio
import importlib.util
import logging
from pathlib import Path
import sys
from types import SimpleNamespace

import pytest

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / "shared/lib"))


def _load_task_execution(name, rel):
    # #1693 removed the bundle copies; the live implementation lives in the
    # pinned QwenPaw harness checkout, so the dual-implementation matrix now
    # resolves to a single location.
    path = ROOT / rel / "agentteams_matrix" / "task_execution.py"
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


class FakeRecovery:
    """Records claim calls; returns canned claim results per task id."""

    def __init__(self, snapshot, results):
        self.snapshot = snapshot
        self.results = results
        self.process = "proc-self"
        self.claims = []

    def discover(self):
        return self.snapshot

    def claim(self, snapshot, entry):
        task_id = entry["task"]["task_id"]
        self.claims.append(task_id)
        return self.results[task_id]


def _fake_channel():
    tracker = SimpleNamespace()
    workspace = SimpleNamespace(task_tracker=tracker)
    return SimpleNamespace(_workspace=workspace, channel="matrix")


def _run_recover(module, snapshot, results):
    recovery = FakeRecovery(snapshot, results)
    te = module.TaskExecution(_fake_channel(), recovery=recovery)
    te.matrix.start = lambda: None  # no Matrix connection in unit scope
    asyncio.run(te.recover())
    return te, recovery


def _snapshot(*entries):
    return {"instance_id": "inst-self", "process_id": "proc-self",
            "tasks": [{"task": doc, "team_id": "stg-t1", "spec": {}} for doc in entries]}


# The t6 document shape (reduced): in_progress, claimed execution, no room_id.
T6_LIKE = {"task_id": "t6", "status": "in_progress", "assigned_to": "stg-w2",
           "execution": {"generation": 1, "instance_id": "inst-other",
                         "process_id": "proc-other", "runtime": "qwenpaw",
                         "state": "active"},
           "project": "P", "title": "task t6"}


@pytest.fixture(params=["qwenpaw/adapters/matrix"])
def te_module(request):
    return _load_task_execution("roomless_te_" + request.param.replace("/", "_"), request.param)


def test_roomless_task_skipped_without_keyerror(te_module, caplog):
    """The production scenario: a snapshot of one roomless in_progress task
    must complete recover() cleanly, claim nothing, and warn once."""
    with caplog.at_level(logging.WARNING, logger=te_module.__name__):
        te, recovery = _run_recover(te_module, _snapshot(dict(T6_LIKE)), {})
    assert recovery.claims == []
    assert any("t6" in rec.message and "room_id" in rec.message
               for rec in caplog.records)


def test_roomless_task_does_not_block_other_tasks(te_module):
    """A roomless document must not defer the pass for a healthy task that
    follows it in the snapshot."""
    good = {"task_id": "t7", "room_id": "!t7:m.example", "status": "assigned",
            "execution": {"generation": 1, "instance_id": "inst-other",
                          "process_id": "proc-other", "state": "active"}}
    results = {"t7": {"task": dict(good, status="submitted"),
                      "saved_result": None, "spec": {}}}
    te, recovery = _run_recover(te_module, _snapshot(dict(T6_LIKE), dict(good)), results)
    assert recovery.claims == ["t7"]


def test_explicit_recovery_of_roomless_task_is_a_clean_skip(te_module):
    """An explicit recover(only_task=<roomless>) must also skip, not crash."""
    te, recovery = _run_recover(te_module, _snapshot(dict(T6_LIKE)), {})
    asyncio.run(te.recover(only_task="t6"))
    assert recovery.claims == []
