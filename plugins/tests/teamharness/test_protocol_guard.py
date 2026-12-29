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
