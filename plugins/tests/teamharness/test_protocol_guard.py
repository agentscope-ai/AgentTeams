"""Verify historical Project decision, review and approval gates."""

from __future__ import annotations

import importlib.util
import json
import sys
from pathlib import Path
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402

from mcp.common import constants  # noqa: E402


def _load_server() -> Any:
    """This file's own copy of the server (suite convention, see
    test_mcp_workspace / test_pull_project): refs name resolution is
    process-global and every harness that execs server.py rebinds it at
    exec time — so this file's monkeypatches must land on the copy the
    proxies resolve against, i.e. the copy this file loads itself."""
    spec = importlib.util.spec_from_file_location(
        "teamharness_mcp_server_protocol_guard_test",
        MCP_DIR / "server.py",
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(MCP_DIR))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(MCP_DIR))
    return module


_own_copy_loaded = False


@pytest.fixture(autouse=True)
def bound_server() -> None:
    """Drive this file's own server copy (loaded once; no other test file
    runs between the tests of this file, so the binding holds for all of
    them)."""
    global server, _own_copy_loaded
    if not _own_copy_loaded:
        server = _load_server()
        _own_copy_loaded = True


WORKER_A = "@alice:example.test"
ROOM = "!taskroom:example.test"

PROJECT_ID = "w2-project"
TASK_ID = "w2-task-01"

SUBMISSION_ID = "sub-w2-0001"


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
        "title": "W2 protocol project",
        "status": "active",
        "tasks": [
            {
                "task_id": task_id,
                "title": "W2 task",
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
        "continuation": {"status": "pending", "delivery_id": "dl-w2-0001"},
    }
    task.update(extra)
    _write_task_meta(workspace, task)
    return task


def _accept(
    workspace: Path,
    *,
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
            "accepted": True,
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


@pytest.fixture
def shared_remote(monkeypatch: pytest.MonkeyPatch, storage: None) -> dict[str, Any]:
    """Two-plane shared-storage model for round-9 regressions: a hidden
    'remote' meta (what shared storage actually holds) plus the local
    meta.json the action reads. _pull_task copies remote -> local
    (mc cp mirror semantics); _sync_task captures local -> remote
    (mc mirror of the whole directory), so a write on a stale local copy
    is observable in the committed bytes."""
    planes: dict[str, Any] = {"remote": None, "committed": None, "pull_ok": True}

    def fake_pull(_arguments: Any, task_id: Any, **_kw: Any) -> bool:
        if not planes["pull_ok"]:
            return False
        if planes["remote"] is not None:
            server._write_json(server._task_state_path(_arguments, str(task_id)), planes["remote"])
        return True

    def fake_sync(_arguments: Any, task_id: Any, **kw: Any) -> bool:
        path = server._task_state_path(_arguments, str(task_id))
        planes["committed"] = server._read_json(path)
        return True

    def fake_commit(_task_id: Any, meta: dict[str, Any], _etag: Any, _team: str = "") -> dict[str, Any]:
        planes["committed"] = meta
        return {"ok": True, "etag": "etag-committed"}

    monkeypatch.setattr(server, "_pull_task", fake_pull)
    monkeypatch.setattr(server, "_sync_task", fake_sync)
    monkeypatch.setattr(server.sync, "_commit_task_meta", fake_commit)
    return planes


def _write_in_progress_task(workspace: Path) -> None:
    _write_project(workspace, task_status="in_progress")
    _write_task_meta(workspace, {
        "task_id": TASK_ID,
        "project_id": PROJECT_ID,
        "status": "in_progress",
        "room_id": ROOM,
        "assigned_to": WORKER_A,
    })


# --- Row 4: r1 without approval record -> approval_required --------------


def test_row4_r1_without_approval_rejected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    _enforce_on(monkeypatch)
    # The review gate passes (a pass record is present); the gate under
    # test here is the r1 approval requirement.
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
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

    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert result["message"] == (
        "r1 task result requires a resolved approval record "
        "before it can be decided"
    )


# --- Row 5: r1 with a resolved approval record -> accepted ---------------


def test_row5_r1_with_approval_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    _enforce_on(monkeypatch)
    # Both W2 gates pass: a pass review record AND a resolved approval
    # record carrying the server-written trusted-authority marker
    # (round 4: resolvedRole="human" — written only by the authorized
    # close path — plus a human channel and a decider account that
    # differs from the assignee) — this row isolates the approval
    # gate's success path.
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
                "resolvedVia": "im_reply",
                "resolvedBy": "human:@luo:example.test",
                "resolveEvidence": {"messageId": "$m1", "note": "approved in room"},
                "resolvedRole": "human",
                "resolvedActor": "human:@luo:example.test",
            }
        ],
    )

    result = _accept(tmp_path)

    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    assert result["accepted"] is True


# --- Row 7: verdict fail -> accept refused --------------------------------


def test_enforce_off_fail_verdict_does_not_block(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    # Switch off: the pre-W2 behaviour, a fail review is advisory only.
    _write_submitted_task(
        tmp_path,
        submitted_by="worker:alice",
        review={
            "verdict": "fail",
            "reviewer": "leader:bob",
            "reviewer_team": "",
            "reviewed_at": "2026-10-29T00:00:00Z",
            "note": "nope",
        },
    )

    result = _accept(tmp_path)

    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"


# --- Blocker 1: a missing / malformed review record refuses acceptance ----


def test_accept_without_review_record_rejected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """A submitted r4 task with NO review record must not be accepted:
    the guard reports review_missing and leaves the task 'submitted'."""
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
    """A review that is not a verdict-bearing record — a bare string, an
    empty dict, or a dict without a verdict — is malformed:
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


# --- Blocker 2: a fail verdict must not block rejection -------------------


# --- Blocker 3: distinct colon-containing identities must not collide -----


def test_account_of_strips_only_the_role_prefix() -> None:
    account_of = server.review._account_of
    # A known role prefix is stripped; the rest — colons included — is
    # the account (Matrix identities @user:server).
    assert account_of("worker:@alice:example.test") == "@alice:example.test"
    assert account_of("critic:@bob:example.test") == "@bob:example.test"
    assert account_of("remote-member:@carol:example.test") == "@carol:example.test"
    assert account_of("unknown:@dave:example.test") == "@dave:example.test"
    # A plain account (no colon) is unchanged.
    assert account_of("alice") == "alice"
    # An actor whose prefix is not a known role is returned unchanged —
    # never split on the last colon ('example.test' collided every
    # example.test account under the old rsplit).
    assert account_of("observer:@alice:example.test") == "observer:@alice:example.test"


# --- Row 10: contracts and constants must not drift -----------------------


def test_row10_contracts_match_constants() -> None:
    contracts_dir = MCP_DIR.parent / "contracts"

    classes = json.loads(
        (contracts_dir / "decision-classes.json").read_text(encoding="utf-8")
    )
    ids = [str(item.get("id") or "") for item in classes["classes"]]
    assert ids == list(constants.DECISION_CLASS_IDS), (
        "decision-classes.json class ids (order) drifted from DECISION_CLASS_IDS"
    )
    assert set(ids) == set(constants.DECISION_CLASS_IDS)

    attention = json.loads(
        (contracts_dir / "attention.json").read_text(encoding="utf-8")
    )
    assert attention["stall_thresholds"]["blocked"] == constants.ATTENTION_STALL_BLOCKED
    assert attention["stall_thresholds"]["frozen"] == constants.ATTENTION_STALL_FROZEN
    assert attention["decision_status"]["default"] == constants.DEFAULT_DECISION_STATUS
    assert list(attention["decision_status"]["values"]) == list(
        constants.DECISION_STATUS_VALUES
    )
    assert attention["switch"]["default"] is False


# --- Round 3/4: approval authority (#1467) ---------------------------------


def test_r3_human_self_approval_does_not_count(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 7: a human approval whose decider account equals the task's
    assignee account -> self-approval never counts; accept still
    returns approval_required."""
    _enforce_on(monkeypatch)
    _write_submitted_task(
        tmp_path,
        decision_class="r1",
        assigned_to="@luo:example.test",
        submitted_by="worker:luo",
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
                "resolvedVia": "im_reply",
                "resolvedBy": "human:@luo:example.test",
                "resolveEvidence": {"messageId": "$m1", "note": "approved"},
                "resolvedRole": "human",
                "resolvedActor": "human:@luo:example.test",
            }
        ],
    )

    result = _accept(tmp_path)
    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert _task_meta(tmp_path)["status"] == "submitted"


def test_r3_human_approval_from_distinct_account_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Case 8: critic pass + a human approval from an account that
    differs from the assignee -> accepted (completed)."""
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


def test_node_approval_requires_current_submission_and_positive_decision() -> None:
    has = server.review._has_approval_record
    record = {"kind": "approval", "submissionId": "v2", "decision": "approved",
              "resolved": True, "resolvedRole": "human", "resolvedActor": "human:alice", "resolvedVia": "task_api"}
    task = {"submission_id": "v2", "attention": [record]}
    assert has(task, "bob")
    assert not has(task, "alice")
    assert not has({**task, "submission_id": "v3"})
    assert not has({"attention": [record]})
    task["attention"].append({**record, "submissionId": "v1"})
    task["attention"].append({k: v for k, v in {**record, "resolvedVia": "dashboard"}.items() if k != "submissionId"})
    for choice in ("rejected", "pending", ""):
        record["decision"] = choice
        assert not has(task)


def test_r3_record_counting_matrix() -> None:
    """The r1 gate's record counting, pinned at unit level: the
    trusted-authority marker (the server-written resolvedRole="human" —
    never inferred from the decider strings), the human channel set, the
    server-written decider (resolvedActor ONLY — resolvedBy is display
    provenance and never decides; a record without the marker is not an
    approval, #1467 round 8), and the self-approval exclusion
    (canonicalized: the MXID localpart and the runtimeName of the same
    member are the same identity)."""
    has = server.review._has_approval_record

    def record(**overrides: Any) -> dict[str, Any]:
        base: dict[str, Any] = {
            "kind": "approval",
            "resolved": True,
            "resolvedRole": "human",
            "resolvedVia": "im_reply",
            "resolvedBy": "human:@luo:example.test",
            "resolvedActor": "human:@luo:example.test",
        }
        base.update(overrides)
        return base

    # A human-channel close with the trusted marker and a server-written
    # decider account counts — on any human channel.
    assert has({"attention": [record()]}) is True
    assert has({"attention": [record(resolvedVia="im_command")]}) is True
    assert has({"attention": [record(resolvedVia="dashboard")]}) is True
    # Never on an agent channel, when unresolved, or for another kind.
    assert has({"attention": [record(resolvedVia="tool")]}) is False
    assert has({"attention": [record(resolvedVia="api")]}) is False
    assert has({"attention": [record(resolved=False)]}) is False
    assert has({"attention": [record(kind="decision")]}) is False
    # The marker is the authority: a wrong, empty, or missing
    # resolvedRole never counts, whatever the decider strings claim.
    assert has({"attention": [record(resolvedRole="worker")]}) is False
    assert has({"attention": [record(resolvedRole="")]}) is False
    stripped = {k: v for k, v in record().items() if k != "resolvedRole"}
    assert has({"attention": [stripped]}) is False
    # The decider is the server-written resolvedActor ONLY (#1467
    # round 8): a record without it is not an approval — fail closed —
    # whatever its display fields claim (resolvedBy never decides).
    by_only = {k: v for k, v in record().items() if k != "resolvedActor"}
    assert has({"attention": [by_only]}) is False
    # A decider without an account (a bare "human" claim, or empty)
    # never counts, even with the marker.
    assert has({"attention": [record(resolvedActor="human")]}) is False
    assert has({"attention": [record(resolvedActor="")]}) is False
    # Self-approval (decider account == submitter account) never
    # counts — canonicalized one way on both sides, so the MXID
    # localpart and the runtimeName of the same member are the same
    # identity (and a distinct account, in either spelling, still
    # counts).
    assert has({"attention": [record()]}, submitter_account="@luo:example.test") is False
    assert has({"attention": [record()]}, submitter_account="luo") is False
    assert has({"attention": [record(resolvedActor="human:luo")]},
               submitter_account="@luo:example.test") is False
    assert has({"attention": [record()]}, submitter_account="@alice:example.test") is True
    assert has({"attention": [record()]}, submitter_account="alice") is True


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


def test_r6_runtime_identity_resolution_order(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The resolution order of _runtime_identity (unit level): the
    AGENTTEAMS_WORKER_NAME env override first, then member.name,
    member.runtimeName, the matrixUserId localpart; normalized (strip,
    lowercase); '' when unknown."""
    assert server._runtime_identity() == ""

    # The env override wins, normalized.
    monkeypatch.setenv("AGENTTEAMS_WORKER_NAME", "  Dsh-Worker-A ")
    assert server._runtime_identity() == "dsh-worker-a"

    def config_path(member: dict[str, Any], name: str) -> Path:
        path = tmp_path / name
        path.write_text(json.dumps({"member": member}), encoding="utf-8")
        return path

    monkeypatch.delenv("AGENTTEAMS_WORKER_NAME")
    # member.name first.
    monkeypatch.setenv(
        "TEAMHARNESS_RUNTIME_CONFIG",
        str(config_path({"name": "Cfg-Name", "runtimeName": "rt"}, "cfg1.json")),
    )
    assert server._runtime_identity() == "cfg-name"
    # ...then runtimeName (stripped), then the matrixUserId localpart.
    monkeypatch.setenv(
        "TEAMHARNESS_RUNTIME_CONFIG",
        str(config_path({"runtimeName": "  Rt-Name "}, "cfg2.json")),
    )
    assert server._runtime_identity() == "rt-name"
    monkeypatch.setenv(
        "TEAMHARNESS_RUNTIME_CONFIG",
        str(config_path({"matrixUserId": "@User.X:matrix.local"}, "cfg3.json")),
    )
    assert server._runtime_identity() == "user.x"
    # An empty member block stays unknown.
    monkeypatch.setenv("TEAMHARNESS_RUNTIME_CONFIG", str(config_path({}, "cfg4.json")))
    assert server._runtime_identity() == ""


# --- Round 8 (#1467): the trusted decider ----------------------------------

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


def test_r8_display_field_never_decides(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """The maintainer's pair: a human runtime role is configured for
    the SAME identity as the submitter — the server wrote
    resolvedActor='human:worker' from the trusted runtime member.
    Changing ONLY the caller-written display field (resolvedBy) must
    not change the decision: the trusted decider is the submitter, so
    self-approval holds in both spellings, the r1 acceptance stays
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


def test_r8_distinct_human_decider_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """A GENUINELY different human: the server-written decider
    (resolvedActor='human:other') differs from the submitter's
    identity in both spellings -> the r1 acceptance succeeds and the
    task is persisted as completed."""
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


def test_r8_mxid_localpart_equals_runtimename(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """One canonicalization on both sides of the comparison: the MXID
    localpart and the runtimeName of the same member are the same
    identity, so self-approval is refused in BOTH spellings — decider
    'human:@worker:review.test' against the task account 'worker', and
    the reverse, decider 'human:worker' against '@worker:review.test'.
    (The display field carries an unrelated human's spelling in both:
    only the server-written decider is compared.)"""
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


def test_r8_missing_server_marker_fails_closed(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, storage: None
) -> None:
    """Fail closed: a resolved approval record with the human marker
    role, a human channel, and a human-looking resolvedBy — but NO
    server-written resolvedActor — is not an approval (a record that
    lacks the server marker can never carry authority): the r1
    acceptance stays approval_required."""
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


# --- review_task gate edges -------------------------------------------------


# --- off-switch byte identity for submit and attention ---------------------


# --- Round 9 (#1467): the authoritative task before cross-actor writes ---
#
# The round-9 repro: the leader's local task cache predates the worker's
# stall-escalated decision_status=frozen; a cross-actor write (review /
# cancel / accept) mirrors the WHOLE local directory back to shared
# storage and deletes the frozen state, the approval record and the
# decision_status_history. The guarded entries now load the
# authoritative task first (fail closed on a failed pull), so the write
# lands on the frozen state instead of clobbering it.


def _r9_frozen_record() -> dict[str, Any]:
    """The approval record of the round-9 repro: the worker's approval
    request stalled to the frozen threshold (stall_count 3) and the
    authorized close resolved it — the record a frozen task persists in
    shared storage (same shape as the row-5 / round-8 records)."""
    return {
        "kind": "approval",
        "question": "Approve the result?",
        "attempt": 1,
        "resolved": True,
        "eventId": "$att-approval-1",
        "stall_count": 3,
        "resolvedVia": "im_reply",
        "resolvedBy": "human:@approver:example.test",
        "resolveEvidence": {"messageId": "$m1", "note": "approved in room"},
        "resolvedRole": "human",
        "resolvedActor": "human:@approver:example.test",
    }


def _r9_freeze(task: dict[str, Any]) -> dict[str, Any]:
    """A copy of the task with the round-9 frozen state layered on:
    decision_status=frozen, the approval record, and the
    decision_status_history (open -> blocked -> frozen) exactly as the
    stall chain writes it (transitions._set_decision_status)."""
    frozen = dict(task)
    frozen["decision_status"] = "frozen"
    frozen["attention"] = [_r9_frozen_record()]
    frozen["decision_status_history"] = [
        {
            "ts": "2026-11-01T00:00:00Z",
            "from": "open",
            "to": "blocked",
            "reason": "attention stalled 2 times without an answer",
            "source": "attention:approval",
        },
        {
            "ts": "2026-11-01T00:01:00Z",
            "from": "blocked",
            "to": "frozen",
            "reason": "attention stalled 3 times without an answer",
            "source": "attention:approval",
        },
    ]
    return frozen


def test_r9_accept_preserves_remote_frozen(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """accept_task_result decides a submitted result and writes the task
    meta back (whole directory): the leader's stale submitted cache must
    not clobber the authoritative frozen state. The commit carries the
    terminal node status AND the frozen decision_status with its
    approval record and the pass review the acceptance gate validated
    (the r1 approval gate is out of scope: decision_class reads r4)."""
    _enforce_on(monkeypatch)
    cached = _write_submitted_task(tmp_path, submitted_by="worker:alice")
    frozen = _r9_freeze(cached)
    frozen["review"] = {
        "verdict": "pass",
        "reviewer": "critic:bob",
        "reviewer_team": "",
        "reviewed_at": "2026-10-29T00:00:00Z",
        "note": "looks right",
    }
    shared_remote["remote"] = frozen

    result = _accept(tmp_path)

    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    committed = shared_remote["committed"]
    assert committed is not None
    assert committed["status"] == "completed"
    # The frozen state survived the acceptance write-back.
    assert committed["decision_status"] == "frozen"
    assert committed["attention"] == [_r9_frozen_record()]
    assert committed["decision_status_history"] == frozen["decision_status_history"]
    assert committed["review"]["verdict"] == "pass"


# --- Round 10 (#1467): the authoritative task is resolved regardless of
# the local cache; a fresh workspace must not skip the acceptance gates ---


def _remote_submitted_task(**extra: Any) -> dict[str, Any]:
    """The submitted task as shared storage holds it (a fresh Leader
    workspace has no local copy of it)."""
    task: dict[str, Any] = {
        "task_id": TASK_ID,
        "project_id": PROJECT_ID,
        "status": "submitted",
        "result_status": "SUCCESS",
        "summary": "done",
        "deliverables": [],
        "submission_id": SUBMISSION_ID,
        "submitted_at": "2026-10-29T00:00:00Z",
        "continuation": {"status": "pending", "delivery_id": "dl-w2-0001"},
    }
    task.update(extra)
    return task


def _fresh_workspace_accept(
    tmp_path: Path,
    shared_remote: dict[str, Any],
    **task_extra: Any,
) -> dict[str, Any]:
    """A Leader workspace that has the project but no local Task cache."""
    _write_project(tmp_path, task_status="submitted")
    shared_remote["remote"] = _remote_submitted_task(**task_extra)
    return _accept(tmp_path)


def test_r10_fresh_workspace_accept_without_review_rejected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """The maintainer's round-10 repro: no local Task cache, the task is
    submitted in shared storage, the acceptance carries no review — the
    gate must still fire (review_missing) and nothing is committed."""
    _enforce_on(monkeypatch)

    result = _fresh_workspace_accept(tmp_path, shared_remote)

    assert result["ok"] is False
    assert result["error_code"] == "review_missing"
    assert shared_remote["committed"] is None


def test_r10_fresh_workspace_accept_with_review_accepted(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """The positive control: the same fresh workspace accepts once the
    authoritative task carries a passing review."""
    _enforce_on(monkeypatch)

    result = _fresh_workspace_accept(
        tmp_path,
        shared_remote,
        review={
            "verdict": "pass",
            "reviewer": "critic:bob",
            "reviewer_team": "",
            "reviewed_at": "2026-10-29T00:00:00Z",
            "note": "looks right",
        },
    )

    assert result["ok"] is True
    assert result["nodeStatus"] == "completed"
    assert shared_remote["committed"] is not None


def test_r10_fresh_workspace_r1_requires_approval(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """An r1 task in a fresh workspace still needs the resolved human
    approval record (approval_required), not just the review gate."""
    _enforce_on(monkeypatch)

    result = _fresh_workspace_accept(
        tmp_path,
        shared_remote,
        decision_class="r1",
        review={
            "verdict": "pass",
            "reviewer": "critic:bob",
            "reviewer_team": "",
            "reviewed_at": "2026-10-29T00:00:00Z",
            "note": "looks right",
        },
    )

    assert result["ok"] is False
    assert result["error_code"] == "approval_required"
    assert shared_remote["committed"] is None


def test_r10_fresh_workspace_pull_failure_fails_closed(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """A failed authoritative pull is fail-closed even when the local cache
    is empty: the acceptance must not proceed on unseen state."""
    _enforce_on(monkeypatch)
    _write_project(tmp_path, task_status="submitted")
    shared_remote["pull_ok"] = False

    result = _accept(tmp_path)

    assert result["ok"] is False
    assert "stale local copy" in str(
        result.get("error") or result.get("message") or ""
    )
    assert shared_remote["committed"] is None


def test_r10_legacy_no_task_still_accepts_with_enforcement_off(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """Legacy compatibility: no task anywhere and enforcement off keeps the
    old accept-without-task behaviour."""
    _write_project(tmp_path, task_status="submitted")
    shared_remote["remote"] = None

    # A legacy no-task accept carries no submission identity (there is no
    # submitted result to fence against).
    result = _accept(tmp_path, submission_id="")

    assert result["ok"] is True


def test_r10_legacy_no_task_refused_with_enforcement_on(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, shared_remote: dict[str, Any]
) -> None:
    """Under enforcement the legacy no-task path must not bypass the gates:
    the acceptance is refused (task_not_found) instead of silently ok."""
    _enforce_on(monkeypatch)
    _write_project(tmp_path, task_status="submitted")
    shared_remote["remote"] = None

    result = _accept(tmp_path, submission_id="")

    assert result["ok"] is False
    assert result["error_code"] == "task_not_found"
