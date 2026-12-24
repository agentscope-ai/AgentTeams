# -*- coding: utf-8 -*-
"""AGENTTEAMS_HARNESS_WORKSPACE_DIR: per-agent harness root + shared/governance split.

The controller pins each agent's harness workspace root
(``AGENTTEAMS_HARNESS_WORKSPACE_DIR``: ``agents/<name>`` for a worker,
``/root/manager-workspace`` for the manager) instead of deriving it from the
runtime shared dir's parent. Because the shared tree can live elsewhere
(team-scoped ``teams/<team>/shared``, QwenPaw's ``AGENT_WORKSPACE/shared``
symlink), ``_shared_root`` is resolved separately from this root, and the
policy fence hashes the runtime's governance directory (QwenPaw
``$AGENT_WORKSPACE`` / DSH ``$TEAMHARNESS_WORKSPACE``) rather than the root
itself.

These tests pin:
- env precedence for the default workspace root (env > shared parent > runtime);
- `_shared_root` split: explicit workspaceDir > shared env > `<workspace>/shared`,
  including the team-scoped layout;
- `_governance_root` runtime subpaths (QwenPaw layout, DSH layout, OpenClaw
  root fallback), env-beats-divergent-argument, and the legacy arg fallback;
- the dispatch mandate resolving a real governance file (policy_version > 0)
  and blocking a resume after a governance change;
- the fail-open version-0 path with the `policy_warning=governance_absent`
  audit marker when the env is pinned but no governance file exists;
- artifact / filesync local resolution through the shared root.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[2] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402
from mcp.common import paths, refs  # noqa: E402
from mcp.common import paths as mcp_paths  # noqa: E402
from mcp.lifecycle import kernel_adapter, policy_effects  # noqa: E402

ROOM = "!harness-room:example.test"
WORKER = "@alice:example.test"


def _clear_workspace_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for key in (
        "AGENTTEAMS_HARNESS_WORKSPACE_DIR",
        "TEAMHARNESS_SHARED_DIR",
        "AGENTTEAMS_SHARED_DIR",
        "AGENT_WORKSPACE",
        "TEAMHARNESS_WORKSPACE",
        "QWENPAW_WORKING_DIR",
        "COPAW_WORKING_DIR",
        "AGENTTEAMS_AGENT_ROLE",
        "AGENTTEAMS_WORKER_ROLE",
    ):
        monkeypatch.delenv(key, raising=False)


@pytest.fixture
def workspace_env(monkeypatch: pytest.MonkeyPatch) -> None:
    _clear_workspace_env(monkeypatch)


@pytest.fixture
def qwenpaw_layout(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> dict[str, Path]:
    """QwenPaw shape: harness root with the agent workspace + shared symlink."""
    _clear_workspace_env(monkeypatch)
    harness = tmp_path / "agents" / "alice"
    shared = tmp_path / "teams" / "t1" / "shared"
    team_root = shared.parent
    agent_workspace = harness / ".qwenpaw" / "workspaces" / "default"
    agent_workspace.mkdir(parents=True)
    shared.mkdir(parents=True)
    (agent_workspace / "shared").symlink_to(shared, target_is_directory=True)
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", str(harness))
    monkeypatch.setenv("TEAMHARNESS_SHARED_DIR", str(shared))
    return {
        "harness": harness,
        "shared": shared,
        "team_root": team_root,
        "agent_workspace": agent_workspace,
    }


# ---------------------------------------------------------------------------
# default workspace root precedence
# ---------------------------------------------------------------------------


def test_default_workspace_dir_prefers_harness_env(tmp_path: Path, workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    harness = tmp_path / "agents" / "alice"
    shared = tmp_path / "teams" / "t1" / "shared"
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", str(harness))
    monkeypatch.setenv("TEAMHARNESS_SHARED_DIR", str(shared))
    monkeypatch.setenv("QWENPAW_WORKING_DIR", str(tmp_path / "working"))

    assert paths._default_workspace_dir() == str(harness)
    assert paths._workspace_dir({}) == harness


def test_workspace_dir_argument_still_wins_over_harness_env(tmp_path: Path, workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    harness = tmp_path / "agents" / "alice"
    argument = tmp_path / "explicit"
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", str(harness))

    assert paths._workspace_dir({"workspaceDir": str(argument)}) == argument
    assert paths._optional_workspace_dir({"workspaceDir": str(argument)}) == argument


def test_fallback_to_shared_dir_parent_when_harness_env_unset(workspace_env: None, monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    shared = tmp_path / "teams" / "demo-team" / "shared"
    monkeypatch.setenv("AGENTTEAMS_SHARED_DIR", str(shared))

    assert paths._default_workspace_dir() == str(shared.parent)


def test_fallback_to_runtime_working_dir_when_no_env(workspace_env: None, monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    working = tmp_path / ".qwenpaw"
    monkeypatch.setenv("QWENPAW_WORKING_DIR", str(working))

    assert paths._default_workspace_dir() == str(working / "workspaces" / "default")

    monkeypatch.delenv("QWENPAW_WORKING_DIR")
    copaw = tmp_path / ".copaw"
    monkeypatch.setenv("COPAW_WORKING_DIR", str(copaw))
    assert paths._default_workspace_dir() == str(copaw / "workspaces" / "default")


def test_whitespace_harness_env_is_a_noop(workspace_env: None, monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    shared = tmp_path / "shared"
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", "   ")
    monkeypatch.setenv("TEAMHARNESS_SHARED_DIR", str(shared))

    # An empty/whitespace override must not shadow the legacy chain.
    assert paths._default_workspace_dir() == str(shared.parent)


# ---------------------------------------------------------------------------
# shared root split (team-scoped shared stays the real shared tree)
# ---------------------------------------------------------------------------


def test_shared_root_uses_team_scoped_env_when_no_argument(qwenpaw_layout: dict[str, Path]) -> None:
    shared = qwenpaw_layout["shared"]
    harness = qwenpaw_layout["harness"]

    assert paths._shared_root({}) == shared
    # The harness root is per-agent; tasks/projects still live under the
    # team-scoped shared tree (teams/<team>/shared/tasks|projects).
    task_dir = paths._task_dir({}, "T-1")
    project_dir = paths._project_dir({}, "P-1")
    assert task_dir == shared / "tasks" / "T-1"
    assert project_dir == shared / "projects" / "P-1"
    # ...and the shared symlink under the QwenPaw agent workspace resolves
    # to the same files.
    assert (harness / ".qwenpaw" / "workspaces" / "default" / "shared").resolve() == shared.resolve()


def test_shared_root_argument_cases(qwenpaw_layout: dict[str, Path], tmp_path: Path) -> None:
    shared = qwenpaw_layout["shared"]
    harness = qwenpaw_layout["harness"]
    team_root = qwenpaw_layout["team_root"]

    # A caller passing the pinned harness root resolves the runtime shared env.
    assert paths._shared_root({"workspaceDir": str(harness)}) == shared
    # A caller passing the team root keeps the historical <arg>/shared shape.
    assert paths._shared_root({"workspaceDir": str(team_root)}) == shared
    # A self-contained explicit workspace keeps <workspaceDir>/shared even
    # when a stale shared env is present (test_review_context shape).
    other = tmp_path / "other-workspace"
    assert paths._shared_root({"workspaceDir": str(other)}) == other / "shared"


def test_shared_root_falls_back_to_workspace_shared(qwenpaw_layout: dict[str, Path], monkeypatch: pytest.MonkeyPatch) -> None:
    harness = qwenpaw_layout["harness"]
    monkeypatch.delenv("TEAMHARNESS_SHARED_DIR", raising=False)
    monkeypatch.delenv("AGENTTEAMS_SHARED_DIR", raising=False)

    assert paths._shared_root({}) == harness / "shared"
    assert paths._task_dir({}, "T-9") == harness / "shared" / "tasks" / "T-9"


# ---------------------------------------------------------------------------
# governance root: runtime-specific subpaths + precedence
# ---------------------------------------------------------------------------


def test_governance_root_qwenpaw_agent_workspace(qwenpaw_layout: dict[str, Path], monkeypatch: pytest.MonkeyPatch) -> None:
    agent_workspace = qwenpaw_layout["agent_workspace"]
    (agent_workspace / "SOUL.md").write_text("soul v1", encoding="utf-8")
    (agent_workspace / "AGENTS.md").write_text("agents v1", encoding="utf-8")

    # AGENT_WORKSPACE is authoritative when the harness process carries it.
    monkeypatch.setenv("AGENT_WORKSPACE", str(agent_workspace))
    assert paths._governance_root({}) == agent_workspace
    assert policy_effects.policy_fingerprint(paths._governance_root({})) == policy_effects.policy_fingerprint(agent_workspace)
    assert policy_effects.policy_fingerprint(paths._governance_root({})) > 0

    # The QwenPaw MCP child may carry QWENPAW_WORKING_DIR without
    # AGENT_WORKSPACE; the runtime subpath still resolves.
    monkeypatch.delenv("AGENT_WORKSPACE")
    monkeypatch.setenv("QWENPAW_WORKING_DIR", str(agent_workspace.parent.parent))
    assert paths._governance_root({}) == agent_workspace
    assert policy_effects.policy_fingerprint(paths._governance_root({})) > 0

    # No runtime workspace env at all: the QwenPaw layout directory is found
    # under the pinned harness root.
    monkeypatch.delenv("QWENPAW_WORKING_DIR")
    assert paths._governance_root({}) == agent_workspace
    assert policy_effects.policy_fingerprint(paths._governance_root({})) > 0


def test_governance_root_dsh_teamharness_workspace(tmp_path: Path, workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    harness = tmp_path / "agents" / "dsh-worker"
    workspace = harness / "workspace"
    workspace.mkdir(parents=True)
    (workspace / "SOUL.md").write_text("dsh soul", encoding="utf-8")
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", str(harness))
    monkeypatch.setenv("TEAMHARNESS_WORKSPACE", str(workspace))

    assert paths._governance_root({}) == workspace
    assert policy_effects.policy_fingerprint(paths._governance_root({})) > 0


def test_governance_root_openclaw_harness_root_fallback(tmp_path: Path, workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    harness = tmp_path / "agents" / "claw"
    harness.mkdir(parents=True)
    (harness / "SOUL.md").write_text("claw soul", encoding="utf-8")
    (harness / "AGENTS.md").write_text("claw agents", encoding="utf-8")
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", str(harness))

    assert paths._governance_root({}) == harness
    assert policy_effects.policy_fingerprint(paths._governance_root({})) == policy_effects.policy_fingerprint(harness)
    assert policy_effects.policy_fingerprint(paths._governance_root({})) > 0


def test_governance_root_env_beats_divergent_workspace_argument(qwenpaw_layout: dict[str, Path], monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]) -> None:
    agent_workspace = qwenpaw_layout["agent_workspace"]
    (agent_workspace / "SOUL.md").write_text("soul v1", encoding="utf-8")
    team_root = qwenpaw_layout["team_root"]

    # A stale argument (team root / FS root) cannot silence the pinned fence.
    assert paths._governance_root({"workspaceDir": str(team_root)}) == agent_workspace
    err = capsys.readouterr().err
    assert "ignored for the policy fence" in err

    # When the argument equals the pinned harness root, no warning and the
    # runtime governance root still resolves.
    assert paths._governance_root({"workspaceDir": str(qwenpaw_layout["harness"])}) == agent_workspace
    assert capsys.readouterr().err == ""

    # Without the pinned env, the legacy argument meaning is preserved.
    monkeypatch.delenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR")
    assert paths._governance_root({"workspaceDir": str(team_root)}) == team_root


def test_kernel_mandate_workspace_uses_governance_root(qwenpaw_layout: dict[str, Path], monkeypatch: pytest.MonkeyPatch) -> None:
    agent_workspace = qwenpaw_layout["agent_workspace"]
    (agent_workspace / "SOUL.md").write_text("soul v1", encoding="utf-8")
    assert kernel_adapter._mandate_workspace({}) == agent_workspace

    monkeypatch.delenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR")
    explicit = qwenpaw_layout["team_root"]
    assert kernel_adapter._mandate_workspace({"workspaceDir": str(explicit)}) == explicit


# ---------------------------------------------------------------------------
# mandate resolution + fail-open audit marker (file mode, end to end)
# ---------------------------------------------------------------------------


def _write_project(shared: Path, project_id: str, task_id: str) -> None:
    project = {
        "project_id": project_id,
        "title": "Harness workspace project",
        "status": "active",
        "tasks": [
            {
                "task_id": task_id,
                "title": "Do the thing",
                "assigned_to": WORKER,
                "depends_on": [],
                "status": "planned",
            }
        ],
    }
    project_dir = shared / "projects" / project_id
    project_dir.mkdir(parents=True, exist_ok=True)
    (project_dir / "meta.json").write_text(json.dumps(project), encoding="utf-8")


def _read_task_meta(shared: Path, task_id: str) -> dict[str, Any]:
    return json.loads((shared / "tasks" / task_id / "meta.json").read_text(encoding="utf-8"))


def _delegate(project_id: str, task_id: str) -> dict[str, Any]:
    arguments = {
        "role": "leader",
        "action": "delegate_task",
        "payload": {
            "projectId": project_id,
            "taskId": task_id,
            "roomId": ROOM,
            "assignedTo": WORKER,
            "title": "Do the thing",
            "spec": "Do the thing.",
        },
    }
    response = server.call_tool("taskflow", arguments)
    return json.loads(response["content"][0]["text"])


def _ack(task_id: str) -> dict[str, Any]:
    arguments = {
        "role": "worker",
        "action": "ack_task",
        "payload": {"taskId": task_id},
    }
    response = server.call_tool("taskflow", arguments)
    return json.loads(response["content"][0]["text"])


@pytest.fixture
def side_effects(monkeypatch: pytest.MonkeyPatch) -> None:
    # Bind the refs layer to this server copy so the monkeypatches below are
    # visible even when another test module loaded a fresh server copy first.
    refs.bind(vars(server))
    monkeypatch.setenv("AGENTTEAMS_MATRIX_URL", "http://matrix.example.test")
    monkeypatch.setenv("AGENTTEAMS_WORKER_MATRIX_TOKEN", "test-token")
    monkeypatch.setattr(server, "_pull_project", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_pull_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_sync_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_update_project_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *_a, **_k: {"ok": True})
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *_a, **_k: {"sent": True, "eventId": "$evt-harness", "roomId": ROOM, "assignee": WORKER},
    )


def test_mandate_resolves_governance_under_pinned_harness_root(
    qwenpaw_layout: dict[str, Path], side_effects: None, capsys: pytest.CaptureFixture[str]
) -> None:
    shared = qwenpaw_layout["shared"]
    agent_workspace = qwenpaw_layout["agent_workspace"]
    (agent_workspace / "SOUL.md").write_text("governance v1", encoding="utf-8")
    (agent_workspace / "AGENTS.md").write_text("agents v1", encoding="utf-8")
    _write_project(shared, "harness-p", "harness-t")

    delegated = _delegate("harness-p", "harness-t")
    assert delegated["ok"] is True, delegated
    dispatch = delegated["task"]["dispatch"]
    expected = policy_effects.policy_fingerprint(agent_workspace)
    assert expected > 0
    assert dispatch["policy_version"] == expected
    assert "policy_warning" not in dispatch
    assert _read_task_meta(shared, "harness-t")["dispatch"] == dispatch

    # A governance change after dispatch blocks the resume (QwenPaw layout).
    (agent_workspace / "SOUL.md").write_text("governance v2", encoding="utf-8")
    acked = _ack("harness-t")
    assert acked["ok"] is False, acked
    assert "policy" in acked["error"]
    assert _read_task_meta(shared, "harness-t")["status"] == "assigned"

    # A new dispatch under the changed policy anchors to the new version and
    # its own resume is allowed (the fence only blocks stale mandates).
    _write_project(shared, "harness-p2", "harness-t2")
    redelegated = _delegate("harness-p2", "harness-t2")
    assert redelegated["ok"] is True, redelegated
    reanchored = redelegated["task"]["dispatch"]["policy_version"]
    assert reanchored == policy_effects.policy_fingerprint(agent_workspace)
    assert reanchored != expected
    acked = _ack("harness-t2")
    assert acked["ok"] is True, acked
    assert _read_task_meta(shared, "harness-t2")["status"] == "in_progress"
    assert capsys.readouterr().err == ""


def test_same_assignee_redelegate_reanchors_under_pinned_harness_root(
    qwenpaw_layout: dict[str, Path],
    side_effects: None,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Same-assignee re-anchor under the pinned harness workspace.

    The re-anchor resolves the governance root from the pinned harness env
    (not a workspaceDir argument) and writes the repaired residual through
    the env-based shared root, keeping the notification and notifyTxn.
    """
    shared = qwenpaw_layout["shared"]
    agent_workspace = qwenpaw_layout["agent_workspace"]
    (agent_workspace / "SOUL.md").write_text("governance v1", encoding="utf-8")
    _write_project(shared, "harness-reanchor-p", "harness-reanchor-t")
    sends: list[dict[str, Any]] = []
    syncs: list[dict[str, Any]] = []
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *a, **k: sends.append(k) or {
            "sent": True,
            "eventId": "$evt-env-reanchor",
            "roomId": ROOM,
            "assignee": WORKER,
        },
    )
    monkeypatch.setattr(server, "_sync_task", lambda *a, **k: syncs.append(k) or True)

    delegated = _delegate("harness-reanchor-p", "harness-reanchor-t")
    assert delegated["ok"] is True, delegated
    original = _read_task_meta(shared, "harness-reanchor-t")
    txn = original["notifyTxn"]
    event_id = original["eventId"]
    original_version = original["dispatch"]["policy_version"]
    assert original_version == policy_effects.policy_fingerprint(agent_workspace)
    assert len(sends) == 1
    synced_before = len(syncs)

    (agent_workspace / "SOUL.md").write_text("governance v2", encoding="utf-8")
    blocked = _ack("harness-reanchor-t")
    assert blocked["ok"] is False, blocked
    assert "policy" in blocked["error"]

    repaired = _delegate("harness-reanchor-p", "harness-reanchor-t")
    assert repaired["ok"] is True, repaired
    task = _read_task_meta(shared, "harness-reanchor-t")
    current = policy_effects.policy_fingerprint(agent_workspace)
    assert current != original_version
    assert task["dispatch"]["policy_version"] == current
    assert task["notifyTxn"] == txn
    assert task["eventId"] == event_id
    assert task["status"] == "assigned"
    assert len(sends) == 1  # no duplicate notification
    assert len(syncs) == synced_before + 1  # repaired residual was synced

    acked = _ack("harness-reanchor-t")
    assert acked["ok"] is True, acked
    assert _read_task_meta(shared, "harness-reanchor-t")["status"] == "in_progress"


def test_pinned_env_without_governance_warns_and_fails_open(
    qwenpaw_layout: dict[str, Path], side_effects: None, capsys: pytest.CaptureFixture[str]
) -> None:
    shared = qwenpaw_layout["shared"]
    _write_project(shared, "empty-p", "empty-t")

    delegated = _delegate("empty-p", "empty-t")
    assert delegated["ok"] is True, delegated
    dispatch = delegated["task"]["dispatch"]
    assert dispatch["policy_version"] == 0
    assert dispatch["policy_warning"] == "governance_absent"
    assert "policy_version 0" in capsys.readouterr().err

    # Fail-open is kept: the version-0 baseline is never rejected.
    acked = _ack("empty-t")
    assert acked["ok"] is True, acked
    assert _read_task_meta(shared, "empty-t")["status"] == "in_progress"


def test_unpinned_version_zero_has_no_extra_marker(tmp_path: Path, workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    # Legacy/pre-fence path: no pinned env -> version 0 with no warning key.
    shared = tmp_path / "shared"
    workspace = tmp_path
    for key in ("AGENTTEAMS_MATRIX_URL", "AGENTTEAMS_WORKER_MATRIX_TOKEN"):
        monkeypatch.setenv(key, "test")
    monkeypatch.setattr(server, "_pull_project", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_pull_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_sync_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_update_project_task", lambda *_a, **_k: True)
    monkeypatch.setattr(server, "_validate_assignee_membership", lambda *_a, **_k: {"ok": True})
    monkeypatch.setattr(
        server,
        "_send_delegate_notification",
        lambda *_a, **_k: {"sent": True, "eventId": "$evt", "roomId": ROOM, "assignee": WORKER},
    )
    _write_project(shared, "legacy-p", "legacy-t")
    # An explicit workspaceDir keeps the legacy argument meaning.
    arguments = {
        "role": "leader",
        "action": "delegate_task",
        "workspaceDir": str(workspace),
        "payload": {
            "projectId": "legacy-p",
            "taskId": "legacy-t",
            "roomId": ROOM,
            "assignedTo": WORKER,
            "title": "Legacy",
            "spec": "Legacy.",
        },
    }
    response = server.call_tool("taskflow", arguments)
    delegated = json.loads(response["content"][0]["text"])
    assert delegated["ok"] is True, delegated
    dispatch = delegated["task"]["dispatch"]
    assert dispatch["policy_version"] == 0
    assert "policy_warning" not in dispatch


def test_policy_warning_marker_units(workspace_env: None, monkeypatch: pytest.MonkeyPatch) -> None:
    # No pinned env -> no marker, regardless of version.
    assert policy_effects.policy_warning_marker(None, 0) == ""
    monkeypatch.setenv("AGENTTEAMS_HARNESS_WORKSPACE_DIR", "/tmp/harness")
    assert policy_effects.policy_warning_marker(None, 0) == "governance_absent"
    assert policy_effects.policy_warning_marker("/tmp/harness", 0) == "governance_absent"
    assert policy_effects.policy_warning_marker("/tmp/harness", 123) == ""


# ---------------------------------------------------------------------------
# artifact / filesync resolve through the shared root
# ---------------------------------------------------------------------------


def test_filesync_resolves_shared_paths_under_shared_root(qwenpaw_layout: dict[str, Path]) -> None:
    from mcp.artifact.filesync import _resolve_filesync

    shared = qwenpaw_layout["shared"]
    action, normalized, local, remote, is_directory = _resolve_filesync(
        {"action": "stat", "path": "shared/tasks/t1/result.md"}
    )
    assert action == "stat"
    assert normalized == "shared/tasks/t1/result.md"
    assert local == shared / "tasks" / "t1" / "result.md"
    assert remote.endswith("shared/tasks/t1/result.md")
    assert is_directory is False


def test_artifact_path_resolves_through_shared_root(qwenpaw_layout: dict[str, Path]) -> None:
    from mcp.artifact.publish import _resolve_workspace_artifact_path

    shared = qwenpaw_layout["shared"]
    normalized, local = _resolve_workspace_artifact_path(
        {"taskId": "t1"}, "shared/tasks/t1/result.md", "shared/tasks/t1"
    )
    assert normalized == "shared/tasks/t1/result.md"
    assert local == shared / "tasks" / "t1" / "result.md"


# ---------------------------------------------------------------------------
# small helper sanity (path module public surface)
# ---------------------------------------------------------------------------


def test_task_and_project_state_paths_use_shared_root(qwenpaw_layout: dict[str, Path]) -> None:
    shared = qwenpaw_layout["shared"]
    assert mcp_paths._task_state_path({}, "T-1") == shared / "tasks" / "T-1" / "meta.json"
    assert mcp_paths._project_state_path({}, "P-1") == shared / "projects" / "P-1" / "meta.json"
