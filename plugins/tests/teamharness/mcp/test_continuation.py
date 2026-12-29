from __future__ import annotations

import json
from pathlib import Path
import sys
from typing import Any

import pytest


MCP_DIR = Path(__file__).resolve().parents[3] / "teamharness" / "mcp"
if str(MCP_DIR) not in sys.path:
    sys.path.insert(0, str(MCP_DIR))

import server  # noqa: E402


def _tool_payload(name: str, arguments: dict[str, Any]) -> dict[str, Any]:
    call_arguments = dict(arguments)
    if (
        name == "projectflow"
        and call_arguments.get("action") == "accept_task_result"
        and "role" not in call_arguments
    ):
        # Existing accept contract tests exercise a Leader-only operation.
        # Keep that caller identity explicit now that the public boundary
        # enforces it, while individual authorization tests can override it.
        call_arguments["role"] = "leader"
    response = server.call_tool(name, call_arguments)
    return json.loads(response["content"][0]["text"])


def _write_project_and_task(
    workspace: Path,
    *,
    task_status: str = "in_progress",
    project_id: str = "continuation-project",
    task_id: str = "continuation-project-01",
) -> tuple[str, str]:
    project = {
        "project_id": project_id,
        "title": "Continuation contract",
        "status": "active",
        "tasks": [
            {
                "task_id": task_id,
                "title": "Produce a result",
                "assigned_to": "@worker:example.test",
                "depends_on": [],
                "status": task_status,
            }
        ],
        "requester_report": {
            "pending": False,
            "sent_at": "2026-08-13T08:00:00Z",
        },
    }
    task = {
        "task_id": task_id,
        "project_id": project_id,
        "room_id": "!task:example.test",
        "status": task_status,
    }
    server._write_json(workspace / "shared" / "projects" / project_id / "meta.json", project)
    server._write_json(workspace / "shared" / "tasks" / task_id / "meta.json", task)
    return project_id, task_id


def _seed_submission(workspace: Path, task_id: str, *, status: str = "SUCCESS") -> dict[str, Any]:
    """Seed a Project candidate independently of any execution tool."""
    path = workspace / "shared" / "tasks" / task_id / "meta.json"
    task = json.loads(path.read_text())
    task.update(status="submitted", result_status=status, summary="The result is ready.",
                deliverables=[f"shared/tasks/{task_id}/result.md"],
                submitted_at="2026-08-13T08:04:00Z", submission_id="candidate-a",
                continuation={"status": "pending", "delivery_id": "delivery-a"})
    task["result_digest"] = server._task_result_digest(server._task_result_from_meta(task)[0])
    server._write_json(path, task)
    project_path = workspace / "shared" / "projects" / task["project_id"] / "meta.json"
    project = json.loads(project_path.read_text())
    project["tasks"][0]["status"] = "submitted"
    server._write_json(project_path, project)
    return {"task": task}


@pytest.fixture(autouse=True)
def authoritative_project_pull(monkeypatch: pytest.MonkeyPatch) -> None:
    """Keep continuation tests focused on the post-pull state contract.

    Project pull success/failure semantics are covered by
    ``test_pull_project.py``. Every mutating TeamHarness action now performs
    that pull before it reaches the submission and terminal-decision logic.
    """
    monkeypatch.setattr(server, "_pull_project", lambda *_args, **_kwargs: True)


@pytest.fixture(autouse=True)
def authoritative_task_pull(monkeypatch: pytest.MonkeyPatch) -> None:
    """Keep continuation tests focused on the post-pull state contract.

    Task pull success/failure semantics are covered by
    ``test_protocol_guard.py`` (round 9 regressions). The guarded
    cross-actor writes (cancel_task / accept_task_result) now load the
    authoritative task before writing, so every test gets a successful
    pull (the local state is authoritative) unless a test explicitly
    fails the pull to assert the fail-closed path.
    """
    monkeypatch.setattr(server, "_pull_task", lambda *_args, **_kwargs: True)


@pytest.fixture
def successful_side_effects(monkeypatch: pytest.MonkeyPatch) -> dict[str, list[Any]]:
    calls: dict[str, list[Any]] = {"publish": [], "sync": [], "project_sync": []}

    def publish(*args: Any, **kwargs: Any) -> list[dict[str, str]]:
        calls["publish"].append((args, kwargs))
        return [{"status": "published", "eventId": "$artifact"}]

    def sync(*args: Any, **kwargs: Any) -> bool:
        calls["sync"].append((args, kwargs))
        return True

    def project_sync(*args: Any, **kwargs: Any) -> bool:
        calls["project_sync"].append((args, kwargs))
        return True

    monkeypatch.setattr(server, "_publish_project_artifacts", publish)
    monkeypatch.setattr(server, "_sync_task", sync)
    monkeypatch.setattr(server, "_sync_project", project_sync)
    return calls


def test_accept_validates_submission_id_and_resolves_task_fence(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    submission_id = submitted["task"]["submission_id"]
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    before_wrong_id = project_path.read_bytes()

    wrong_id = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": "a-different-submission",
                "resultStatus": "SUCCESS",
                "summary": "The result is ready.",
            },
        },
    )
    assert wrong_id["ok"] is False
    assert "submissionId does not match" in wrong_id["error"]
    assert project_path.read_bytes() == before_wrong_id

    accepted = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submission_id,
                "resultStatus": "SUCCESS",
                "summary": "The result is ready.",
            },
        },
    )

    assert accepted["ok"] is True
    assert accepted["submissionId"] == submission_id
    assert accepted["task"]["status"] == "completed"
    assert accepted["task"]["continuation"]["status"] == "resolved"
    task = json.loads(
        (tmp_path / "shared" / "tasks" / task_id / "meta.json").read_text(encoding="utf-8")
    )
    assert task["status"] == "completed"
    assert task["continuation"]["status"] == "resolved"
    assert task["continuation"]["delivery_id"] == submitted["task"]["continuation"]["delivery_id"]
    assert task["submission_id"] == submission_id
    assert task["continuation"]["resolution"] == "completed"
    assert task["continuation"]["resolved_at"].endswith("Z")


def test_repeated_accept_same_decision_is_noop_and_conflicting_decision_is_rejected(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    submission_id = submitted["task"]["submission_id"]
    accept_payload = {
        "projectId": project_id,
        "taskId": task_id,
        "submissionId": submission_id,
        "resultStatus": "SUCCESS",
        "summary": "The result is ready.",
    }
    first = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": accept_payload,
        },
    )
    assert first["ok"] is True
    marked = _tool_payload(
        "projectflow",
        {
            "action": "mark_requester_report_sent",
            "workspaceDir": str(tmp_path),
            "payload": {"projectId": project_id, "sentAt": "2026-08-13T09:00:00Z"},
        },
    )
    assert marked["ok"] is True
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    before_retry_project = project_path.read_bytes()
    before_retry_task = task_path.read_bytes()

    retried = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {**accept_payload, "summary": "A retry must not replace the first report."},
        },
    )
    assert retried["ok"] is True
    assert retried["reused"] is True
    assert retried["publishedArtifacts"] == []
    assert retried["project"]["requester_report"] == {
        "pending": False,
        "reason": "task_result_accepted",
        "report_path": f"shared/projects/{project_id}/result.md",
        "result_status": "SUCCESS",
        "sent_at": "2026-08-13T09:00:00Z",
        "summary": "The result is ready.",
        "task_id": task_id,
    }
    assert project_path.read_bytes() == before_retry_project
    assert task_path.read_bytes() == before_retry_task
    assert len(successful_side_effects["sync"]) == 2  # first accept, retry repair

    conflict = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                **accept_payload,
                "accepted": False,
            },
        },
    )
    assert conflict["ok"] is False
    assert "already decided as completed" in conflict["error"]
    assert project_path.read_bytes() == before_retry_project
    assert task_path.read_bytes() == before_retry_task


def test_repeated_accept_repairs_a_missing_task_fence_without_reopening_report(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    submission_id = submitted["task"]["submission_id"]
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    project = json.loads(project_path.read_text(encoding="utf-8"))
    project["tasks"][0]["status"] = "completed"
    project["requester_report"] = {
        "pending": False,
        "sent_at": "2026-08-13T09:00:00Z",
        "task_id": task_id,
        "reason": "task_result_accepted",
    }
    server._write_json(project_path, project)
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    stale_task = json.loads(task_path.read_text(encoding="utf-8"))
    assert stale_task["status"] == "submitted"
    assert stale_task["continuation"]["status"] == "pending"
    original_resolved_at = "2026-08-13T08:59:00Z"
    stale_task["continuation"].update(
        {
            "status": "resolved",
            "resolution": "completed",
            "resolved_at": original_resolved_at,
        }
    )
    server._write_json(task_path, stale_task)

    repaired = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submission_id,
                "resultStatus": "SUCCESS",
                "summary": "This retry repairs only the task fence.",
            },
        },
    )

    assert repaired["ok"] is True
    assert repaired["reused"] is True
    assert repaired["repairedTaskFence"] is True
    assert repaired["synced"] is True
    repaired_task = json.loads(task_path.read_text(encoding="utf-8"))
    assert repaired_task["status"] == "completed"
    assert repaired_task["continuation"]["status"] == "resolved"
    assert repaired_task["continuation"]["resolved_at"] == original_resolved_at
    assert repaired["project"]["requester_report"] == project["requester_report"]
    assert repaired["publishedArtifacts"] == []


def test_accept_retry_repairs_plan_after_meta_write_succeeds(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    project_dir = tmp_path / "shared" / "projects" / project_id
    plan_path = project_dir / "plan.md"
    server._write_project_plan(project_dir, json.loads((project_dir / "meta.json").read_text(encoding="utf-8")))
    before_plan = plan_path.read_bytes()
    real_write_plan = server._write_project_plan
    plan_attempts = 0

    def fail_first_plan_write(*args: Any, **kwargs: Any) -> None:
        nonlocal plan_attempts
        plan_attempts += 1
        if plan_attempts == 1:
            raise OSError("forced plan write failure")
        real_write_plan(*args, **kwargs)

    monkeypatch.setattr(server, "_write_project_plan", fail_first_plan_write)
    arguments = {
        "action": "accept_task_result",
        "workspaceDir": str(tmp_path),
        "payload": {
            "projectId": project_id,
            "taskId": task_id,
            "submissionId": submitted["task"]["submission_id"],
            "resultStatus": "SUCCESS",
            "summary": "Accepted once.",
        },
    }

    first = _tool_payload("projectflow", arguments)
    committed_project = json.loads((project_dir / "meta.json").read_text(encoding="utf-8"))

    assert first["ok"] is False
    assert first["retryable"] is True
    assert first["statePersisted"] is True
    assert committed_project["tasks"][0]["status"] == "completed"
    assert plan_path.read_bytes() == before_plan

    retried = _tool_payload("projectflow", arguments)
    repaired_plan = plan_path.read_text(encoding="utf-8")

    assert retried["ok"] is True
    assert retried["reused"] is True
    assert "status: completed" in repaired_plan
    assert plan_attempts == 2


def test_legacy_accept_without_task_meta_remains_supported(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id = "legacy-project"
    task_id = "legacy-project-01"
    project = {
        "project_id": project_id,
        "title": "Legacy plan-only project",
        "status": "active",
        "tasks": [{"task_id": task_id, "status": "planned"}],
    }
    server._write_json(tmp_path / "shared" / "projects" / project_id / "meta.json", project)

    accepted = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "resultStatus": "SUCCESS",
                "summary": "Accepted through the legacy plan-only path.",
            },
        },
    )

    assert accepted["ok"] is True
    assert accepted["submissionId"] is None
    assert accepted["nodeStatus"] == "completed"
    assert accepted["task"] is None
    assert "synced" not in accepted
    assert not (tmp_path / "shared" / "tasks" / task_id / "meta.json").exists()
    assert successful_side_effects["sync"] == []


def test_accept_retry_repairs_failed_task_meta_sync_without_reopening_report(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    submission_id = submitted["task"]["submission_id"]
    sync_outcomes = iter((False, True))
    monkeypatch.setattr(server, "_sync_task", lambda *_args, **_kwargs: next(sync_outcomes))
    payload = {
        "projectId": project_id,
        "taskId": task_id,
        "submissionId": submission_id,
        "resultStatus": "SUCCESS",
        "summary": "Accepted once.",
        "publishArtifacts": True,
    }

    first = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": payload,
        },
    )
    assert first["ok"] is False
    assert first["retryable"] is True
    assert first["statePersisted"] is True
    assert first["synced"] is False
    assert "notificationNeeded" not in first
    assert len(successful_side_effects["publish"]) == 0
    marked = _tool_payload(
        "projectflow",
        {
            "action": "mark_requester_report_sent",
            "workspaceDir": str(tmp_path),
            "payload": {"projectId": project_id, "sentAt": "2026-08-13T09:00:00Z"},
        },
    )
    report_after_send = marked["project"]["requester_report"]

    retried = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": payload,
        },
    )

    assert retried["ok"] is True
    assert retried["reused"] is True
    assert retried["repairedTaskFence"] is False
    assert retried["synced"] is True
    assert retried["project"]["requester_report"] == report_after_send
    assert retried["publishedArtifacts"] == []
    assert len(successful_side_effects["publish"]) == 0


def test_accept_sync_failure_is_retryable_without_reopening_side_effects(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    submission_id = submitted["task"]["submission_id"]
    outcomes = iter((False, True))
    monkeypatch.setattr(server, "_sync_task", lambda *_args, **_kwargs: next(outcomes))
    arguments = {
        "action": "accept_task_result",
        "workspaceDir": str(tmp_path),
        "payload": {
            "projectId": project_id,
            "taskId": task_id,
            "submissionId": submission_id,
            "resultStatus": "SUCCESS",
            "summary": "Accepted once.",
        },
    }

    first = _tool_payload("projectflow", arguments)
    assert first["ok"] is False
    assert first["retryable"] is True
    assert first["statePersisted"] is True
    assert first["synced"] is False
    assert "notificationNeeded" not in first
    assert first["publishedArtifacts"] == []

    retried = _tool_payload("projectflow", arguments)
    assert retried["ok"] is True
    assert retried["reused"] is True
    assert retried["synced"] is True
    assert retried["publishedArtifacts"] == []


@pytest.mark.parametrize("task_status", ["assigned", "in_progress"])
def test_accept_requires_an_existing_task_meta_to_be_submitted(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
    task_status: str,
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path, task_status=task_status)
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    before_project = project_path.read_bytes()
    before_task = task_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "resultStatus": "SUCCESS",
                "summary": "There is no submitted result to accept.",
            },
        },
    )

    assert rejected["ok"] is False
    assert f"requires submitted task state, got {task_status}" in rejected["error"]
    assert project_path.read_bytes() == before_project
    assert task_path.read_bytes() == before_task
    assert successful_side_effects["publish"] == []
    assert successful_side_effects["sync"] == []


@pytest.mark.parametrize(
    ("mutate_task", "expected_error"),
    [
        (lambda task: task.pop("submission_id"), "requires a submission identity"),
        (lambda task: task.__setitem__("result_status", "UNKNOWN"), "invalid result status: UNKNOWN"),
        (lambda task: task.__setitem__("summary", ""), "missing result summary"),
    ],
    ids=("missing-submission-id", "invalid-result-status", "missing-summary"),
)
def test_accept_rejects_an_invalid_persisted_submission_without_mutation(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
    mutate_task: Any,
    expected_error: str,
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    task = json.loads(task_path.read_text(encoding="utf-8"))
    mutate_task(task)
    server._write_json(task_path, task)
    before_project = project_path.read_bytes()
    before_task = task_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submitted["task"]["submission_id"],
                "resultStatus": "SUCCESS",
                "summary": "Do not accept corrupt persisted state.",
            },
        },
    )

    assert rejected["ok"] is False
    assert expected_error in rejected["error"]
    assert project_path.read_bytes() == before_project
    assert task_path.read_bytes() == before_task
    assert len(successful_side_effects["publish"]) == 0
    assert len(successful_side_effects["sync"]) == 0


def test_accept_rejects_result_status_mismatch_without_mutation(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id, status="BLOCKED")
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    before_project = project_path.read_bytes()
    before_task = task_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submitted["task"]["submission_id"],
                "resultStatus": "SUCCESS",
                "summary": "Do not reinterpret the submitted result.",
            },
        },
    )

    assert rejected["ok"] is False
    assert "resultStatus does not match the submitted task result" in rejected["error"]
    assert project_path.read_bytes() == before_project
    assert task_path.read_bytes() == before_task
    assert len(successful_side_effects["publish"]) == 0
    assert len(successful_side_effects["sync"]) == 0


@pytest.mark.parametrize(
    ("field", "replacement"),
    [
        ("summary", "A different but still valid summary."),
        ("deliverables", ["shared/tasks/continuation-project-01/other.txt"]),
    ],
)
def test_accept_rejects_a_valid_but_tampered_persisted_result_before_any_write(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
    field: str,
    replacement: Any,
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    task = json.loads(task_path.read_text(encoding="utf-8"))
    task[field] = replacement
    server._write_json(task_path, task)
    before_project = project_path.read_bytes()
    before_task = task_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submitted["task"]["submission_id"],
                "resultStatus": "SUCCESS",
                "summary": "Do not accept a result whose content identity changed.",
            },
        },
    )

    assert rejected["ok"] is False
    assert "result digest does not match" in rejected["error"]
    assert project_path.read_bytes() == before_project
    assert task_path.read_bytes() == before_task
    assert len(successful_side_effects["publish"]) == 0
    assert len(successful_side_effects["sync"]) == 0


def test_trusted_leader_role_can_accept_without_an_argument_role(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    monkeypatch.setenv("AGENTTEAMS_AGENT_ROLE", "leader")

    accepted = _tool_payload(
        "projectflow",
        {
            "role": "worker",
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submitted["task"]["submission_id"],
                "resultStatus": "SUCCESS",
                "summary": "The trusted leader accepts the result.",
            },
        },
    )

    assert accepted["ok"] is True
    assert accepted["nodeStatus"] == "completed"


def test_accept_migrates_legacy_submitted_task_without_a_requested_identity(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    _seed_submission(tmp_path, task_id)
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    legacy = json.loads(task_path.read_text(encoding="utf-8"))
    legacy.pop("submission_id")
    legacy.pop("submitted_at")
    legacy.pop("result_digest")
    legacy.pop("continuation")
    server._write_json(task_path, legacy)

    accepted = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "resultStatus": "SUCCESS",
                "summary": "Accept the legacy persisted result.",
            },
        },
    )

    assert accepted["ok"] is True
    assert accepted["submissionId"]
    migrated = accepted["task"]
    assert migrated["submission_id"] == accepted["submissionId"]
    assert migrated["submitted_at"].endswith("Z")
    assert migrated["result_digest"] == server._task_result_digest(server._submission_result(migrated))
    assert migrated["status"] == "completed"
    assert migrated["continuation"]["status"] == "resolved"
    assert migrated["continuation"]["resolution"] == "completed"
    assert migrated["continuation"]["resolved_at"].endswith("Z")


def test_legacy_accept_project_write_failure_reports_the_migrated_identity_as_persisted(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    _seed_submission(tmp_path, task_id)
    task_path = tmp_path / "shared" / "tasks" / task_id / "meta.json"
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    legacy = json.loads(task_path.read_text(encoding="utf-8"))
    for key in ("submission_id", "submitted_at", "result_digest", "continuation"):
        legacy.pop(key)
    server._write_json(task_path, legacy)
    real_write_json = server._write_json

    def fail_project_write(path: Path, data: dict[str, Any]) -> None:
        if path == project_path:
            raise OSError("project disk full")
        real_write_json(path, data)

    monkeypatch.setattr(server, "_write_json", fail_project_write)
    result = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "resultStatus": "SUCCESS",
                "summary": "Retry after the project write is repaired.",
            },
        },
    )

    migrated = json.loads(task_path.read_text(encoding="utf-8"))
    assert result["ok"] is False
    assert result["retryable"] is True
    assert result["statePersisted"] is True
    assert migrated["submission_id"]
    assert migrated["continuation"]["status"] == "pending"
    assert json.loads(project_path.read_text(encoding="utf-8"))["tasks"][0]["status"] == "submitted"


def test_accept_task_state_write_failure_reports_the_committed_project_decision(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path)
    submitted = _seed_submission(tmp_path, task_id)
    monkeypatch.setattr(server, "_write_task", lambda *_args, **_kwargs: (_ for _ in ()).throw(OSError("disk full")))

    result = _tool_payload(
        "projectflow",
        {
            "action": "accept_task_result",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "taskId": task_id,
                "submissionId": submitted["task"]["submission_id"],
                "resultStatus": "SUCCESS",
                "summary": "The project decision commits first.",
            },
        },
    )

    persisted_project = json.loads(
        (tmp_path / "shared" / "projects" / project_id / "meta.json").read_text(encoding="utf-8")
    )
    persisted_task = json.loads(
        (tmp_path / "shared" / "tasks" / task_id / "meta.json").read_text(encoding="utf-8")
    )
    assert result["ok"] is False
    assert result["retryable"] is True
    assert result["statePersisted"] is True
    assert result["synced"] is False
    assert persisted_project["tasks"][0]["status"] == "completed"
    assert persisted_task["status"] == "submitted"


@pytest.mark.parametrize("failure_point", ["fsync", "replace"])
def test_state_projection_atomic_write_preserves_the_previous_file_on_failure(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
    failure_point: str,
) -> None:
    state_path = tmp_path / "shared" / "tasks" / "atomic-task" / "meta.json"
    server._write_json(state_path, {"task_id": "atomic-task", "status": "assigned"})
    before = state_path.read_bytes()

    if failure_point == "fsync":
        monkeypatch.setattr(server.os, "fsync", lambda _fd: (_ for _ in ()).throw(OSError("fsync failed")))
    else:
        def fail_replace(source: Path | str, target: Path | str) -> None:
            assert Path(source).parent == Path(target).parent
            raise OSError("replace failed")

        monkeypatch.setattr(server.os, "replace", fail_replace)

    with pytest.raises(OSError, match=failure_point):
        server._write_json(state_path, {"task_id": "atomic-task", "status": "submitted"})

    assert state_path.read_bytes() == before
    assert json.loads(state_path.read_text(encoding="utf-8"))["status"] == "assigned"
    assert list(state_path.parent.glob(".meta.json.*.tmp")) == []


def test_plan_dag_preserves_a_committed_cancellation_decision(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path, task_status="cancelled")
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    project = json.loads(project_path.read_text(encoding="utf-8"))
    project["tasks"][0]["cancellation"] = {
        "submission_id": "submission-1",
        "reason": "obsolete",
        "replacement_task_id": "replacement-1",
        "cancelled_at": "2026-08-18T00:00:00Z",
    }
    server._write_json(project_path, project)

    replanned = _tool_payload(
        "projectflow",
        {
            "role": "leader",
            "action": "plan_dag",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "tasks": [{"taskId": task_id, "title": "Still cancelled"}],
            },
        },
    )

    assert replanned["ok"] is True
    node = replanned["project"]["tasks"][0]
    assert node["status"] == "cancelled"
    assert node["cancellation"] == project["tasks"][0]["cancellation"]


def test_plan_dag_cannot_reopen_a_committed_cancellation_decision(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, task_id = _write_project_and_task(tmp_path, task_status="cancelled")
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    project = json.loads(project_path.read_text(encoding="utf-8"))
    project["tasks"][0]["cancellation"] = {
        "submission_id": "submission-1",
        "reason": "obsolete",
        "cancelled_at": "2026-08-18T00:00:00Z",
    }
    server._write_json(project_path, project)
    before = project_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "role": "leader",
            "action": "plan_dag",
            "workspaceDir": str(tmp_path),
            "payload": {
                "projectId": project_id,
                "tasks": [{"taskId": task_id, "title": "Reopened", "status": "planned"}],
            },
        },
    )

    assert rejected["ok"] is False
    assert "committed cancellation" in rejected["error"]
    assert project_path.read_bytes() == before


def test_plan_dag_cannot_remove_a_committed_cancellation_decision(
    tmp_path: Path,
    successful_side_effects: dict[str, list[Any]],
) -> None:
    project_id, _task_id = _write_project_and_task(tmp_path, task_status="cancelled")
    project_path = tmp_path / "shared" / "projects" / project_id / "meta.json"
    project = json.loads(project_path.read_text(encoding="utf-8"))
    project["tasks"][0]["cancellation"] = {
        "submission_id": "submission-1",
        "reason": "obsolete",
        "cancelled_at": "2026-08-18T00:00:00Z",
    }
    server._write_json(project_path, project)
    before = project_path.read_bytes()

    rejected = _tool_payload(
        "projectflow",
        {
            "role": "leader",
            "action": "plan_dag",
            "workspaceDir": str(tmp_path),
            "payload": {"projectId": project_id, "tasks": []},
        },
    )

    assert rejected["ok"] is False
    assert "committed cancellation" in rejected["error"]
    assert project_path.read_bytes() == before


