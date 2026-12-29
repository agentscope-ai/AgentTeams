"""Protect persisted approval evidence without exposing the retired attention writer."""
from pathlib import Path

import pytest


@pytest.fixture
def review(monkeypatch):
    monkeypatch.syspath_prepend(str(Path(__file__).resolve().parents[2] / "teamharness"))
    from mcp.lifecycle import review
    monkeypatch.setattr(review, "_protocol_enforce_enabled", lambda: True)
    return review


@pytest.mark.parametrize("actor,role,expected", [
    ("human:worker-a", "human", False), ("human:admin", "worker", False),
    ("", "human", False), ("human:admin", "human", True),
])
def test_stored_approval_requires_independent_authority(review, actor, role, expected):
    task = {"assigned_to": "worker-a", "decision_class": "r1", "review": {"verdict": "pass"},
            "attention": [{"kind": "approval", "resolved": True, "resolvedBy": "admin",
                           "resolvedActor": actor, "resolvedRole": role, "resolvedVia": "dashboard"}]}
    if expected:
        review._protocol_guard_for_accept(task, True)
    else:
        with pytest.raises(review.ProtocolGuardError, match="approval"):
            review._protocol_guard_for_accept(task, True)
    review._protocol_guard_for_accept(task, False)
