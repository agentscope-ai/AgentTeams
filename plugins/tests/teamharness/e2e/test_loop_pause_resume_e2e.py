"""Test Loop readiness and durable pause authority through Project operations."""
from __future__ import annotations

import json
import os
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid
from pathlib import Path
from typing import Any

import pytest

E2E_DIR = Path(__file__).resolve().parent
DRIVER = E2E_DIR / "loop_driver.py"
BASE_URL = os.environ.get("E2E_CONTROLLER_URL", "").strip().rstrip("/")
TOKEN = os.environ.get("E2E_CONTROLLER_TOKEN", "").strip()

# Embedded kube-apiserver (a controller subprocess): the Loop CR is
# created through it, and the role-boundary tokens are its static token
# identities (see the loop-pause-e2e job's restart step).
K8S_API_URL = os.environ.get("E2E_K8S_API_URL", "").strip().rstrip("/")
K8S_CA = os.environ.get("E2E_K8S_CA", "").strip()
K8S_NAMESPACE = os.environ.get("E2E_K8S_NAMESPACE", "").strip()
K8S_TOKEN = os.environ.get("E2E_K8S_TOKEN", "").strip()
WORKER_TOKEN = os.environ.get("E2E_K8S_WORKER_TOKEN", "").strip()
MANAGER_TOKEN = os.environ.get("E2E_K8S_MANAGER_TOKEN", "").strip()

# The k8s helper may only be skipped when these are absent (and then the
# skip says exactly why). The worker/manager tokens are NOT here: the role
# boundary must be exercised, not skipped.
_K8S_SKIP_ENV = {
    "E2E_K8S_API_URL": K8S_API_URL,
    "E2E_K8S_CA": K8S_CA,
    "E2E_K8S_NAMESPACE": K8S_NAMESPACE,
    "E2E_K8S_TOKEN": K8S_TOKEN,
}

_skip_missing: list[str] = []
if not BASE_URL:
    _skip_missing.append("E2E_CONTROLLER_URL")
if os.environ.get("E2E_MINIO", "").strip() != "1":
    _skip_missing.append("E2E_MINIO=1")
_skip_missing += [name for name, value in _K8S_SKIP_ENV.items() if not value]

pytestmark = pytest.mark.skipif(
    bool(_skip_missing),
    reason="e2e needs the loop-pause-e2e job's env; missing: " + ", ".join(_skip_missing),
)


# --- Controller API (stdlib urllib only) ---------------------------------


def _api(
    method: str,
    path: str,
    body: dict[str, Any] | None = None,
    token: str | None = None,
) -> tuple[int, dict[str, Any]]:
    """Controller HTTP call. ``token`` overrides the module admin token —
    the role-boundary checks call with the worker/manager identities."""
    data = json.dumps(body).encode("utf-8") if body is not None else None
    request = urllib.request.Request(BASE_URL + path, data=data, method=method)
    request.add_header("Content-Type", "application/json")
    bearer = TOKEN if token is None else token
    if bearer:
        request.add_header("Authorization", f"Bearer {bearer}")
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            status = response.status
            raw = response.read()
    except urllib.error.HTTPError as exc:
        status = exc.code
        raw = exc.read()
    except Exception as exc:  # URLError / timeout -> the controller is unreachable
        raise AssertionError(f"controller {method} {path} unreachable: {exc}") from exc
    try:
        payload = json.loads(raw.decode("utf-8")) if raw else {}
    except json.JSONDecodeError:
        payload = {"raw": raw.decode("utf-8", errors="replace")}
    return status, payload


# --- embedded kube-apiserver REST (Loop CR) --------------------------------


def _k8s_api(method: str, path: str, body: dict[str, Any], token: str) -> tuple[int, dict[str, Any]]:
    """Raw REST against the embedded kube-apiserver (TLS via the job CA).

    Returns (status, payload) for EVERY HTTP answer — including 401/403 —
    so the caller fails loudly with the exact command evidence. This path
    never skips: the loop-endpoint coverage is only real when the CR was
    created through the apiserver.
    """
    url = K8S_API_URL + path
    data = json.dumps(body).encode("utf-8")
    request = urllib.request.Request(url, data=data, method=method)
    request.add_header("Content-Type", "application/json")
    request.add_header("Authorization", f"Bearer {token}")
    context = ssl.create_default_context(cafile=K8S_CA)
    try:
        with urllib.request.urlopen(request, timeout=30, context=context) as response:
            status, raw = response.status, response.read()
    except urllib.error.HTTPError as exc:
        status, raw = exc.code, exc.read()
    except Exception as exc:  # TLS failure, connection refused, timeout
        raise AssertionError(
            f"k8s apiserver {method} {url} unreachable (token {token[:12]}...): {exc}"
        ) from exc
    try:
        payload = json.loads(raw.decode("utf-8")) if raw else {}
    except json.JSONDecodeError:
        payload = {"raw": raw.decode("utf-8", errors="replace")}
    return status, payload


def _create_loop_cr(name: str, task_id: str) -> None:
    """Create the Loop CR through the embedded apiserver.

    spec.taskID is the anchor task: resolveLoopProject follows
    task meta -> project meta, and only a task with a published TaskMeta
    resolves. The fixture seeds this lookup record before the first pause. teamName is omitted: the
    project is standalone (no team), and a non-empty teamName would make
    the resolution scan only the team-scoped prefix.
    """
    path = f"/apis/agentteams.io/v1beta1/namespaces/{K8S_NAMESPACE}/loops"
    body = {
        "apiVersion": "agentteams.io/v1beta1",
        "kind": "Loop",
        "metadata": {"name": name, "namespace": K8S_NAMESPACE},
        "spec": {"taskID": task_id, "loopType": "event"},
    }
    last = ""
    for _ in range(30):
        status, payload = _k8s_api("POST", path, body, K8S_TOKEN)
        if status == 201:
            return
        text = json.dumps(payload, ensure_ascii=False)
        # The embedded apiserver registers the loops CRD asynchronously at
        # startup (it only awaits workers/teams/humans/managers); until it
        # is established the POST 404s with "no matches for kind". Retry
        # that; fail loudly on anything else — a 401 here is exactly the
        # kind of blocker that must be reported, never skipped.
        if status == 404 and "no matches for kind" in text:
            last = f"CRD not established yet: {text[:300]}"
            time.sleep(1)
            continue
        raise AssertionError(
            "Loop CR create failed — a blocker, not a skip condition. "
            f"equivalent command: curl -sS -X POST --cacert {K8S_CA} "
            f"-H 'Authorization: Bearer <token>' -d "
            f"'{json.dumps(body)}' {K8S_API_URL}{path} -> HTTP {status}: {text}"
        )
    raise AssertionError(f"Loop CRD never became established after 30s: {last}")


# --- durable state (object store via mc) -----------------------------------


def _run_driver(workdir, project_id, action, pause=None, **payload):
    args = [sys.executable, str(DRIVER), "--action", action,
            "--payload", json.dumps({"projectId": project_id, **payload})]
    if pause:
        args.extend(["--pause-loop-before-commit", pause])
    env = {**os.environ, "E2E_WORKSPACE": str(workdir / uuid.uuid4().hex),
           "AGENTTEAMS_AGENT_ROLE": "leader"}
    proc = subprocess.run(args, env=env, capture_output=True, text=True, timeout=300, check=True)
    result = json.loads(proc.stdout)
    assert result.get("ok") is True, result
    return result


@pytest.fixture
def project(tmp_path):
    project_id = "e2e-pause-" + uuid.uuid4().hex[:10]
    loop_name = "e2e-loop-" + uuid.uuid4().hex[:10]
    anchor = project_id + "-anchor"
    status, created = _api("POST", "/api/v1/projects", {
        "project_id": project_id, "title": "Loop readiness", "source": "e2e", "requester": "e2e",
    })
    assert status == 201, created
    tasks = [{"taskId": "A", "title": "first"}, {"taskId": "B", "title": "last", "dependsOn": ["A"]}]
    status, replan = _api("POST", f"/api/v1/projects/{project_id}/replan", {"tasks": tasks})
    assert status == 200 and replan["next"] == ["A"], replan
    _run_driver(tmp_path, project_id, "plan_loop", goal="finish both", stopCondition="done",
                iterationTemplate="round {n}", maxIterations=2, tasks=tasks)

    # Seed only the historical Task-to-Project lookup used by resolveLoopProject.
    # Locate the real project object first. Never overwrite a shared task key.
    config = ["mc", "--config-dir", str(tmp_path / "mc"), "-q"]
    endpoint, access, secret = (os.environ["AGENTTEAMS_FS_" + key] for key in ("ENDPOINT", "ACCESS_KEY", "SECRET_KEY"))
    setup = subprocess.run(config + ["alias", "set", "e2e", endpoint, access, secret], capture_output=True, timeout=60)
    assert setup.returncode == 0, "cannot configure object-store client"
    bucket = "e2e/" + os.environ.get("AGENTTEAMS_FS_BUCKET", "agentteams-storage")
    prefix = os.environ.get("AGENTTEAMS_STORAGE_PREFIX", "").strip("/")
    for root in (bucket + "/" + prefix, bucket):
        key = f"{root}/shared/projects/{project_id}/meta.json"
        if subprocess.run(config + ["stat", key], capture_output=True, timeout=60).returncode == 0:
            break
    else:
        pytest.fail("Project metadata missing from object store")
    anchor_key = f"{root}/shared/tasks/{anchor}/meta.json"
    subprocess.run(config + ["pipe", anchor_key], input=json.dumps({"task_id": anchor, "project_id": project_id}),
                   text=True, timeout=60, check=True)
    try:
        _create_loop_cr(loop_name, anchor)

        def read():
            return json.loads(subprocess.check_output(config + ["cat", key], timeout=60))

        yield project_id, loop_name, read
    finally:
        subprocess.run(config + ["rm", anchor_key], check=True, timeout=60)


def _check_readiness(workdir, project_id, paused):
    status, workflow = _api("GET", f"/api/v1/projects/{project_id}/workflow")
    assert status == 200 and workflow["plan_type"] == "loop", workflow
    expected = [] if paused else ["A"]
    assert workflow["next"] == expected
    snapshot = _run_driver(workdir, project_id, "ready_loop_nodes")
    assert snapshot["paused"] is paused
    assert [node["task_id"] for node in snapshot["readyLoopNodes"]] == expected


@pytest.mark.parametrize("order", ["loop-only", "project-first", "loop-first"])
def test_pause_resume_closed_loop(project, tmp_path, order):
    project_id, loop_name, read = project
    assert MANAGER_TOKEN and WORKER_TOKEN
    loop = f"/api/v1/loops/{loop_name}"
    control = f"/api/v1/projects/{project_id}"
    _check_readiness(tmp_path, project_id, False)
    status, denied = _api("POST", loop + "/pause", {"source": "user"}, token=WORKER_TOKEN)
    assert status == 403 and 'worker "e2e" cannot update loop' in str(denied), denied
    if order == "project-first":
        assert _api("POST", control + "/pause", {"reason": "pause"})[0] == 200
    assert _api("POST", loop + "/pause", {"source": "user"})[0] == 200
    if order == "loop-first":
        assert _api("POST", control + "/pause", {"reason": "pause"})[0] == 200
    if order != "loop-only":
        assert _api("POST", control + "/resume", {}, token=MANAGER_TOKEN)[0] == 200
    assert _api("POST", loop + "/resume", {"source": "project"})[0] == 200
    status, denied = _api("POST", loop + "/resume", {"source": "user"}, token=MANAGER_TOKEN)
    assert status == 403 and "resuming the user pause source requires admin" in str(denied), denied
    meta = read()
    assert meta["status"] == "active" and meta["loop"]["pause_sources"] == ["user"]
    _check_readiness(tmp_path, project_id, True)
    assert _api("POST", loop + "/resume", {"source": "user"})[0] == 200
    assert not read()["loop"].get("pause_sources")
    _check_readiness(tmp_path, project_id, False)


def test_pause_before_meta_commit_survives_conditional_commit(project, tmp_path):
    project_id, loop_name, read = project
    result = _run_driver(tmp_path, project_id, "record_loop_iteration", pause=loop_name,
                         iteration=1, decision="continue", summary="first pass", nextAction="verify")
    injection = result["pause_injection"]
    assert injection["fired"] and injection["status"] == 200
    first, retry = injection["commits"]
    assert first["conflict"] and retry["ok"] and retry["etag"]
    assert result["paused"] and not result["readyLoopNodes"]
    loop = read()["loop"]
    assert loop["pause_sources"] == ["user"] and loop["current_iteration"] == 1
    _check_readiness(tmp_path, project_id, True)
