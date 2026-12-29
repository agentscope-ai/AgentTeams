"""Verify persisted approval and review evidence through the packaged MCP server."""

from __future__ import annotations

import importlib.util
import json
import sys
from pathlib import Path
from typing import Any

import pytest


MCP_DIR = (Path(__file__).resolve().parents[2] / "agentteams-teamharness" / "mcp").resolve()
LEGACY_MCP_DIR = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


def _evict_mcp_modules() -> None:
    """Evict every cached ``mcp`` module — from BOTH trees.

    The mcp subpackages (artifact / common / lifecycle / project / room /
    transport) are namespace packages WITHOUT ``__file__``, so a
    ``__file__``-prefix filter would leave them behind: the surviving
    package objects keep their stale submodule attributes, and the
    re-exec'd bundle server's ``from mcp.artifact import sync`` binds the
    STALE sync module while the later submodule imports re-register the
    fresh one — monkeypatches on ``server.sync`` then miss the module
    actually executing. Evicting by name (plus the import-cache
    invalidation) makes every ``mcp.*`` import a fresh one resolved from
    the tree at the front of sys.path.
    """
    importlib.invalidate_caches()
    for name in [
        name for name in sys.modules if name == "mcp" or name.startswith("mcp.")
    ]:
        del sys.modules[name]


def _load_server() -> Any:
    """This file's own copy of the bundle tree's server (suite
    convention, see plugins/tests/teamharness/test_protocol_guard.py):
    refs name resolution is process-global and every harness that execs
    server.py rebinds it at exec time — so this file's monkeypatches
    must land on the copy the proxies resolve against, i.e. the copy
    this file loads itself.

    The eviction must cover the legacy tree's mcp.* too (the teamharness
    suite runs first in the gate and leaves them cached); nothing later
    in the gate needs the legacy modules. The post-load identity assert
    is the guard against a stale-bind regression: every test patch of
    this file lands on ``server.<module>`` attributes, so the executing
    code must come from the modules this copy bound at import time."""
    _evict_mcp_modules()
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_protocol_guard_parity_test",
        MCP_DIR / "server.py",
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(MCP_DIR))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(MCP_DIR))
    for name in ("sync", "filesync", "publish", "review"):
        mod_file = str(getattr(getattr(module, name), "__file__", "") or "")
        assert mod_file.startswith(MCP_DIR.as_posix() + "/"), (
            f"the bundle server bound a stale {name!r} module: {mod_file!r} "
            f"(expected under {MCP_DIR.as_posix()})"
        )
    return module


_own_copy_loaded = False


@pytest.fixture(autouse=True)
def bound_server() -> None:
    """Drive this file's own server copy (loaded once; no other test
    file of this suite runs between the tests of this file, so the
    binding holds for all of them)."""
    global server, _own_copy_loaded
    if not _own_copy_loaded:
        server = _load_server()
        _own_copy_loaded = True


WORKER_A = "@alice:example.test"
ROOM = "!taskroom:example.test"

PROJECT_ID = "w2p-project"
TASK_ID = "w2p-task-01"

SUBMISSION_ID = "sub-w2p-0001"


def _call(tool: str, arguments: dict[str, Any]) -> dict[str, Any]:
    response = server.call_tool(tool, arguments)
    return json.loads(response["content"][0]["text"])


def _enforce_on(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("TEAMHARNESS_PROTOCOL_ENFORCE", "1")


def _write_project(
    workspace: Path,
    *,
    task_status: str = "planned",
    project_id: str = PROJECT_ID,
    task_id: str = TASK_ID,
    assignee: str = WORKER_A,
) -> dict[str, Any]:
    project = {
        "project_id": project_id,
        "title": "W2 parity project",
        "status": "active",
        "tasks": [
            {
                "task_id": task_id,
                "title": "W2 parity task",
                "assigned_to": assignee,
                "depends_on": [],
                "status": task_status,
            }
        ],
        "requester_report": {"pending": False, "sent_at": "2026-10-29T00:00:00Z"},
    }
    server._write_json(workspace / "shared" / "projects" / project_id / "meta.json", project)
    return project


def _write_task_meta(workspace: Path, task: dict[str, Any]) -> None:
    server._write_json(
        workspace / "shared" / "tasks" / task["task_id"] / "meta.json", task
    )


def _task_meta(workspace: Path, task_id: str = TASK_ID) -> dict[str, Any]:
    return server._read_json(workspace / "shared" / "tasks" / task_id / "meta.json")


def _write_submitted_task(
    workspace: Path,
    *,
    task_id: str = TASK_ID,
    project_id: str = PROJECT_ID,
    **extra: Any,
) -> dict[str, Any]:
    """A submitted task meta in historical storage form
    (result fence + submission identity); extra fields are layered on top."""
    _write_project(workspace, task_status="submitted", task_id=task_id, project_id=project_id)
    task: dict[str, Any] = {
        "task_id": task_id,
        "project_id": project_id,
        "status": "submitted",
        "result_status": "SUCCESS",
        "summary": "done",
        "deliverables": [],
        "submission_id": SUBMISSION_ID,
        "submitted_at": "2026-10-29T00:00:00Z",
        "continuation": {"status": "pending", "delivery_id": "dl-w2p-0001"},
    }
    task.update(extra)
    _write_task_meta(workspace, task)
    return task


def _accept(
    workspace: Path,
    *,
    accepted: bool = True,
    task_id: str = TASK_ID,
    project_id: str = PROJECT_ID,
    submission_id: str = SUBMISSION_ID,
) -> dict[str, Any]:
    return _call("projectflow", {
        "role": "leader",
        "action": "accept_task_result",
        "workspaceDir": str(workspace),
        "payload": {
            "projectId": project_id,
            "taskId": task_id,
            "submissionId": submission_id,
            "resultStatus": "SUCCESS",
            "accepted": accepted,
        },
    })


@pytest.fixture(autouse=True)
def clean_env(monkeypatch: pytest.MonkeyPatch) -> None:
    """The role must come from the call arguments, not the runtime env,
    and the protocol switch from the test itself (default off)."""
    for var in (
        "TEAMHARNESS_PROTOCOL_ENFORCE",
        "TEAMHARNESS_RUNTIME_CONFIG",
        "AGENTTEAMS_AGENT_ROLE",
        "AGENTTEAMS_WORKER_ROLE",
        "AGENTTEAMS_WORKER_NAME",
    ):
        monkeypatch.delenv(var, raising=False)


@pytest.fixture
def storage(monkeypatch: pytest.MonkeyPatch) -> None:
    """Shared storage + signal side effects stubbed out: the tests are
    about the protocol layer, not the transport."""
    monkeypatch.setattr(server, "_pull_project", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_pull_task", lambda *_a, **_k: True)

    # The version-guarded task commit (#1467 round 17) probes the remote
    # meta through filesync (etag + cat). The stubbed mirror keeps the
    # local copy as the committed copy, so the probe must agree with it.
    def _fake_filesync(args: dict[str, Any]) -> dict[str, Any]:
        action = args.get("action")
        if action == "etag":
            return {"ok": True, "etag": "etag-stable"}
        if action == "cat":
            path = str(args.get("path") or "")
            parts = path.split("/")
            task_id = (
                parts[2]
                if len(parts) > 2 and parts[0] == "shared" and parts[1] == "tasks"
                else ""
            )
            meta = (
                server._read_json(server._task_state_path(args, task_id))
                if task_id
                else None
            )
            if not meta:
                return {"ok": False, "error": "object does not exist"}
            return {"ok": True, "content": json.dumps(meta)}
        return {"ok": True}

    monkeypatch.setattr(server, "_filesync", _fake_filesync)
    # #1467 round 20: every task write now lands through the conditional
    # meta commit; the transport is stubbed here (an unconditional accept
    # keeps these protocol-layer tests focused on the guard, not HTTP).
    monkeypatch.setattr(
        server.sync,
        "_commit_task_meta",
        lambda _tid, _meta, _etag, _team="": {"ok": True, "etag": "etag-committed"},
    )
    monkeypatch.setattr(server, "_sync_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_sync_project", lambda *_a, **_k: True)
    monkeypatch.setattr(server.flow, "_emit_signal_event", lambda *_a, **_k: True)


def _write_in_progress_task(workspace: Path) -> None:
    _write_project(workspace, task_status="in_progress")
    _write_task_meta(workspace, {
        "task_id": TASK_ID,
        "project_id": PROJECT_ID,
        "status": "in_progress",
        "room_id": ROOM,
        "assigned_to": WORKER_A,
    })


# --- (a) the guard files stay byte-identical between the trees -----------


@pytest.mark.parametrize(
    "relpath",
    [
        "lifecycle/review.py",
        # Round 6 (#1467): the trusted-identity change landed in the
        # transition-actor and server modules as well.
        "lifecycle/transitions.py",
        "server.py",
        "project/flow.py",
    ],
)
def test_guard_files_byte_identical_between_trees(relpath: str) -> None:
    legacy = (LEGACY_MCP_DIR / relpath).read_bytes()
    bundle = (MCP_DIR / relpath).read_bytes()
    assert bundle == legacy, (
        f"mcp/{relpath} drifted between plugins/teamharness and "
        "plugins/agentteams-teamharness (re-sync whole per DEDUPE.md)"
    )


# --- (b) the blocker regression cases against the bundle tree ------------


def test_accept_without_review_record_rejected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Blocker 1: a submitted r4 task with NO review record is refused
    with review_missing and left 'submitted'."""
    _enforce_on(monkeypatch)
    _write_submitted_task(tmp_path, submitted_by="worker:alice")

    result = _accept(tmp_path)

    assert result["ok"] is False
    assert result["error_code"] == "review_missing"
    assert result["message"] == (
        "accept_task_result requires a review record before accepting a result "
        "(missing or malformed)"
    )
    assert _task_meta(tmp_path)["status"] == "submitted"


def test_accept_with_malformed_review_rejected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Blocker 1: a review that is not a verdict-bearing record (a bare
    string, an empty dict, a dict without a verdict) is malformed:
    review_missing, task left 'submitted'."""
    _enforce_on(monkeypatch)
    for malformed in ("fail", {}, {"reviewer": "critic:bob"}):
        _write_submitted_task(
            tmp_path, submitted_by="worker:alice", review=malformed
        )

        result = _accept(tmp_path)

        assert result["ok"] is False
        assert result["error_code"] == "review_missing"
        assert _task_meta(tmp_path)["status"] == "submitted"


def test_accept_with_pass_review_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """The positive path: a verdict-bearing pass record unblocks the
    acceptance of a submitted r4 result."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        submitted_by="worker:alice",
        review={
            "verdict": "pass",
            "reviewer": "critic:bob",
            "reviewer_team": "",
            "reviewed_at": "2026-10-29T00:00:00Z",
            "note": "looks right",
        },
    )

    result = _accept(tmp_path)

    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    assert result["accepted"] is True
    assert _task_meta(tmp_path)["status"] == "completed"


def test_account_of_strips_only_the_role_prefix() -> None:
    account_of = server.review._account_of
    assert account_of("worker:@alice:example.test") == "@alice:example.test"
    assert account_of("critic:@bob:example.test") == "@bob:example.test"
    assert account_of("remote-member:@carol:example.test") == "@carol:example.test"
    assert account_of("unknown:@dave:example.test") == "@dave:example.test"
    assert account_of("alice") == "alice"
    # An actor whose prefix is not a known role is returned unchanged —
    # never split on the last colon.
    assert account_of("observer:@alice:example.test") == "observer:@alice:example.test"


# --- (c) round 3/4: approval authority (#1467) against the bundle tree ----


def test_r3_parity_human_approval_from_distinct_account_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 8 (bundle tree): critic pass + a human approval (carrying
    the trusted-authority marker) from an account that differs from the
    assignee -> accepted (completed)."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
        assigned_to="@alice:example.test",
        submitted_by="worker:alice",
        review={
            "verdict": "pass",
            "reviewer": "critic:bob",
            "reviewer_team": "",
            "reviewed_at": "2026-10-29T00:00:00Z",
            "note": "looks right",
        },
        attention=[
            {
                "kind": "approval",
                "question": "Approve the result?",
                "attempt": 1,
                "resolved": True,
                "eventId": "$att-approval-1",
                "stall_count": 0,
                "resolvedVia": "im_command",
                "resolvedBy": "human:@luo:example.test",
                "resolveEvidence": {"messageId": "$m2", "note": "approved"},
                "resolvedRole": "human",
                "resolvedActor": "human:@luo:example.test",
            }
        ],
    )

    result = _accept(tmp_path)
    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    assert _task_meta(tmp_path)["status"] == "completed"


# --- Round 5 (#1467): frozen is absorbing ----------------------------------


def _set_runtime_member(
    monkeypatch: pytest.MonkeyPatch,
    tmp_path: Path,
    member: dict[str, Any],
    filename: str,
) -> None:
    """Point TEAMHARNESS_RUNTIME_CONFIG at a config file carrying only
    the given member block (the shape the DeepSeek-harness adapter
    writes — fixtures/runtime.yaml). Each call stands in for a
    different process's runtime identity."""
    config_path = tmp_path / filename
    config_path.write_text(json.dumps({"member": member}), encoding="utf-8")
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config_path))


# --- Round 8 (#1467): the trusted decider (bundle tree) ---------------------


_R8_REVIEW = {
    "verdict": "pass",
    "reviewer": "critic:bob",
    "reviewer_team": "",
    "reviewed_at": "2026-10-31T00:00:00Z",
    "note": "looks right",
}


def _r8_record(resolved_actor: str, resolved_by: str) -> dict[str, Any]:
    """A resolved approval record in the shape the authorized close
    writes: the trusted-authority marker (resolvedRole / resolvedActor
    — server-written) plus the display provenance (resolvedBy —
    caller-written)."""
    record: dict[str, Any] = {
        "kind": "approval",
        "question": "Approve the result?",
        "attempt": 1,
        "resolved": True,
        "eventId": "$att-approval-1",
        "stall_count": 0,
        "resolvedVia": "im_reply",
        "resolvedBy": resolved_by,
        "resolveEvidence": {"messageId": "$m1", "note": "approved in room"},
        "resolvedRole": "human",
    }
    if resolved_actor is not None:
        record["resolvedActor"] = resolved_actor
    return record


def test_r8_parity_display_field_never_decides(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 1 (bundle tree, the maintainer's pair): a human runtime
    role is configured for the SAME identity as the submitter — the
    server wrote resolvedActor='human:worker' from the trusted runtime
    member. Changing ONLY the caller-written display field (resolvedBy)
    must not change the decision: the trusted decider is the submitter,
    so self-approval holds in both spellings, the r1 acceptance stays
    approval_required, and the task never reaches completed."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
        assigned_to="@worker:review.test",
        submitted_by="worker:worker",
        review=dict(_R8_REVIEW),
        attention=[
            _r8_record(
                resolved_actor="human:worker",
                resolved_by="human:@worker:review.test",
            )
        ],
    )

    result = _accept(tmp_path)
    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert _task_meta(tmp_path)["status"] == "submitted"

    # Flip ONLY the display field (the same trusted decider): still
    # self-approval, still refused.
    task = _task_meta(tmp_path)
    task["attention"][0]["resolvedBy"] = "human:@human:review.test"
    _write_task_meta(tmp_path, task)

    result = _accept(tmp_path)
    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert _task_meta(tmp_path)["status"] == "submitted"


def test_r8_parity_distinct_human_decider_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 2 (bundle tree): a GENUINELY different human: the
    server-written decider (resolvedActor='human:other') differs from
    the submitter's identity in both spellings -> the r1 acceptance
    succeeds and the task is persisted as completed."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
        assigned_to="@worker:review.test",
        submitted_by="worker:worker",
        review=dict(_R8_REVIEW),
        attention=[
            _r8_record(
                resolved_actor="human:other",
                resolved_by="human:@other:review.test",
            )
        ],
    )

    result = _accept(tmp_path)
    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    assert _task_meta(tmp_path)["status"] == "completed"


def test_r8_parity_mxid_localpart_equals_runtimename(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 3 (bundle tree): one canonicalization on both sides of the
    comparison: the MXID localpart and the runtimeName of the same
    member are the same identity, so self-approval is refused in BOTH
    spellings — decider 'human:@worker:review.test' against the task
    account 'worker', and the reverse, decider 'human:worker' against
    '@worker:review.test'. (The display field carries an unrelated
    human's spelling in both: only the server-written decider is
    compared.)"""
    _enforce_on(monkeypatch)
    for assigned_to, resolved_actor in (
        ("worker", "human:@worker:review.test"),
        ("@worker:review.test", "human:worker"),
    ):
        _write_submitted_task(
            tmp_path,
            decision_class="r1",
            assigned_to=assigned_to,
            submitted_by="worker:worker",
            review=dict(_R8_REVIEW),
            attention=[
                _r8_record(
                    resolved_actor=resolved_actor,
                    resolved_by="human:@other:review.test",
                )
            ],
        )

        result = _accept(tmp_path)
        assert result["ok"] is False, (assigned_to, resolved_actor)
        assert result["error_code"] == "approval_required"
        assert _task_meta(tmp_path)["status"] == "submitted"


def test_r8_parity_missing_server_marker_fails_closed(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 4 (bundle tree): fail closed: a resolved approval record
    with the human marker role, a human channel, and a human-looking
    resolvedBy — but NO server-written resolvedActor — is not an
    approval (a record that lacks the server marker can never carry
    authority): the r1 acceptance stays approval_required."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
        assigned_to="@worker:review.test",
        submitted_by="worker:worker",
        review=dict(_R8_REVIEW),
        attention=[
            _r8_record(
                resolved_actor=None,
                resolved_by="human:@luo:review.test",
            )
        ],
    )

    result = _accept(tmp_path)
    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert _task_meta(tmp_path)["status"] == "submitted"


# --- Round 11 (#1467) parity: request_attention / submit are whole-task
# writes — they must load the authoritative task and fail closed. ----------
