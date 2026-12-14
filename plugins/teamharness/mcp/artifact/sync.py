# shared task/project state sync and pull (-a2: real module)
from __future__ import annotations

import json
import copy
import os
import stat
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Callable

# Cross-group imports are top-level absolutes (see lifecycle/transitions.py
# note): mcp/ on sys.path keeps one module identity in both load modes.
from mcp.common import refs
from mcp.common.config import _runtime_team_name
from mcp.common.constants import TERMINAL_TASK_STATUSES
from mcp.common.io import _read_json
from mcp.common.payload import _first_text
from mcp.common.paths import _project_dir, _project_state_path, _task_dir, _task_state_path, _task_result_path
from mcp.lifecycle.transitions import _reject_task_transition

# Call-time lookups (common.refs): monkeypatch-sensitive names resolve
# against the bound mcp/server.py namespace at call time.
_filesync = refs.proxy("_filesync")
_write_json = refs.proxy("_write_json")
_write_project_plan = refs.proxy("_write_project_plan")
_write_task = refs.proxy("_write_task")


def _reject_cancelled_submission(
    arguments: dict[str, Any], task_id: str, snapshot: dict[str, Any] | None,
) -> None:
    # A cancelled record may have no continuation at all. Merging the
    # staged submission into it would recreate a pending continuation
    # and replace the Controller's audit entry with the submitter's.
    if snapshot:
        _write_json(_task_state_path(arguments, task_id), snapshot)
    _reject_task_transition(
        "cancelled", "submitted", "submit_task",
        "submit_task cannot update terminal task: cancelled",
        arguments=arguments, task_id=task_id,
    )


def _submission_project_current(
    arguments: dict[str, Any], task_id: str, project_id: str,
) -> bool:
    """CancelTask writes the project first. Its task write can lag or fail."""
    project, error = _remote_meta_snapshot(arguments, f"shared/projects/{project_id}/meta.json")
    if error is not None or not project:
        return False
    if _project_task_cancelled(project, task_id):
        _reject_project_cancellation(arguments, project_id, task_id, project)
    return True


def _project_task_cancelled(project: dict[str, Any], task_id: str) -> bool:
    loop = project.get("loop") if isinstance(project.get("loop"), dict) else {}
    for nodes in (project.get("tasks"), loop.get("tasks")):
        for node in nodes if isinstance(nodes, list) else []:
            if (
                isinstance(node, dict)
                and node.get("task_id") == task_id
                and node.get("status") == "cancelled"
            ):
                return True
    return False


def _reject_project_cancellation(
    arguments: dict[str, Any], project_id: str, task_id: str, project: dict[str, Any],
    *, accepting: bool = False,
) -> None:
    _write_json(_project_state_path(arguments, project_id), project)
    _write_project_plan(_project_dir(arguments, project_id), project)
    current, _ = _remote_meta_snapshot(arguments, f"shared/tasks/{task_id}/meta.json")
    if accepting:
        if current:
            _write_json(_task_state_path(arguments, task_id), current)
        raise ValueError("task result already decided as cancelled")
    _reject_cancelled_submission(arguments, task_id, current)


def _sync_task(
    arguments: dict[str, Any],
    task_id: str,
    exclude: list[str] | None = None,
    result_paths: list[str] | None = None,
    sync_workspace: bool = False,
) -> bool:
    """Push a task's derived files and its meta.json to shared storage,
    commit-safe against a concurrent Controller cancellation (#1471).

    The conflict-bearing object (meta.json) is never written by an
    unguarded push once a remote version exists: every attempt

    1. reads the remote meta ONCE, versioned
       (``_remote_meta_consistent_read``: filesync ``etag`` =
       ``mc stat --json`` -> ``cat`` -> ``etag`` again) — the committed
       body and the commit's version come from the same consistent read,
       with that version as the If-Match value; a version flip between
       the bracketing stats discards the body and retries the read;
    2. merges the controller-owned cancellation from that snapshot into
       the local meta and re-writes it (``_merge_task_cancellation_state``):
       a snapshot with status exactly ``cancelled`` carries
       ``status`` / ``cancel_reason`` / ``cancelled_at`` /
       ``replacement_task_id`` / ``continuation`` verbatim into the
       merged body (a cached copy that still says ``submitted`` /
       ``in_progress`` must not reopen a cancelled task), while the
       worker keeps the fields it owns (result fence, progress,
       history);
    3. pushes the task files EXCLUDING meta.json (derived files only:
       spec.md, result.md, base/, result artifacts);
    4. commits the merged meta through the conditional endpoint
       (``_commit_task_meta``: PUT /api/v1/tasks/{id}/meta, ``?team=``
       for team-scoped workspaces) — with If-Match against the version
       the consistent read observed, or CREATE-IF-ABSENT
       (If-None-Match: *) when the read saw no remote object: 409 (the
       meta changed after the read, or appeared for a create — a
       cancellation or another writer) retries the whole versioned
       read + merge + commit; every other failure (400/403/404/428/503
       — noncanonical or missing status, server-owned cancellation,
       unknown task, If-Match rejected, backend without strict
       conditional writes — and network errors) fails closed;
    5. verifies the commit by re-reading the remote meta: if the merged
       meta carries a cancellation that is absent from the re-read — or,
       when it carries none, if the live ETag is not the one the commit
       returned (a cancellation landed between the commit and the
       re-read) — re-read, re-merge and retry, bounded to
       _SYNC_TASK_MAX_ATTEMPTS with _SYNC_TASK_RETRY_BACKOFFS.

    When the consistent read observes no version the two outcomes are
    kept apart: the remote object ABSENT (no read error) is the normal
    first creation — there is nothing to match against, so the commit
    is create-if-absent (If-None-Match: *): a concurrent create +
    cancellation that lands between the read and the commit turns the
    create into a 409, and the next attempt re-reads the now-versioned
    (cancelled) record and converges on it; a read ERROR fails closed —
    the remote version is unknown, so a push including meta.json could
    clobber a concurrent cancellation, and an unbound body is never
    committed.

    Rolling upgrade (fail closed, #1498): when the controller predates
    the task meta commit endpoint (a 404/405 whose body is not the
    endpoint's own JSON refusal — the old controller's mux default), or
    when AGENTTEAMS_CONTROLLER_URL is not set at all (the pre-endpoint
    deployment — the commit client signals endpoint_missing in both
    cases, with the controller_upgrade_required error code), the sync
    fails closed: meta.json is NOT written or overwritten by an
    unguarded push — a version-less push would clobber a concurrent
    cancellation with the local state and report success, exactly the
    clobber #1471 closed on the versioned path — and the stderr log
    carries the Controller-first upgrade requirement (upgrade the
    Controller to a version that supports the conditional task metadata
    endpoint before task meta can be committed). The derived files
    pushed earlier in the attempt carry no cancellation state, so they
    are not a clobber.

    A submit_task that observes a cancellation rejects the transition
    instead of treating convergence on cancelled as a successful submission.
    Returns True only when the meta commit is verified (or the task
    carries no local meta.json, in which case the file push is the whole
    commit). An exhausted retry, a fail-closed read, or an
    endpoint-missing commit (controller_upgrade_required) returns False
    — never a silent success.

    ``sync_workspace=True`` (submit_task, b2) additionally mirrors the
    conventional output directory ``shared/tasks/<task-id>/workspace/``
    (minus ``workspace/.scratch/``) after the explicit result and
    deliverable pushes and before the meta commit, so files written with a
    bare file tool are delivered even when they are not declared in
    ``deliverables``. The caller validates the tree with
    ``_task_workspace_plan`` first; the mirror is a single ``mc mirror``
    without the per-file freshness probe (the Worker's submitted output is
    authoritative for its own task workspace).
    """
    meta_path = f"shared/tasks/{task_id}/meta.json"
    state_path = _task_state_path(arguments, task_id)
    submitting = str(arguments.get("action") or "").strip() == "submit_task"
    has_local_meta = state_path.is_file()
    # Team-scoped workspaces store tasks under teams/<team>/shared/tasks/:
    # qualify the commit with ?team= so the id resolves in this
    # workspace's own scope (the global scope sends no qualifier).
    team = str(_runtime_team_name() or "").strip()

    # #E-1 (a++): the commit-domain flag for this sync. Set when the task
    # path reads a service taskView (a body carrying metadata_json) or a
    # service-domain 428 is observed — either proves the task write
    # cutover is live for this task, so the commit ETag and the
    # verification ETag must stay in the service domain (MD5 of the
    # service taskView bytes), never the S3 object domain. A legacy stack
    # never sets it: the behaviour stays byte-identical.
    service_domain = False

    for attempt in range(1, _SYNC_TASK_MAX_ATTEMPTS + 1):
        if attempt > 1:
            time.sleep(_SYNC_TASK_RETRY_BACKOFFS[attempt - 2])
        merged: dict[str, Any] | None = None
        etag: str | None = None
        create_if_absent = False
        if has_local_meta:
            # The ONE versioned read for this attempt: the snapshot for
            # the merge and the version for the commit come from the
            # same consistent read, so the committed body can never be
            # bound to a version it was not read under (or to a create
            # that races a version it did not observe).
            snapshot, etag, read_error, task_view = _task_meta_versioned_read(
                arguments, task_id, team, meta_path
            )
            if task_view:
                # The service row is the write authority for this task
                # (task write cutover): the read ETag is in the service
                # domain the service putTaskMeta expects as If-Match.
                service_domain = True
            if submitting and snapshot and snapshot.get("status") == "cancelled":
                _reject_cancelled_submission(arguments, task_id, snapshot)
            if etag is None:
                if read_error is not None:
                    # A probe or the body read failed, or the version
                    # flipped on every bounded read attempt: the remote
                    # version is unknown, so a push including meta.json
                    # could clobber a concurrent cancellation.  Fail
                    # closed — an unbound body is never committed.
                    return False
                # The remote object is absent (the normal first
                # creation): there is nothing to match against, so the
                # commit is CREATE-IF-ABSENT (If-None-Match: *).  A
                # concurrent create + cancellation that lands between
                # the read and the commit turns the create into a 409;
                # the next attempt re-reads the now-versioned meta and
                # converges on it (merging the cancellation).
                create_if_absent = True
            local = _read_json(state_path)
            if snapshot and str(arguments.get("action") or "").strip() == "delegate_task":
                # A late delivery receipt only belongs to its own prepared
                # assignment. A 409 can mean a different Worker took over.
                status = snapshot.get("status")
                if status in TERMINAL_TASK_STATUSES or status in {"in_progress", "submitted"} or (
                    local.get("status") == "assigned"
                    and snapshot.get("notifyTxn") != local.get("notifyTxn")
                ):
                    _write_json(state_path, snapshot)
                    raise ValueError("assignment changed during delegation; check the current task")
            merged = _merge_task_cancellation_state(local, snapshot)
            _write_json(state_path, merged)
        if not _push_task_files(
            arguments, task_id, exclude, result_paths, sync_workspace=sync_workspace
        ):
            return False
        if not has_local_meta:
            return True
        project_id = ""
        if submitting and not merged.get("main_task_id"):
            project_id = merged.get("project_id", "")
        if project_id and not _submission_project_current(arguments, task_id, project_id):
            return False
        commit = _commit_task_meta(task_id, merged, etag, team, if_none_match=create_if_absent)
        if not commit.get("ok"):
            if commit.get("endpoint_missing"):
                # The controller predates the task meta commit endpoint
                # (a plain-text 404/405), or AGENTTEAMS_CONTROLLER_URL
                # is not set: no conditional commit is possible, and an
                # unguarded push of meta.json would clobber a concurrent
                # cancellation with a version-less write (#1471).  Fail
                # closed — meta.json is NOT written or overwritten —
                # with the Controller-first upgrade requirement on
                # stderr; a rolling upgrade is an explicit operator
                # action, not a silent clobber that reports success.
                print(
                    f"teamharness: controller_upgrade_required for task "
                    f"{task_id}: the Controller must be upgraded first to a "
                    "version that supports the conditional task metadata "
                    f"endpoint (PUT /api/v1/tasks/<id>/meta); meta.json was "
                    f"not written: {commit.get('error')}",
                    file=sys.stderr,
                )
                return False
            if submitting and (not commit.get("conflict") or attempt == _SYNC_TASK_MAX_ATTEMPTS):
                # A terminal refusal (e.g. 403) or the last 409 has no
                # next attempt on which to observe a winning cancellation.
                current, _ = _remote_meta_snapshot(arguments, meta_path)
                if current and current.get("status") == "cancelled":
                    _reject_cancelled_submission(arguments, task_id, current)
            if commit.get("service_domain"):
                # #E-1 (a++/a+++) signalled two ways that the service
                # domain has no row for this task yet: the 428 before
                # any row lookup on a create-if-absent attempt, or the
                # 404 not-found on a steady-state commit (the S3-only
                # bootstrap state — the S3 meta.json exists, the
                # service row does not). Register it explicitly
                # (idempotent by Idempotency-Key; the register body
                # carries the merged document as metadata_json) and
                # retry as a steady-state update: the next attempt's
                # versioned read picks up the service row and its
                # view-CAS ETag, so the update commit converges. A
                # legacy stack never takes this branch (its controller
                # answers both attempts directly).
                register = _register_task_on_controller(task_id, merged, team)
                if not register.get("ok"):
                    print(
                        f"teamharness: task registration failed for task "
                        f"{task_id} (the service has no row for it yet): "
                        f"{register.get('error')}",
                        file=sys.stderr,
                    )
                    return False
                service_domain = True
                continue
            if commit.get("conflict"):
                # The meta changed after the read (a cancellation or
                # another writer, or it appeared for a create):
                # re-read (versioned), re-merge and re-commit below.
                continue
            # 400/403/503, network, or an unexpected response:
            # fail closed; never degrade to an unconditional push.
            return False
        if service_domain:
            # #E-1 (a++ Step 5): the service row is the write authority —
            # verify against the same domain the commit used. A
            # domain-blind S3 re-read is equally wrong here: on a
            # task-write-cutover stack the S3 object stays the
            # controller's registration snapshot (agent credentials are
            # policy-denied from writing it), so the first
            # service-domain commit would read a plan-less document,
            # count it as a missing cancellation state, and loop until
            # the bounded attempts run out.
            #
            # Cross-endpoint ETag equality is no longer asserted: the
            # commit response ETag = MD5(commit response bytes) while
            # the verify-read ETag = MD5(read response bytes), and the
            # service serializes the same row state to different bytes
            # on the two endpoints — a content-changing commit's
            # updated_at carries nanosecond precision in the commit
            # response (the in-memory value) and microsecond precision
            # once stored and read back — so equality is structurally
            # unsatisfiable for any content-changing commit. The
            # verification GET is kept for read-side fail-closed
            # behaviour: verified is None (read failure or 404
            # absence) re-enters the bounded read-merge-commit loop,
            # and concurrent-writer protection is the next round's
            # versioned read + If-Match CAS + the existing 409
            # re-read/re-merge/re-commit path.
            verified, _live_etag, _verify_error, _live_view = _controller_task_meta_read(
                task_id, team
            )
            if verified is None:
                continue
            if submitting and verified and verified.get("status") == "cancelled":
                _reject_cancelled_submission(arguments, task_id, verified)
        else:
            # Legacy domain: the S3 re-read is the authority (a verified
            # commit is required, so an unreadable remote copy counts as
            # missing).
            expected = _task_cancellation_state(merged)
            verified, _verify_error = _remote_meta_snapshot(arguments, meta_path)
            if submitting and verified and verified.get("status") == "cancelled":
                _reject_cancelled_submission(arguments, task_id, verified)
            if _cancellation_state_missing(expected, verified):
                continue
            if not expected["cancelled"]:
                # Empty expectation: the re-read must also prove the
                # committed version is still the live one — a
                # cancellation can land between the commit and the
                # re-read, and a bare "nothing expected" would
                # early-return over it.
                verified_etag, _verify_etag_error = _remote_meta_etag(arguments, meta_path)
                if verified_etag != commit.get("etag"):
                    continue
        # A different object can change without disturbing the task ETag.
        return not project_id or _submission_project_current(arguments, task_id, project_id)
    return False


# b2 (L2 deliverable filesync): the conventional per-task output tree.
# The Controller's native task begin creates exactly this layout
# (agentteams-controller/cmd/agt/task_begin_cmd.go:78-85):
#   <shared>/tasks/<task-id>/workspace           -- outputDirectory
#   <shared>/tasks/<task-id>/workspace/.scratch  -- scratchDirectory
# submit_task mirrors the whole output directory automatically, so a file
# written with a bare write_file is delivered even when the Worker forgets
# to declare it in ``deliverables``; the declared list remains the explicit
# channel for files outside the workspace.
_TASK_WORKSPACE_DIR = "workspace"
_TASK_WORKSPACE_SCRATCH_DIR = ".scratch"
# Exclude patterns are relative to the directory being mirrored. mc matches
# them with wildcard.Match over a flat path namespace (`*` spans path
# separators), so one trailing-star pattern excludes the whole scratch
# subtree: minio/mc cmd/mirror-url.go matchExcludeOptions ->
# minio/pkg/v3/wildcard.Match.
_TASK_WORKSPACE_EXCLUDE = (f"{_TASK_WORKSPACE_SCRATCH_DIR}/*",)
_TASK_DIR_SCRATCH_EXCLUDE = (
    f"{_TASK_WORKSPACE_DIR}/{_TASK_WORKSPACE_SCRATCH_DIR}/*",
)
# Bounds for the automatic mirror. A task workspace is a deliverable set,
# not a build cache: a tree over these bounds fails closed with a
# remediation naming `deliverables` (explicit files) and scratch (never
# synchronized). The per-file bound equals the Controller's own native
# output cap (agentteams-controller/cmd/agt/task_submit_cmd.go:88).
_TASK_WORKSPACE_MAX_FILES = 200
_TASK_WORKSPACE_MAX_FILE_BYTES = 64 * 1024 * 1024
_TASK_WORKSPACE_MAX_TOTAL_BYTES = 256 * 1024 * 1024


def _task_workspace_plan(
    arguments: dict[str, Any], task_id: str
) -> tuple[int, str | None]:
    """Validate the conventional output directory for submit_task's
    automatic sync (b2).

    Returns `(file_count, error)`. `file_count == 0` with no error
    means there is nothing to synchronize (the ACK did not create the
    directory, or the tree holds only scratch); the caller then leaves the
    pre-b2 list-mode sync untouched. An error is a fail-closed refusal: the
    directory cannot be mirrored faithfully (symbolic link, redirected
    directory, non-regular entry) or exceeds the automatic-sync bounds, so
    submit_task must not persist a submission until the Worker fixes the
    tree. The walk mirrors the tree `mc mirror` will copy
    (`shared/tasks/<task-id>/workspace/` minus `workspace/.scratch/`);
    the bounds keep a runaway workspace from turning one submit into an
    unbounded upload (#1107 I/O amplification).
    """
    task_root = _task_dir(arguments, task_id)
    directory = task_root / _TASK_WORKSPACE_DIR
    try:
        if not directory.exists() and not directory.is_symlink():
            return 0, None
        root = directory.resolve()
        expected = task_root.resolve() / _TASK_WORKSPACE_DIR
    except OSError as exc:
        return 0, f"task workspace is unavailable: {exc}"
    if root != expected:
        return 0, (
            "task workspace is redirected outside its task directory; "
            "remove the redirect and retry"
        )
    if not root.is_dir():
        return 0, "task workspace is not a directory"
    count = 0
    total = 0
    for current, dirnames, filenames in os.walk(root, followlinks=False):
        current_path = Path(current)
        if current_path == root:
            dirnames[:] = sorted(
                name for name in dirnames if name != _TASK_WORKSPACE_SCRATCH_DIR
            )
        else:
            dirnames.sort()
        for name in sorted(filenames):
            local = current_path / name
            relative = f"{_TASK_WORKSPACE_DIR}/" + local.relative_to(root).as_posix()
            if "\\" in relative:
                return count, (
                    "workspace path cannot be mirrored as a shared path: "
                    f"{relative!r}"
                )
            try:
                info = local.lstat()
            except OSError as exc:
                return count, f"workspace path is unavailable ({relative}): {exc}"
            if stat.S_ISLNK(info.st_mode):
                return count, (
                    f"task workspace contains a symbolic link ({relative}); "
                    "object storage cannot store links: copy the target file "
                    "into the workspace, or move the link to scratch, and retry"
                )
            if not stat.S_ISREG(info.st_mode):
                return count, (
                    f"task workspace contains a non-regular file ({relative}); "
                    "keep sockets, FIFOs and devices out of the output "
                    "directory and retry"
                )
            if info.st_size > _TASK_WORKSPACE_MAX_FILE_BYTES:
                return count, (
                    f"workspace file {relative} is {info.st_size} bytes, over "
                    f"the {_TASK_WORKSPACE_MAX_FILE_BYTES}-byte automatic-sync "
                    "limit; declare it in deliverables or move it and other "
                    "build output to scratch, then retry"
                )
            count += 1
            total += info.st_size
            if count > _TASK_WORKSPACE_MAX_FILES:
                return count, (
                    f"task workspace has more than {_TASK_WORKSPACE_MAX_FILES} "
                    "files; declare the deliverable set explicitly or move "
                    "intermediate output to scratch, then retry"
                )
            if total > _TASK_WORKSPACE_MAX_TOTAL_BYTES:
                return count, (
                    f"task workspace exceeds {_TASK_WORKSPACE_MAX_TOTAL_BYTES} "
                    "bytes; declare the deliverable set explicitly or move "
                    "intermediate output to scratch, then retry"
                )
    return count, None


def _push_task_workspace(arguments: dict[str, Any], task_id: str) -> bool:
    """Mirror the conventional output directory in one filesync push.

    The caller validated the tree with `_task_workspace_plan`; this
    function performs the directory mirror only. It deliberately does not
    use per-file pushes: the B13 freshness probe compares the remote
    last-modified time with the local mtime, and a workspace file already
    copied by an earlier progress sync would then look stale and block the
    submission even though the Worker's local copy is the submitted one.
    The trailing slash selects filesync's directory mode
    (mcp/artifact/filesync.py:129-137 `_normalize_shared_path`), which
    runs `mc mirror ... --overwrite` and preserves remote copies of files
    deleted locally (deliverable history, not a hard delete).
    """
    sync_args = dict(arguments)
    sync_args.update({
        "action": "push",
        "path": f"shared/tasks/{task_id}/{_TASK_WORKSPACE_DIR}/",
        "exclude": list(_TASK_WORKSPACE_EXCLUDE),
    })
    return bool(_filesync(sync_args).get("ok"))


def _push_task_files(
    arguments: dict[str, Any],
    task_id: str,
    exclude: list[str] | None,
    result_paths: list[str] | None,
    *,
    include_meta: bool = False,
    sync_workspace: bool = False,
) -> bool:
    """The derived-file half of a task sync — everything the plain
    filesync push is allowed to write (spec.md, result.md, base/, result
    artifacts), never the meta commit.

    `include_meta=False` (the default) is the ONLY mode the commit
    flow uses: the directory mirror excludes meta.json and the
    single-file path list can never contain it, so the meta reaches
    storage only through `_commit_task_meta` (create-if-absent for
    the first creation, If-Match otherwise).

    `include_meta=True` has NO production caller since #1498: the
    rolling-upgrade fallback it served (degrading to the pre-#1471
    unconditional push of meta.json against an old or absent controller)
    was removed in favour of a fail-closed controller_upgrade_required
    error, because the version-less meta write clobbered a concurrent
    cancellation and reported success.  The mode is retained as the
    regression surface for that clobber — the fail-closed tests go red
    the moment any production path pushes meta through it again.  It is
    never the first-push commit.

    `sync_workspace=True` (submit_task, b2) is the list-mode caller's
    automatic output-directory mirror: after the explicit result and
    deliverable pushes the conventional workspace (minus scratch) is
    mirrored as a directory. It is independent of `result_paths`: an
    empty deliverable list still delivers workspace files. The directory
    mode also never copies `workspace/.scratch/` (temporary work is not
    synchronized).
    """
    task_prefix = f"shared/tasks/{task_id}"
    if result_paths is not None:
        meta_path = f"{task_prefix}/meta.json"
        payload_paths: list[str] = []
        try:
            task = _read_json(_task_state_path(arguments, task_id), {})
            source, report = _task_result_path(arguments, task_id, task.get("result_path") or None)
        except ValueError:
            return False
        if report.is_file():
            payload_paths.append(source)
        for path in result_paths:
            if path != meta_path and path not in payload_paths:
                payload_paths.append(path)
        for path in payload_paths:
            for action in ("push", "stat"):
                sync_args = dict(arguments)
                sync_args.update({"action": action, "path": path})
                if not _filesync(sync_args).get("ok"):
                    return False
        if include_meta:
            for action in ("push", "stat"):
                commit_args = dict(arguments)
                commit_args.update({"action": action, "path": meta_path})
                if not _filesync(commit_args).get("ok"):
                    return False
        if sync_workspace and not _push_task_workspace(arguments, task_id):
            return False
        return True
    dir_args = dict(arguments)
    dir_args.update({
        "action": "push",
        "path": task_prefix,
    })
    dir_exclude = list(exclude) if exclude is not None else []
    if not include_meta and "meta.json" not in dir_exclude:
        dir_exclude.append("meta.json")
    for pattern in _TASK_DIR_SCRATCH_EXCLUDE:
        if pattern not in dir_exclude:
            dir_exclude.append(pattern)
    if dir_exclude:
        dir_args["exclude"] = dir_exclude
    return bool(_filesync(dir_args).get("ok"))


# #1402: the conflict-bearing object is the project meta.json — the object
# the Controller rewrites under a strict ETag CAS (PutObjectIfMatchStrict,
# both the LoopHandler pause/resume writes and the conditional commit
# endpoint PUT /api/v1/projects/{id}/meta).  _sync_project must therefore
# never commit it through an unguarded push: it snapshots the remote meta,
# merges the controller-owned pause state, commits the merged meta
# conditionally against the observed ETag, and verifies the commit with a
# bounded retry (an exhausted retry is an error, never a silent success —
# same stance as the Go CAS loop).
_SYNC_PROJECT_MAX_ATTEMPTS = 3
_SYNC_PROJECT_RETRY_BACKOFFS = (0.1, 0.25)
# #1471: the task meta commit has the same 409 semantics as the project
# commit, so it shares the same bounded retry budget (one set of
# constants for both conditional-commit flows).
_SYNC_TASK_MAX_ATTEMPTS = _SYNC_PROJECT_MAX_ATTEMPTS
_SYNC_TASK_RETRY_BACKOFFS = _SYNC_PROJECT_RETRY_BACKOFFS
# Bounded retries for the versioned meta read: a version flip between the
# bracketing stats discards the body and re-runs the read, but a writer in
# flight on every attempt must not loop the sync forever.
_SYNC_META_READ_ATTEMPTS = 3


def _remote_meta_snapshot(
    arguments: dict[str, Any], meta_path: str
) -> tuple[dict[str, Any] | None, str | None]:
    """Read the remote meta object (project or task) without touching
    local state.

    Filesync ``cat`` (``mc cat`` through the same alias/env resolution as
    pull/push): unlike ``pull`` it never writes the local tree.  Returns
    (meta, error):

    - (meta, None)  -> remote object read (possibly empty)
    - (None, None)  -> remote object does not exist (normal first push)
    - (None, reason)-> the read failed; the caller proceeds without a
      snapshot (fail-open, mirroring the single-file push guard's probe
      semantics — a transient storage outage must not wedge meta writes)
    """
    cat_args = dict(arguments)
    cat_args.update({"action": "cat", "path": meta_path})
    result = _filesync(cat_args)
    if result.get("ok"):
        content = result.get("content")
        if not content:
            return {}, None
        try:
            meta = json.loads(content)
        except ValueError:
            return None, "remote meta is not valid JSON"
        if not isinstance(meta, dict):
            return None, "remote meta is not a JSON object"
        return meta, None
    error = str(result.get("error") or "")
    if "does not exist" in error.lower():
        return None, None
    return None, error


def _merge_project_pause_state(
    local_meta: dict[str, Any] | None,
    snapshot: dict[str, Any] | None,
    *,
    authored_status: str | None = None,
) -> dict[str, Any]:
    """Merge the controller-owned pause state from a remote snapshot into
    the local project meta (the local copy stays the write base).

    #1402 rules — the Controller is the single writer of the pause state,
    so the snapshot is authoritative for it and the local copy only owns
    the fields the worker writes:

    - project ``status``: controller-owned, and the Controller DOES
      transition it after creation (``PauseProject`` -> ``paused``,
      ``ResumeProject`` -> ``active``, both strict CAS). So an ordinary
      progress write takes the snapshot's value: a cache pulled before a
      resume must not write ``paused`` back. Two deliberate transitions
      are still allowed to move it forward, and only forward:

      * ``authored_status="paused"`` (MCP ``pause_project``): escalate to
        paused — a worker may pause, and a pause is fail-closed;
      * ``authored_status="completed"`` (MCP ``complete_project``): the
        terminal transition of the worker's own run.

      A remote ``paused`` always wins, so no client write can release a
      durable pause (an agent cannot self-resolve; the Controller's
      ``ResumeProject`` is the release) — that is the pre-existing MCP
      behaviour and it is kept.
    - ``loop.pause_sources``: the remote value wins. The local copy never
      adds or keeps a source, so a cache pulled before an admin resume
      cannot write the released veto back on the next progress sync. The
      union this replaces protected nothing: the snapshot and the commit's
      If-Match come from the same versioned read, and a pause landing after
      it fails either the CAS (409 -> re-read -> merge) or the verify
      re-read — the union only resurrected stale local state;
    - ``loop.paused_by_project``: the remote value wins (an absent remote
      key drops the stale local copy);
    - loop keys present remotely but unmodeled locally: carried over
      (mirror of the Go ``loopMeta.Extra`` round-trip rule);
    - local-only loop keys (``current_iteration``, the task plan, ...):
      the local writer keeps them.
    """
    merged = dict(local_meta or {})
    if snapshot is None:
        return merged
    # Execution authority is never taken from a cached native session.
    if "execution" in snapshot:
        merged["execution"] = copy.deepcopy(snapshot["execution"])
    else:
        merged.pop("execution", None)
    remote_status = str(snapshot.get("status") or "")
    if remote_status == "paused":
        # A durable pause is never cleared by a client write (round 10);
        # only the Controller's ResumeProject releases it.
        merged["status"] = "paused"
    elif authored_status == "paused":
        # Deliberate MCP pause: escalate to paused (fail-closed).
        merged["status"] = "paused"
    elif authored_status == "completed":
        # Deliberate MCP completion: the worker's own terminal transition.
        merged["status"] = "completed"
    elif "status" in snapshot:
        # Ordinary progress write: the snapshot owns the status. A remote
        # ``active``/``completed`` wins over a stale local ``paused``
        # (round 14) — the reverse of round 10, which the durable state
        # already covers above.
        merged["status"] = snapshot["status"]
    snapshot_loop = snapshot.get("loop")
    snapshot_loop = snapshot_loop if isinstance(snapshot_loop, dict) else {}
    local_loop = merged.get("loop")
    loop = dict(local_loop) if isinstance(local_loop, dict) else {}
    for key, value in snapshot_loop.items():
        if key not in loop:
            loop[key] = value
    # Controller-owned keys: the snapshot is authoritative for the exact
    # lowercase keys; a stale local value is dropped, never unioned.
    if "pause_sources" in snapshot_loop:
        raw_sources = snapshot_loop.get("pause_sources")
        loop["pause_sources"] = sorted(
            {
                source
                for source in (raw_sources if isinstance(raw_sources, list) else [])
                if isinstance(source, str) and source.strip()
            }
        )
    else:
        loop.pop("pause_sources", None)
    if "paused_by_project" in snapshot_loop:
        loop["paused_by_project"] = snapshot_loop["paused_by_project"]
    else:
        loop.pop("paused_by_project", None)
    if loop:
        merged["loop"] = loop
    else:
        merged.pop("loop", None)
    return merged


def _project_pause_state(meta: dict[str, Any] | None) -> dict[str, Any]:
    """The pause state a committed project meta must retain.

    Every field unset when the meta carries no pause state, so the verify
    step is vacuous for a write that authored and observed none.
    """
    meta = meta if isinstance(meta, dict) else {}
    loop = meta.get("loop")
    if not isinstance(loop, dict):
        loop = {}
    sources = loop.get("pause_sources")
    return {
        "status_paused": meta.get("status") == "paused",
        "pause_sources": sorted(
            {
                source
                for source in (sources if isinstance(sources, list) else [])
                if isinstance(source, str) and source.strip()
            }
        )
        or None,
        "paused_by_project": loop.get("paused_by_project") is True,
    }


def _pause_state_missing(
    expected: dict[str, Any],
    remote_meta: dict[str, Any] | None,
) -> bool:
    """True when any pause state expected in the committed meta is absent
    from the remote copy — or the remote copy could not be read at all
    (``remote_meta is None``: a verified commit is required, so an
    unverifiable one counts as missing)."""
    if remote_meta is None:
        return True
    loop = remote_meta.get("loop")
    if not isinstance(loop, dict):
        loop = {}
    if expected["status_paused"] and remote_meta.get("status") != "paused":
        return True
    if expected["pause_sources"]:
        sources = loop.get("pause_sources")
        remote = {
            source
            for source in (sources if isinstance(sources, list) else [])
            if isinstance(source, str)
        }
        if not set(expected["pause_sources"]).issubset(remote):
            return True
    if expected["paused_by_project"] and loop.get("paused_by_project") is not True:
        return True
    return False


_COMMIT_META_TIMEOUT_SECONDS = 15


def _controller_base_url() -> str:
    """The controller base URL for the conditional meta commit endpoint
    (AGENTTEAMS_CONTROLLER_URL, trailing slash stripped)."""
    return os.environ.get("AGENTTEAMS_CONTROLLER_URL", "").strip().rstrip("/")


def _controller_bearer_token() -> str:
    """The worker bearer token for the controller, in the session's
    resolution order: AGENTTEAMS_AUTH_TOKEN, then the token file
    (AGENTTEAMS_AUTH_TOKEN_FILE)."""
    token = os.environ.get("AGENTTEAMS_AUTH_TOKEN", "").strip()
    if token:
        return token
    token_file = os.environ.get("AGENTTEAMS_AUTH_TOKEN_FILE", "").strip()
    if token_file:
        try:
            token = Path(token_file).read_text(encoding="utf-8").strip()
        except OSError:
            return ""
    return token


def _remote_meta_etag(
    arguments: dict[str, Any], meta_path: str
) -> tuple[str | None, str | None]:
    """The ETag of the remote meta object (project or task; filesync
    ``etag`` = ``mc stat --json``): (etag, None) when present, (None,
    None) when the object does not exist, (None, reason) when the read
    failed. A conditional commit must match the version it read, so every
    non-present outcome is a sync failure for the caller — degrading to
    an unconditional write is not an option.
    """
    stat_args = dict(arguments)
    stat_args.update({"action": "etag", "path": meta_path})
    result = _filesync(stat_args)
    if result.get("ok"):
        etag = result.get("etag")
        if etag:
            return str(etag), None
        return None, "the remote meta stat returned no etag"
    error = str(result.get("error") or "")
    if "does not exist" in error.lower():
        return None, None
    return None, error


def _remote_meta_consistent_read(
    arguments: dict[str, Any], meta_path: str
) -> tuple[dict[str, Any] | None, str | None, str | None]:
    """One versioned read of the remote meta object (project or task),
    in the order stat -> cat -> stat: the body is bracketed by two
    version reads that must agree.  Returns (meta, etag, error):

    - (meta, etag, None)  -> the body was read under version ``etag``, and
      the etag is the only version this body may be merged AND committed
      with (If-Match);
    - (None, None, None)  -> the remote object does not exist (normal
      first push);
    - (None, None, reason) -> the read failed: a probe or the body read
      errored, or the version changed between the bracketing stats on
      every bounded attempt (a concurrent write is in flight).

    A body whose surrounding versions disagree is discarded and the read
    is retried, bounded to _SYNC_META_READ_ATTEMPTS.  A pause or
    cancellation that lands between the body read and the trailing stat
    therefore shows up as a version change on THIS read, not as a stale
    body committed under a fresh version — the window the maintainer's
    #1402 P1 named.  The caller must not merge or commit without a
    consistent read: a body unbound from its version is exactly the
    clobber this exists to close.
    """
    for _ in range(_SYNC_META_READ_ATTEMPTS):
        first, error = _remote_meta_etag(arguments, meta_path)
        if first is None:
            if error:
                return None, None, error
            return None, None, None  # the remote object does not exist
        snapshot, error = _remote_meta_snapshot(arguments, meta_path)
        if error:
            return None, None, error
        second, error = _remote_meta_etag(arguments, meta_path)
        if error:
            return None, None, error
        if second is None or second != first:
            # Version flip between the bracketing stats (the object can
            # even disappear): this body is not bound to any version —
            # discard it and retry the read.
            continue
        return snapshot, second, None
    return None, None, (
        "the remote meta version changed between the bracketing "
        f"stats on every consistent read attempt ({_SYNC_META_READ_ATTEMPTS}); "
        "the body was discarded rather than committed unbound from its version"
    )


def _controller_task_meta_read(
    task_id: str, team: str = ""
) -> tuple[dict[str, Any] | None, str | None, str | None, bool]:
    """Versioned task meta read against the Controller's meta endpoint
    (GET /api/v1/tasks/{id}/meta) — the service-domain half of the task
    path (#E-1 a++; the project path never uses it).

    The endpoint is the commit-domain oracle: under the task write
    cutover a task with a service row answers in the service's taskView
    shape (a ``metadata_json`` key carrying the residual document) with
    ETag = MD5 of the response bytes — the same domain the service
    putTaskMeta expects as If-Match (row version or that digest). A task
    unknown to the service answers in the legacy S3 document shape (or
    404 when absent from both domains); those answers are reported, and
    the caller falls back to the S3 bracket read, keeping the legacy
    stack byte-identical to the pre-cutover behaviour.

    Returns ``(doc, etag, error, task_view)``:

    - ``(doc, etag, None, True)``   -> service taskView (body carries
      metadata_json); ``doc`` = the view fields with the residual
      document overlaid (the residual was sent verbatim at create time
      and holds every non-typed field);
    - ``(doc, etag, None, False)``  -> legacy S3 shape (the caller falls
      back to the S3 bracket read);
    - ``(None, None, None, False)``-> 404: the task is absent from the
      service and from S3;
    - ``(None, None, reason, False)`` -> read failure (endpoint missing
      on an old stack, refused, or non-JSON after bounded retries).
    """
    base = _controller_base_url()
    if not base:
        return None, None, "AGENTTEAMS_CONTROLLER_URL is not set", False
    url = f"{base}/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/meta"
    if team:
        url += f"?team={urllib.parse.quote(team, safe='')}"
    last_error: str | None = None
    for _attempt in range(1, _SYNC_META_READ_ATTEMPTS + 1):
        request = urllib.request.Request(url, method="GET")
        token = _controller_bearer_token()
        if token:
            request.add_header("Authorization", f"Bearer {token}")
        if os.getenv("AGENTTEAMS_PROCESS_ID"):
            request.add_header("X-AgentTeams-Process-ID", os.environ["AGENTTEAMS_PROCESS_ID"])
        try:
            with urllib.request.urlopen(
                request, timeout=_COMMIT_META_TIMEOUT_SECONDS
            ) as response:
                status = response.status
                body = response.read()
                etag = (response.headers.get("ETag") or "").strip().strip('"') or None
        except urllib.error.HTTPError as exc:
            status = exc.code
            try:
                body = exc.read()
            except OSError:
                body = b""
            if status == 404:
                # Absent from the service and from S3 (the resolver
                # stats the object before answering) — definitive.
                return None, None, None, False
            if status in (500, 502, 503, 504):
                last_error = (
                    f"the controller meta read returned {status}: {body[:200]!r}"
                )
                continue
            # 400/403/others: not retryable; report so the caller can
            # fall back to the S3 bracket read.
            return (
                None,
                None,
                f"the controller meta read was refused ({status}): {body[:200]!r}",
                False,
            )
        except OSError as exc:  # URLError/timeout: retryable
            last_error = (
                f"controller unreachable for the task meta read (retryable): {exc}"
            )
            continue
        if status != 200:
            last_error = f"the controller meta read returned {status}"
            continue
        try:
            payload = json.loads(body.decode("utf-8", errors="replace"))
        except ValueError:
            last_error = "the controller meta read returned a non-JSON body"
            continue
        if not isinstance(payload, dict):
            last_error = "the controller meta read returned a non-object body"
            continue
        metadata = payload.get("metadata_json")
        if isinstance(metadata, dict):
            # Service taskView: the typed view fields plus the residual
            # document form the protocol document (design Step 2:
            # doc = {**typed fields, **metadata_json}).
            doc = {k: v for k, v in payload.items() if k != "metadata_json"}
            doc.update(metadata)
            return doc, etag, None, True
        return payload, etag, None, False
    return None, None, last_error or "the controller meta read failed", False


def _task_meta_versioned_read(
    arguments: dict[str, Any],
    task_id: str,
    team: str,
    meta_path: str,
) -> tuple[dict[str, Any] | None, str | None, str | None, bool]:
    """The task path's versioned read with commit-domain awareness
    (#E-1 a++ Step 2; the project path is unchanged).

    The task path reads through the Controller's meta endpoint first. A
    service taskView answer is the authoritative versioned read in the
    service domain (its ETag header is the If-Match domain the service
    putTaskMeta expects). Any legacy-shape answer or read failure falls
    back to the S3 bracket read — on a legacy stack that keeps the read
    (and therefore the whole sync) byte-identical to the pre-cutover
    behaviour, because the legacy controller's own answer is either
    legacy-shaped or a 404 that the S3 probe re-decides.

    Returns ``(snapshot, etag, error, service_domain)`` with the same
    snapshot/etag/error semantics as ``_remote_meta_consistent_read``
    (absent = (None, None, None)) plus the domain flag.
    """
    ctrl_doc, ctrl_etag, ctrl_error, task_view = _controller_task_meta_read(
        task_id, team
    )
    if task_view:
        return ctrl_doc, ctrl_etag, None, True
    # Legacy shape, read failure, or 404: the S3 bracket read decides.
    # On a legacy stack this is exactly the pre-cutover read; on a
    # cutover stack it is the fallback for tasks without a service row
    # (whose commit then fails closed against the service, same as
    # today).
    snapshot, etag, error = _remote_meta_consistent_read(arguments, meta_path)
    if error is not None and ctrl_error is not None:
        # Both domains unreadable: fail closed — the remote version is
        # unknown, so a push including meta.json could clobber a
        # concurrent cancellation.
        return None, None, (
            f"{error}; controller meta read also failed: {ctrl_error}"
        ), False
    return snapshot, etag, error, False


def _commit_project_meta(project_id: str, meta: dict[str, Any], etag: str) -> dict[str, Any]:
    """Commit the merged meta through the controller's conditional
    endpoint: PUT {AGENTTEAMS_CONTROLLER_URL}/api/v1/projects/{id}/meta
    with If-Match: <etag> (stdlib urllib only, 15s timeout).

    Returns:

    - {"ok": True, "etag": <new>}  -> 200: the meta landed under the
      observed ETag and the response carries the new one;
    - {"ok": False, "conflict"}    -> 409: the meta changed after the
      read (a pause or another writer landed); re-snapshot, re-merge and
      retry;
    - {"ok": False, ...}           -> everything else, fail-closed: 428
      (If-Match missing/unsatisfied), 503 (the backend cannot perform the
      strict conditional write) and network errors;
    - {"ok": False, "registry_miss"} -> 404/405 in ANY body shape: the
      project meta WRITE endpoint is absent from the Controller
      (pre-#1402, or removed in U4-4). That absence is exactly the
      configuration in which no Controller-side writer exists for the
      project meta, so the caller may degrade to the safe unconditional
      push.
    """
    base = _controller_base_url()
    if not base:
        return {
            "ok": False,
            "error": "AGENTTEAMS_CONTROLLER_URL is not set; the conditional project meta commit is unavailable",
        }
    url = f"{base}/api/v1/projects/{urllib.parse.quote(project_id, safe='')}/meta"
    request = urllib.request.Request(
        url,
        data=json.dumps(meta, ensure_ascii=False).encode("utf-8"),
        method="PUT",
    )
    request.add_header("Content-Type", "application/json")
    request.add_header("If-Match", etag)
    token = _controller_bearer_token()
    if token:
        request.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(request, timeout=_COMMIT_META_TIMEOUT_SECONDS) as response:
            status = response.status
            body = response.read()
    except urllib.error.HTTPError as exc:
        status = exc.code
        try:
            body = exc.read()
        except OSError:
            body = b""
    except OSError as exc:  # URLError/timeout: the controller is unreachable
        return {
            "ok": False,
            "error": f"controller unreachable for the conditional project meta commit (retryable): {exc}",
        }
    text = body.decode("utf-8", errors="replace")
    if status == 200:
        try:
            payload = json.loads(text)
        except ValueError:
            payload = {}
        new_etag = payload.get("etag") if isinstance(payload, dict) else None
        if not new_etag:
            return {
                "ok": False,
                "error": "the controller accepted the conditional meta commit but returned no etag",
            }
        return {"ok": True, "etag": str(new_etag)}
    if status == 409:
        return {
            "ok": False,
            "conflict": True,
            "error": "the project meta changed after the read (409); re-snapshot and re-commit",
        }
    if status in (404, 405):
        # Distinguish the endpoint's own not-found JSON (the project has no
        # Controller-registry row — a teamharness-only project) from the old
        # controller's mux default (the route itself is missing, rolling
        # upgrade). A registry-miss project has no Controller-side writer
        # (pause/resume/cancel touch registered projects only), so the
        # caller may safely degrade to an unconditional push: #1471's
        # clobber hazard only bites meta a Controller writer races.
        # Any 404/405 (the endpoint's own JSON refusal or the mux default)
        # means the project meta WRITE endpoint is absent from this
        # Controller. That absence is exactly the configuration in which no
        # Controller-side writer exists for the project meta: pre-#1402
        # Controllers never wrote it (pause state did not exist), and
        # post- Controllers moved the loop pause surface off the S3 meta
        # (the service owns loop state in its DB). In the only window where
        # a Controller writes the project meta (#1402- legacy loop
        # handler, non-cutover), the PUT endpoint exists and answers 200/
        # 409/428, so this branch never fires. Degrading to an unconditional
        # push therefore never clobbers a concurrent writer; only genuine
        # write failures (428/503/409, network) fail closed.
        detail = text.strip()[:200] or "no body"
        return {
            "ok": False,
            "registry_miss": True,
            "error": (
                f"the controller answered {status} for PUT "
                "/api/v1/projects/<id>/meta (write endpoint is absent, e.g. "
                f"removed in U4-4); no Controller-side writer exists for the "
                "project meta, so the caller degrades to an unconditional "
                f"push (endpoint response: {detail})"
            ),
        }
    if status == 428:
        return {
            "ok": False,
            "error": "the controller rejected the conditional meta commit (428: If-Match missing or unsatisfied)",
        }
    if status == 503:
        return {
            "ok": False,
            "error": "the controller backend cannot perform the strict conditional meta write (503)",
        }
    return {
        "ok": False,
        "error": f"the controller rejected the conditional meta commit ({status}): {text[:300]}",
    }


# --- #1471: the task-level counterpart of the project conditional commit.
# The conflict-bearing object is the task meta.json — the object the
# Controller rewrites under a strict ETag CAS (PutObjectIfMatchStrict, both
# the CancelTask write and the conditional commit endpoint PUT
# /api/v1/tasks/{id}/meta).  _sync_task must therefore never commit it
# through an unguarded push: it snapshots the remote meta, merges the
# controller-owned cancellation, commits the merged meta conditionally
# against the observed ETag, and verifies the commit with a bounded retry.
#
# taskCancellationFields are the fields CancelTask writes in the same
# read-modify-write batch as status=cancelled. A cancelled task is
# terminal, so a later commit may keep them but never change or drop them
# — the same server-owned rule the Go endpoint enforces (403 on a change).
_TASK_CANCELLATION_FIELDS = ("cancel_reason", "cancelled_at", "replacement_task_id")


def _merge_task_cancellation_state(
    local_meta: dict[str, Any] | None,
    snapshot: dict[str, Any] | None,
) -> dict[str, Any]:
    """Merge the controller-owned cancellation from a remote snapshot into
    the local task meta (the local copy stays the write base).

    #1471 rules — a cancelled task is terminal and the Controller is the
    single writer of the cancellation state, so the snapshot is
    authoritative for exactly the fields it owns:

    - snapshot ``status`` exactly ``cancelled``: the merged body carries
      ``status="cancelled"`` plus the snapshot's ``cancel_reason`` /
      ``cancelled_at`` / ``replacement_task_id`` / ``continuation``
      VERBATIM. A stale local cache that still says ``submitted`` /
      ``in_progress`` must not reopen the task, and a continuation the
      worker authored (its own completed run) is superseded by the
      server-owned ``{status: "resolved", resolution: "cancelled"}`` one;
    - otherwise: the local copy is the base unchanged — the worker owns
      the rest (result fence, progress, transition history) and no other
      controller-side writer moves a task's status.

    The snapshot's ``execution`` record is controller-owned too: the
    execution endpoint rewrites it on every task restart (a new
    generation, instance and process identity), and the conditional
    commit refuses any body whose execution differs from the controller's
    current one ("execution record is owned by the execution endpoint",
    HTTP 403). The merge therefore mirrors the snapshot's execution
    VERBATIM when present and DROPS a stale local record when the snapshot
    carries none — the worker never fabricates or re-sends its own
    execution state through the task meta endpoint, so the commit body
    always matches the version it was read under and the ownership
    validation (instance, process identity, active state) stays bound to
    the execution the Controller itself registered.
    """
    merged = dict(local_meta or {})
    if snapshot is None:
        return merged
    if "execution" in snapshot:
        merged["execution"] = snapshot["execution"]
    elif "execution" in merged:
        del merged["execution"]
    if str(snapshot.get("status") or "") != "cancelled":
        return merged
    merged["status"] = "cancelled"
    for field in _TASK_CANCELLATION_FIELDS:
        if field in snapshot:
            merged[field] = snapshot[field]
    if "continuation" in snapshot:
        merged["continuation"] = snapshot["continuation"]
    return merged


def _task_cancellation_state(meta: dict[str, Any] | None) -> dict[str, Any]:
    """The cancellation state a committed task meta must retain.

    Unset when the meta carries no cancellation, so the verify step is
    vacuous for a write that authored and observed none (the empty case
    still re-checks the live ETag — see ``_sync_task``)."""
    meta = meta if isinstance(meta, dict) else {}
    if meta.get("status") != "cancelled":
        return {"cancelled": False, "fields": {}, "continuation": None}
    fields = {field: meta[field] for field in _TASK_CANCELLATION_FIELDS if field in meta}
    return {
        "cancelled": True,
        "fields": fields,
        "continuation": meta.get("continuation"),
    }


def _cancellation_state_missing(
    expected: dict[str, Any],
    remote_meta: dict[str, Any] | None,
) -> bool:
    """True when any cancellation state expected in the committed meta is
    absent from the remote copy — or the remote copy could not be read at
    all (``remote_meta is None``: a verified commit is required, so an
    unverifiable one counts as missing)."""
    if remote_meta is None:
        return True
    if not expected["cancelled"]:
        return False
    if remote_meta.get("status") != "cancelled":
        return True
    for field, value in expected["fields"].items():
        if field not in remote_meta or remote_meta[field] != value:
            return True
    if expected["continuation"] is not None and remote_meta.get("continuation") != expected["continuation"]:
        return True
    return False


def _commit_task_meta(
    task_id: str, meta: dict[str, Any], etag: str | None, team: str = "",
    if_none_match: bool = False,
) -> dict[str, Any]:
    """Commit the merged meta through the controller's conditional
    endpoint: PUT {AGENTTEAMS_CONTROLLER_URL}/api/v1/tasks/{id}/meta
    (stdlib urllib only, 15s timeout), bound by exactly one of:

    - ``if_none_match=False`` (the default, steady state):
      ``If-Match: <etag>`` against the version the consistent read
      observed;
    - ``if_none_match=True`` (the first creation — the consistent read
      saw no remote object): ``If-None-Match: *`` (create-if-absent);
      a concurrent create + cancellation that lands in between turns
      this into a 409, which the caller resolves by re-reading the
      now-versioned meta and retrying.

    ``team`` (the workspace's runtime team name, empty for the global
    scope) is sent as the ``?team=`` qualifier so a task id that exists in
    several teams resolves in this workspace's own scope.

    Returns:

    - {"ok": True, "etag": <new>}  -> 200: the meta landed and the
      response carries the new etag — in the body ({"etag": ...}) on a
      legacy controller, in the ETag header on a service-domain answer
      (the taskView body has no etag field);
    - {"ok": False, "conflict"}    -> 409: the meta changed after the
      read, or it appeared for a create-if-absent (a cancellation or
      another writer landed); re-snapshot, re-merge and retry;
    - {"ok": False, "service_domain": True, "not_found": True} -> 404
      on a steady-state commit (#E-1 a+++/F3): the service putTaskMeta's
      view-CAS path (a 32-hex If-Match) looks the row up before the CAS
      and answers {"error": {"code": "not_found", ...}} when no
      service-side row exists yet — the S3-only bootstrap state every
      handoff-created task is in until its first registered commit.
      The same signal as the 428 below: the caller registers the task
      (POST /api/v1/tasks, metadata_json = the document just read) and
      retries as an update commit;
    - {"ok": False, "service_domain": True} -> 428 on a create-if-absent
      attempt (#E-1 a++): the service putTaskMeta requires If-Match
      (row version or view-CAS digest) and rejects If-None-Match: *
      before any row lookup — the task has no service-side row yet. The
      caller registers the task (POST /api/v1/tasks) and retries as an
      update commit;
    - {"ok": False, "endpoint_missing",
      "code": "controller_upgrade_required"} -> AGENTTEAMS_CONTROLLER_URL
      is not set (no controller endpoint at all — the pre-endpoint
      deployment), or a 404/405 whose body is NOT the endpoint's own
      JSON refusal (the old controller's mux default: the route does not
      exist — rolling upgrade). In both cases the caller fails closed
      (meta.json is not written or overwritten) and reports the
      Controller-first upgrade requirement;
    - {"ok": False, ...}           -> everything else, fail-closed: 400
      (noncanonical or missing status), 403 (the cancellation is
      server-owned / the task is outside this caller's team), 404 with
      the endpoint's own JSON body (the task is unknown), 503 (the
      backend cannot perform the strict conditional write) and network
      errors. The caller must never degrade to an unconditional push.
    """
    base = _controller_base_url()
    if not base:
        return {
            "ok": False,
            # No controller endpoint at all: the pre-endpoint
            # deployment, which cannot have a version binding — the
            # same rolling-upgrade signal as the old controller's mux
            # 404/405.  The caller fails closed (meta.json not written)
            # with the Controller-first upgrade requirement instead of
            # degrading to the pre-#1471 unconditional push that
            # clobbered a concurrent cancellation (#1498).
            "code": "controller_upgrade_required",
            "endpoint_missing": True,
            "error": (
                "AGENTTEAMS_CONTROLLER_URL is not set; the conditional task "
                "meta commit is unavailable — the Controller must be "
                "upgraded first to a version that supports the conditional "
                "task metadata endpoint; failing closed without writing "
                "meta.json"
            ),
        }
    url = f"{base}/api/v1/tasks/{urllib.parse.quote(task_id, safe='')}/meta"
    if team:
        url += f"?team={urllib.parse.quote(team, safe='')}"
    request = urllib.request.Request(
        url,
        data=json.dumps(meta, ensure_ascii=False).encode("utf-8"),
        method="PUT",
    )
    request.add_header("Content-Type", "application/json")
    if os.getenv("AGENTTEAMS_PROCESS_ID"):
        request.add_header("X-AgentTeams-Process-ID", os.environ["AGENTTEAMS_PROCESS_ID"])
    if if_none_match:
        # Create-if-absent: the consistent read saw no remote object.
        request.add_header("If-None-Match", "*")
    else:
        if not etag:
            # Defensive: the steady-state path always has the version
            # from the consistent read; never send an empty If-Match.
            return {
                "ok": False,
                "error": "no ETag for the If-Match commit; the meta was not read versioned",
            }
        request.add_header("If-Match", etag)
    token = _controller_bearer_token()
    if token:
        request.add_header("Authorization", f"Bearer {token}")
    response_etag: str | None = None
    try:
        with urllib.request.urlopen(request, timeout=_COMMIT_META_TIMEOUT_SECONDS) as response:
            status = response.status
            body = response.read()
            response_etag = (response.headers.get("ETag") or "").strip().strip('"') or None
    except urllib.error.HTTPError as exc:
        status = exc.code
        try:
            body = exc.read()
        except OSError:
            body = b""
    except OSError as exc:  # URLError/timeout: the controller is unreachable
        return {
            "ok": False,
            "error": f"controller unreachable for the conditional task meta commit (retryable): {exc}",
        }
    text = body.decode("utf-8", errors="replace")
    if status == 200:
        try:
            payload = json.loads(text)
        except ValueError:
            payload = {}
        new_etag = payload.get("etag") if isinstance(payload, dict) else None
        if not new_etag and response_etag:
            # #E-1 (a++): the service-domain commit answer carries the
            # new version in the ETag header (the taskView body has no
            # etag field); the legacy controller answers {"etag": ...}
            # in the body, which is tried first above.
            new_etag = response_etag
        if not new_etag:
            return {
                "ok": False,
                "error": "the controller accepted the conditional meta commit but returned no etag",
            }
        return {"ok": True, "etag": str(new_etag)}
    if status == 409:
        return {
            "ok": False,
            "conflict": True,
            "error": "the task meta changed after the read (409); re-snapshot and re-commit",
        }
    if status in (404, 405):
        # Two very different 404s share the status:
        #
        # - the endpoint's own refusal — JSON {"message": ...} (task not
        #   found, unknown team): a NEW controller answered, and this
        #   task is genuinely unknown or out of scope.  Fail closed.
        # - the old controller's Go mux default — plain text "404 page
        #   not found" / "405 method not allowed": the route does not
        #   exist yet (rolling upgrade).  Signal endpoint_missing +
        #   controller_upgrade_required so the caller fails closed
        #   (meta.json not written or overwritten) with the
        #   Controller-first upgrade requirement on stderr (#1498).
        try:
            payload = json.loads(text)
        except ValueError:
            payload = None
        # #E-1 (a+++/F3): the service proxy's not-found envelope is
        # nested ({"error": {"code": "not_found", "message": ...}});
        # the legacy controller's own 404 refusals carry a top-level
        # "message". The nested shape therefore identifies the
        # service-domain answer: the putTaskMeta view-CAS path looked
        # the row up before the CAS and found no row — the task's
        # S3-only bootstrap state (the controller's handoff
        # registration writes the S3 meta.json, not the service row).
        # Signal it like the 428 create-if-absent answer: no
        # service-side row yet, so the caller bootstraps the row from
        # the document it just read (register branch) and retries.
        if (
            isinstance(payload, dict)
            and isinstance(payload.get("error"), dict)
            and payload["error"].get("code") == "not_found"
        ):
            return {
                "ok": False,
                "service_domain": True,
                "not_found": True,
                "error": (
                    "the service answered not-found for the steady-state "
                    f"task meta commit ({status}): the task has no "
                    "service-side row yet and must be registered first "
                    "(S3-only bootstrap state): "
                    f"{text[:300]}"
                ),
            }
        if isinstance(payload, dict) and isinstance(payload.get("message"), str):
            return {
                "ok": False,
                "error": f"the controller rejected the conditional task meta commit ({status}): {text[:300]}",
            }
        return {
            "ok": False,
            "code": "controller_upgrade_required",
            "endpoint_missing": True,
            "error": (
                f"the controller answered {status} with a non-endpoint body for "
                "PUT /api/v1/tasks/<id>/meta; it predates the conditional task "
                "meta commit endpoint (rolling upgrade) — the Controller must "
                "be upgraded first to a version that supports the conditional "
                "task metadata endpoint; failing closed without writing "
                "meta.json"
            ),
        }
    if status == 428:
        # #E-1 (a++): the service-domain signal. The service putTaskMeta
        # answers 428 before any row lookup when If-Match is absent —
        # which is exactly what a create-if-absent (If-None-Match: *)
        # attempt looks like to it: the task has no service-side row
        # yet. Not a permanent refusal: the caller registers the task
        # (POST /api/v1/tasks, idempotent) and retries as an update
        # commit. A legacy stack never surfaces this to TH (its
        # create-if-absent PUT is answered directly).
        return {
            "ok": False,
            "service_domain": True,
            "error": (
                "the service rejected the create-if-absent task meta commit "
                f"(428); the task has no service-side row yet and must be "
                f"registered first: {text[:300]}"
            ),
        }
    if status in (400, 403, 503):
        # Every one of these is a permanent refusal for THIS body/version
        # (noncanonical or missing status, server-owned cancellation,
        # backend without strict conditional writes): fail closed; never
        # degrade to an unconditional push, and never retry the same
        # body.
        return {
            "ok": False,
            "error": f"the controller rejected the conditional task meta commit ({status}): {text[:300]}",
        }
    return {
        "ok": False,
        "error": f"the controller rejected the conditional task meta commit ({status}): {text[:300]}",
    }


def _register_task_on_controller(
    task_id: str, meta: dict[str, Any], team: str = ""
) -> dict[str, Any]:
    """Register a task on the service domain (POST /api/v1/tasks) — the
    first-creation half of the task write cutover (#E-1 a++ Step 1).

    The service createTask accepts a caller-chosen ``id`` and persists
    the whole protocol meta document as the initial ``metadata_json``
    residual (the round-trip base: r1Backend.CreateTaskMeta sends it
    verbatim), so a subsequent versioned update commit converges. The
    Idempotency-Key is the task id: a replay with the same payload
    returns the original 201 (byte replay); an id already registered —
    including a concurrent creation with a different payload — answers
    409 and the caller converges by re-reading and committing as an
    update.

    The body maps the task document onto the service create schema:
    id / title / description / team_id / executing_team_id (= team_id) /
    project_uid / task_kind="main" / room_id / metadata_json = the whole
    document (design 12.1 feasibility point 3).

    Returns ``{"ok": True}`` on 201 (or the idempotent 409 convergence),
    ``{"ok": False, "error": ...}`` otherwise — the caller fails closed.
    """
    base = _controller_base_url()
    if not base:
        return {
            "ok": False,
            "error": (
                "AGENTTEAMS_CONTROLLER_URL is not set; the task cannot be "
                "registered on the service domain"
            ),
        }
    doc = meta if isinstance(meta, dict) else {}
    body = {
        "id": task_id,
        "title": str(doc.get("title") or task_id),
        "description": str(doc.get("description") or ""),
        "team_id": team,
        "executing_team_id": team,
        "project_uid": str(
            doc.get("project_uid") or doc.get("project_id") or doc.get("projectId") or ""
        ),
        "task_kind": "main",
        "room_id": str(doc.get("room_id") or doc.get("roomId") or ""),
        "metadata_json": doc,
    }
    request = urllib.request.Request(
        f"{base}/api/v1/tasks",
        data=json.dumps(body, ensure_ascii=False).encode("utf-8"),
        method="POST",
    )
    request.add_header("Content-Type", "application/json")
    request.add_header("Idempotency-Key", task_id)
    if os.getenv("AGENTTEAMS_PROCESS_ID"):
        request.add_header("X-AgentTeams-Process-ID", os.environ["AGENTTEAMS_PROCESS_ID"])
    token = _controller_bearer_token()
    if token:
        request.add_header("Authorization", f"Bearer {token}")
    try:
        with urllib.request.urlopen(
            request, timeout=_COMMIT_META_TIMEOUT_SECONDS
        ) as response:
            status = response.status
            body_bytes = response.read()
    except urllib.error.HTTPError as exc:
        status = exc.code
        try:
            body_bytes = exc.read()
        except OSError:
            body_bytes = b""
    except OSError as exc:  # URLError/timeout: the controller is unreachable
        return {
            "ok": False,
            "error": (
                f"controller unreachable for the task registration "
                f"(retryable): {exc}"
            ),
        }
    text = body_bytes.decode("utf-8", errors="replace")
    if status == 201:
        return {"ok": True}
    if status == 409:
        # Concurrent creation: the task already exists (or the
        # idempotency key recorded a different payload). Converge: the
        # caller re-reads the authoritative version and commits as an
        # update.
        return {"ok": True, "converged": True}
    return {
        "ok": False,
        "error": f"task registration on the controller failed ({status}): {text[:300]}",
    }


def _sync_project(
    arguments: dict[str, Any],
    project_id: str,
    *,
    authored_status: str | None = None,
    accepting_task_id: str | None = None,
    rebase_acceptance: Callable[[dict[str, Any]], None] | None = None,
    task_update: tuple[str, dict[str, Any]] | None = None,
    assignment_base: dict[str, Any] | None = None,
    assignment_receipt: dict[str, Any] | None = None,
) -> bool:
    """Push a project's derived files and its meta.json to shared storage,
    commit-safe against a concurrent Controller pause (#1402).

    Project state is written locally by projectflow, and — unlike tasks,
    which are pushed via _sync_task — was previously only synced to MinIO at
    worker startup (mirror_all). Without this push, a Controller-level
    project API (or dashboard) would read a stale startup snapshot. Mirrors
    the _sync_task pattern.

    The conflict-bearing object (meta.json) is never written by the
    unguarded directory mirror and never by an unconditional single-file
    push; every attempt:

    1. read the remote meta ONCE, versioned (``_remote_meta_consistent_read``:
       filesync ``etag`` = ``mc stat --json`` -> ``cat`` -> ``etag`` again):
       the committed body and the commit's version come from the same
       consistent read — only a body whose surrounding versions match is
       merged AND committed, with that version as the If-Match value; a
       version flip between the bracketing stats discards the body and
       retries the read, bounded to _SYNC_META_READ_ATTEMPTS;
    2. merge the controller-owned pause state from that snapshot into the
       local meta and re-write it (``_merge_project_pause_state``): the
       snapshot is authoritative for ``status`` / ``loop.pause_sources`` /
       ``loop.paused_by_project`` (a stale local cache never re-adds a
       released source or a resumed status), except for the two deliberate
       forward transitions (``authored_status`` = ``paused`` from MCP
       pause, ``completed`` from MCP complete), while the worker keeps the
       fields it owns (progress, iteration, task plan) — so every project
       writer inherits the protection;
    3. push the project directory EXCLUDING meta.json (derived files only:
       plan.md, result.md, ...);
    4. commit the merged meta conditionally against the version the
       consistent read observed (``_commit_project_meta``: PUT
       /api/v1/projects/{id}/meta with If-Match): 409 (the meta changed
       after the read — a pause or another writer) retries the whole
       versioned read + merge + commit; 404/405 in any body shape (the
       write endpoint is absent — pre-#1402 or removed in U4-4, and that
       absence is exactly the configuration with no Controller-side
       writer for the project meta) degrades to the safe unconditional
       push including meta.json; every other failure (428/503 and network
       errors) fails closed;
    5. verify the commit by re-reading the remote meta: if any pause state
       carried into the merged set is absent — or, when the merged meta
       carries no pause state at all, if the live ETag is not the one the
       commit returned (a pause landed between the commit and the re-read)
       — re-read, re-merge and retry, bounded to
       _SYNC_PROJECT_MAX_ATTEMPTS with _SYNC_PROJECT_RETRY_BACKOFFS.

    When the consistent read observes no version the two outcomes are kept
    apart: the remote object ABSENT (no read error) is the normal first
    push — there is nothing to match against, so the directory push
    INCLUDING meta.json (no conditional commit, no exclusion) is the
    commit and its result is returned; a read ERROR (a probe or body read
    failure, or the version flipping on every bounded read attempt) fails
    closed — the remote version is unknown, so a push including meta.json
    could clobber a concurrent pause, and an unbound body is never
    committed (degrading to an unconditional write, or committing a body
    unbound from its version, would re-open the exact clobber this exists
    to close).

    Returns True only when the meta commit is verified (or the project
    carries no local meta.json, in which case the directory push is the
    whole commit; or the remote meta is absent, in which case the
    first-push directory push — including meta.json — is the commit).
    An exhausted retry or a fail-closed read error returns False — never
    a silent success.
    """
    meta_path = f"shared/projects/{project_id}/meta.json"
    dir_path = f"shared/projects/{project_id}"
    state_path = _project_state_path(arguments, project_id)
    has_local_meta = state_path.is_file()

    def check_acceptance(project: dict[str, Any] | None) -> None:
        if accepting_task_id and project and _project_task_cancelled(project, accepting_task_id):
            _reject_project_cancellation(arguments, project_id, accepting_task_id, project, accepting=True)

    for attempt in range(1, _SYNC_PROJECT_MAX_ATTEMPTS + 1):
        if attempt > 1:
            time.sleep(_SYNC_PROJECT_RETRY_BACKOFFS[attempt - 2])
        merged: dict[str, Any] | None = None
        etag: str | None = None
        if has_local_meta:
            # The ONE versioned read for this attempt: the snapshot for the
            # merge and the If-Match version for the commit come from the
            # same consistent read, so the committed body can never be
            # bound to a version it was not read under.
            snapshot, etag, read_error = _remote_meta_consistent_read(
                arguments, meta_path
            )
            if etag is None:
                if read_error is not None:
                    # A probe or the body read failed, or the version
                    # flipped on every bounded read attempt: the remote
                    # version is unknown, so a push including meta.json
                    # could clobber a concurrent pause.  Fail closed — an
                    # unbound body is never committed.
                    return False
                if assignment_receipt is not None:
                    # A repair is never a first push. The plan was removed.
                    return False
                # The remote object is absent (the normal first push):
                # nothing to match against, so the directory push
                # INCLUDING meta.json is the commit — no conditional
                # commit, no exclusion — and its result is the result of
                # the sync.
                first_push = dict(arguments)
                first_push.update({"action": "push", "path": dir_path})
                return bool(_filesync(first_push).get("ok"))
            # CancelTask commits the plan first. Check the exact version we
            # are about to write, including every retry after a conflict.
            check_acceptance(snapshot)
            if rebase_acceptance is not None:
                # Acceptance owns one decision. Keep peer cancellations, audit
                # records and the rest of the plan from this exact ETag.
                local = copy.deepcopy(snapshot)
                rebase_acceptance(local)
            else:
                local = _read_json(state_path)
            if task_update is not None:
                # A task write owns only this node's delta, not the cached
                # plan or peer progress. Rebase on EACH versioned snapshot,
                # including after a 409, rather than binding stale data to
                # the latest ETag and silently undoing another writer.
                local = copy.deepcopy(snapshot)
                task_id, updates = task_update
                loop = local.get("loop") if isinstance(local.get("loop"), dict) else {}
                if assignment_receipt is not None:
                    # A 409 on the plan can coincide with an ACK, cancellation
                    # or reassignment on the task. Check before staging files.
                    current, error = _remote_meta_snapshot(arguments, f"shared/tasks/{task_id}/meta.json")
                    if error is not None:
                        return False
                    fields = (
                        "task_id", "project_id", "status", "assigned_to", "source_room_id",
                        "room_id", "eventId", "notifyTxn", "project_assignment_base",
                    )
                    if not current or any(current.get(k) != assignment_receipt.get(k) for k in fields):
                        if current:
                            _write_json(_task_state_path(arguments, task_id), current)
                        _write_json(state_path, snapshot)
                        _write_project_plan(_project_dir(arguments, project_id), snapshot)
                        raise ValueError("assignment changed during project repair; check the current task")
                if assignment_base is not None:
                    # Check the original assignment on every CAS attempt. A
                    # concurrent edit to another node can still be rebased.
                    for nodes in (local.get("tasks"), loop.get("tasks")):
                        for node in nodes if isinstance(nodes, list) else []:
                            if not isinstance(node, dict) or node.get("task_id") != task_id:
                                continue
                            current = {key: node.get(key) for key in updates}
                            if (
                                node.get("status") in TERMINAL_TASK_STATUSES
                                or node.get("status") in {"in_progress", "submitted"}
                                or current not in (assignment_base, updates)
                            ):
                                _write_json(state_path, snapshot)
                                _write_project_plan(_project_dir(arguments, project_id), snapshot)
                                return False
                found = False
                for nodes in (local.get("tasks", []), loop.get("tasks", [])):
                    for node in nodes if isinstance(nodes, list) else []:
                        if isinstance(node, dict) and node.get("task_id") == task_id:
                            if updates.get("status") == "submitted" and node.get("status") == "cancelled":
                                # CancelTask writes the project first. Never rebase
                                # a submission onto that decision after a 409.
                                _reject_project_cancellation(arguments, project_id, task_id, snapshot)
                            node.update(updates)
                            found = True
                if not found:
                    return False  # A replan removed this node; do not resurrect it.
            merged = _merge_project_pause_state(local, snapshot, authored_status=authored_status)
            _write_json(state_path, merged)
            if task_update is not None or rebase_acceptance is not None:
                _write_project_plan(_project_dir(arguments, project_id), merged)
        dir_args = dict(arguments)
        dir_args.update({
            "action": "push",
            "path": dir_path,
            "exclude": ["meta.json"],
        })
        if not _filesync(dir_args).get("ok"):
            continue
        if not has_local_meta:
            return True
        commit = _commit_project_meta(project_id, merged, etag)
        if not commit.get("ok"):
            if commit.get("conflict"):
                # The meta changed after the read (a pause or another
                # writer): re-read (versioned), re-merge and re-commit
                # below.
                continue
            if commit.get("registry_miss"):
                # The project has no Controller-registry row: no
                # Controller-side writer can race its meta, so the
                # unconditional directory push — including meta.json — is
                # the safe commit for this registry-less project.
                full_args = dict(dir_args)
                full_args.pop("exclude", None)
                return bool(_filesync(full_args).get("ok"))
            # 428/503/404/405, network, or an unexpected response: fail
            # closed; never degrade to an unconditional push.
            return False
        expected = _project_pause_state(merged)
        verified, _verify_error = _remote_meta_snapshot(arguments, meta_path)
        check_acceptance(verified)
        if _pause_state_missing(expected, verified):
            continue
        if not any(expected.values()):
            # Empty expectation: the re-read must also prove the committed
            # version is still the live one — a pause can land between the
            # commit and the re-read, and a bare "nothing expected" would
            # early-return over it.
            verified_etag, _verify_etag_error = _remote_meta_etag(arguments, meta_path)
            if verified_etag != commit.get("etag"):
                continue
        return True
    # The last project conflict has no next rebase to see cancellation.
    if accepting_task_id:
        latest, _ = _remote_meta_snapshot(arguments, meta_path)
        check_acceptance(latest)
    if task_update is not None and task_update[1].get("status") == "submitted":
        _submission_project_current(arguments, task_update[0], project_id)
    return False


def _pull_task(arguments: dict[str, Any], task_id: str) -> bool:
    existing = _read_json(_task_state_path(arguments, task_id))
    sync_args = dict(arguments)
    sync_args.update({
        "action": "pull",
        "path": f"shared/tasks/{task_id}",
    })
    result = _filesync(sync_args)
    if not result.get("ok"):
        return False
    if existing:
        task = _read_json(_task_state_path(arguments, task_id))
        if task:
            for snake, camel in (
                ("room_id", "roomId"),
                ("assigned_to", "assignedTo"),
                ("project_id", "projectId"),
            ):
                if _first_text(task.get(snake), task.get(camel)):
                    continue
                preserved = _first_text(existing.get(snake), existing.get(camel))
                if preserved:
                    task[snake] = preserved
            _write_task(arguments, task)
    return True


# mc phrases an absent object/prefix with these markers; every other
# failure (network, auth, backend) must stay fail-closed.
_ABSENT_STORAGE_MARKERS = (
    "does not exist",
    "not found",
    "no such key",
    "no such object",
    "nosuchkey",
)


def _remote_task_absent(arguments: dict[str, Any], task_id: str) -> bool:
    """True only when shared storage CONFIRMS the task meta is absent.

    ``pull`` (mc mirror of the task directory) fails for a missing source
    exactly like it fails for a storage outage, so a failed pull on its own
    cannot tell "brand-new task" from "unreadable task". A stat probe on the
    meta object separates them: mc's absence phrasings mean the caller is
    creating the task (first delegation), anything else stays fail-closed.
    """
    probe = dict(arguments)
    probe.update({"action": "stat", "path": f"shared/tasks/{task_id}/meta.json"})
    result = _filesync(probe)
    if result.get("ok"):
        return False
    error = str(result.get("error") or "").lower()
    return any(marker in error for marker in _ABSENT_STORAGE_MARKERS)


def _load_authoritative_task_optional(
    arguments: dict[str, Any], task_id: str
) -> dict[str, Any] | None:
    """W2 round 10 (issue #1467): pull, then read; None when no task exists.

    Same fail-closed pull as ``_load_authoritative_task``: a failed pull
    raises (the caller must not write on a stale local copy). A task that
    is genuinely absent from shared storage is NOT an error here — the
    caller keeps the legacy no-task compatibility while protocol
    enforcement is off — so the absence is reported as ``None`` instead of
    raising.

    F4 (2026-11-26 d41 chain failure): under the task write cutover the
    service row is the write authority, and the S3 meta.json object on
    those stacks is the controller's registration snapshot — agent
    credentials are storage-policy-denied from writing it, so an S3 pull
    refreshes the local copy from a permanently plan-less document and
    every dispatch-side read loses the task_plan ("task not found in
    main task plan"). When the Controller meta endpoint answers in the
    service taskView shape (a row exists), that document is the
    authoritative read and the local copy is refreshed from it; any
    legacy-shape answer, 404, or read failure falls through to the S3
    pull below (byte-identical pre-cutover behaviour on legacy stacks).
    """
    team = str(_runtime_team_name() or "").strip()
    ctrl_doc, _ctrl_etag, _ctrl_error, task_view = _controller_task_meta_read(
        task_id, team
    )
    if task_view and isinstance(ctrl_doc, dict) and ctrl_doc:
        state_path = _task_state_path(arguments, task_id)
        _write_json(state_path, ctrl_doc)
        if not ctrl_doc.get("task_id") and ctrl_doc.get("taskId"):
            ctrl_doc["task_id"] = str(ctrl_doc["taskId"])
        return ctrl_doc
    if not _pull_task(arguments, task_id):
        # A failed pull is ambiguous: a brand-new task has no remote prefix
        # at all (the first delegation), while a storage failure has a
        # remote copy the caller must not overwrite. Only a CONFIRMED
        # absence takes the creation path; everything else fails closed.
        if _remote_task_absent(arguments, task_id):
            return None
        raise ValueError(
            "cannot pull the authoritative task state from shared storage; "
            "refusing to write on a stale local copy (retry)"
        )
    task = _read_json(_task_state_path(arguments, task_id))
    if not task:
        return None
    if not task.get("task_id") and task.get("taskId"):
        task["task_id"] = str(task["taskId"])
    return task


def _load_authoritative_task(arguments: dict[str, Any], task_id: str) -> dict[str, Any]:
    """W2 round 9 (issue #1467): authoritative task read for a
    cross-actor task write.

    _sync_task pushes the WHOLE local task directory (mc mirror), so
    writing on a stale local copy overwrites whatever a newer writer
    persisted: a review written onto a leader's cached submitted/open
    task clobbered a decision_status=frozen with its approval records
    and decision_status_history (the maintainer's round-9 repro). The
    guarded entries (review_task / cancel_task / accept_task_result)
    only ever write a task that already exists in shared storage
    (submitted or in flight), so the pull must succeed: on any failure
    the caller fails closed instead of writing the stale copy back.
    """
    task = _load_authoritative_task_optional(arguments, task_id)
    if task is None:
        raise ValueError("task not found")
    return task


def _remote_task_meta_etag(
    arguments: dict[str, Any], task_id: str
) -> tuple[str | None, str | None]:
    """The ETag of the task meta object (filesync ``etag`` = ``mc stat``).

    (etag, None) present · (None, None) absent · (None, reason) probe
    failure. The task meta is the object every cross-actor task write
    rewrites, so the commit guard compares the version it read with the
    version present immediately before the mirror.
    """
    stat_args = dict(arguments)
    stat_args.update({"action": "etag", "path": f"shared/tasks/{task_id}/meta.json"})
    result = _filesync(stat_args)
    if result.get("ok"):
        etag = result.get("etag")
        if etag:
            return str(etag), None
        return None, "the remote task meta stat returned no etag"
    error = str(result.get("error") or "")
    if "does not exist" in error.lower():
        return None, None
    return None, error


def _remote_task_meta_body(arguments: dict[str, Any], task_id: str) -> dict[str, Any] | None:
    """Read the committed task meta without touching local state."""
    cat_args = dict(arguments)
    cat_args.update({"action": "cat", "path": f"shared/tasks/{task_id}/meta.json"})
    result = _filesync(cat_args)
    if not result.get("ok"):
        return None
    content = result.get("content")
    if not content:
        return None
    try:
        body = json.loads(content)
    except ValueError:
        return None
    return body if isinstance(body, dict) else None


_TASK_META_READ_ATTEMPTS = 3


def _load_authoritative_task_versioned(
    arguments: dict[str, Any], task_id: str
) -> tuple[dict[str, Any], str | None]:
    """Authoritative task plus the ETag of the version it was read under,
    bound together by a bracket read (stat -> pull -> stat).

    The bracket invariant (#1467 round 17 window): ``mc`` has no atomic
    read-with-version, so the pulled body is bracketed by two version
    reads that must agree. Only when the trailing stat repeats the
    leading one is the pulled body the object of that exact version —
    on MinIO every put is a new object version with a new etag, so an
    unchanged etag across the pull proves the body came from that
    version. A body read under a version the trailing stat no longer
    reports is discarded, and the whole bracket is re-read, bounded to
    _TASK_META_READ_ATTEMPTS (a writer in flight on every attempt must
    not loop the read forever).

    This closes the window the previous order left open: the body was
    pulled FIRST and stat-ed AFTER, so a freeze committed between the
    pull and the stat bound the OLD body to the NEW etag — the pre-write
    stat and the post-write read-back both then matched the peer's
    version, and the whole-directory mirror erased the freeze with a
    silent success.

    Every failure is fail-closed — there is no unbound fallback, because
    the guarded commit path writes the whole task directory on top of
    whatever the base is:

    - stat #1 probe error -> refuse: the remote version is unknown, so
      the base cannot be verified (transport errors included);
    - stat #1 confirms the meta absent -> "task not found" (the guarded
      commit path only writes a task that already exists in shared
      storage);
    - pull failure -> refuse: writing on a stale local copy would
      clobber whatever a newer writer persisted;
    - stat #2 probe error -> refuse (same as stat #1);
    - stat #2 != stat #1 (or the object disappeared) -> discard this
      body and re-run the bracket.
    """
    for _ in range(_TASK_META_READ_ATTEMPTS):
        first, error = _remote_task_meta_etag(arguments, task_id)
        if error:
            raise ValueError(
                "cannot read the authoritative task version from shared storage; "
                "refusing to write on an unverified base (retry)"
            )
        if first is None:
            raise ValueError("task not found")
        if not _pull_task(arguments, task_id):
            raise ValueError(
                "cannot pull the authoritative task state from shared storage; "
                "refusing to write on a stale local copy (retry)"
            )
        second, error = _remote_task_meta_etag(arguments, task_id)
        if error:
            raise ValueError(
                "cannot read the authoritative task version from shared storage; "
                "refusing to write on an unverified base (retry)"
            )
        if second is None or second != first:
            # A peer committed between the bracketing stats (the object
            # can even disappear): the pulled body is not bound to any
            # version — discard it and re-read the whole bracket.
            continue
        task = _read_json(_task_state_path(arguments, task_id))
        if not task:
            raise ValueError("task not found")
        if not task.get("task_id") and task.get("taskId"):
            task["task_id"] = str(task["taskId"])
        return task, second
    raise ValueError(
        "cannot bind the task body to the version it was read from: "
        "the task changed concurrently on every read attempt; refusing "
        "to write on an unverified base (retry)"
    )


def _load_authoritative_task_versioned_domain(
    arguments: dict[str, Any], task_id: str, team: str
) -> tuple[dict[str, Any], str | None, bool]:
    """The guarded path's authoritative read with commit-domain
    awareness (#E-1 a++; the project path is unchanged).

    On a task-write-cutover stack the service row is the write authority
    and may have no S3 object at all (the service never writes storage):
    the bracketed S3 read would answer "task not found" or bind the body
    to an S3 ETag the service putTaskMeta can never match (a view-CAS
    digest is the MD5 of the taskView bytes, not of the S3 document
    bytes — the guarded commit would 409 on every attempt and fail
    closed). The Controller meta read in the service taskView shape is
    therefore preferred: its ETag header is in the same domain the
    commit sends as If-Match. Any legacy-shape answer or read failure
    falls back to the bracketed S3 read, keeping the legacy stack
    byte-identical.

    Returns ``(task, base_etag, service_domain)``.
    """
    ctrl_doc, ctrl_etag, _ctrl_error, task_view = _controller_task_meta_read(
        task_id, team
    )
    if task_view and isinstance(ctrl_doc, dict) and ctrl_etag:
        if not ctrl_doc.get("task_id") and ctrl_doc.get("id"):
            ctrl_doc["task_id"] = str(ctrl_doc["id"])
        return ctrl_doc, ctrl_etag, True
    task, base_etag = _load_authoritative_task_versioned(arguments, task_id)
    return task, base_etag, False


def _task_meta_commit_landed(
    arguments: dict[str, Any], task_id: str, task: dict[str, Any]
) -> bool:
    """True when the committed remote meta carries exactly this task.

    Directory mirroring is not atomic, so a peer commit can land between
    the guard stat and the mirror. The post-commit read is the only place
    that can tell whose write is the current one: a mismatch means this
    attempt did not land and the caller must reload, re-apply and retry.
    """
    remote = _remote_task_meta_body(arguments, task_id)
    if remote is None:
        return False
    return json.dumps(remote, sort_keys=True, ensure_ascii=False) == json.dumps(
        task, sort_keys=True, ensure_ascii=False
    )


_TASK_COMMIT_ATTEMPTS = 3


def _commit_task_guarded(
    arguments: dict[str, Any],
    task_id: str,
    mutate: Callable[[dict[str, Any]], Any],
    *,
    action: str,
    metadata_only: bool = False,
    exclude: list[str] | None = None,
    result_paths: list[str] | None = None,
) -> tuple[dict[str, Any], Any, bool]:
    """Load → mutate → commit a task with a version guard (#1467 round 17,
    round 19: the commit itself is conditional).

    A metadata-only update reads just the versioned object and never
    stages a directory mirror. Its caller verifies the intended change
    before publishing the new local copy.

    The default commit mirrors the WHOLE task directory, so writing on a base a
    peer has already replaced erases that peer's write — the reported case
    is a freeze committed between the authoritative pull and the mirror.
    Every attempt reloads the authoritative task (the stat -> pull -> stat
    bracket binds the body to the version it was read under), re-applies
    the caller's mutation on the fresh base, refuses to proceed when the
    base moved before the write (the pre-write stat, kept as a fast
    signal), pushes the derived files WITHOUT the meta, and commits the
    meta conditionally against the version the bracket read observed
    (``_commit_task_meta``, If-Match). The conditional commit is the
    authoritative landing check — there is no post-write read-back: a 409
    means a peer committed during the commit window (from the pre-write
    stat to the endpoint), so the attempt re-reads and re-applies on the
    peer's version; any other refusal fails closed instead of degrading
    to an unconditional push. Exhausted attempts fail closed; a silent
    overwrite is never an outcome.
    """
    team = str(_runtime_team_name() or "").strip()
    last_conflict = "the task changed concurrently"
    for _attempt in range(1, _TASK_COMMIT_ATTEMPTS + 1):
        base_service_domain = False
        if metadata_only:
            # Keep the body paired with its own ETag. A 409 discards both.
            snapshot, base_etag, error = _remote_meta_consistent_read(
                arguments, f"shared/tasks/{task_id}/meta.json"
            )
            if error or not snapshot or not base_etag:
                raise ValueError(f"{action}: cannot verify the existing task")
            task = copy.deepcopy(snapshot)
            try:
                result = mutate(task)
            except ValueError:
                _write_json(_task_state_path(arguments, task_id), snapshot)
                raise
        else:
            task, base_etag, base_service_domain = _load_authoritative_task_versioned_domain(
                arguments, task_id, team
            )
            result = mutate(task)
            if base_service_domain:
                # #E-1 (a++): the base version lives in the service domain
                # (view-CAS ETag = MD5 of the taskView bytes) — the pre-write
                # fast signal must compare against the same domain; the S3
                # stat is a different domain (or absent on a cutover stack)
                # and can never match.
                _, current, current_error, _current_view = _controller_task_meta_read(
                    task_id, team
                )
                if current_error is not None:
                    raise ValueError(
                        f"{action}: cannot verify the authoritative task version before "
                        "the commit; refusing to write (retry)"
                    )
                if base_etag is not None and (current is None or current != base_etag):
                    last_conflict = "a peer committed a newer task version during the commit window"
                    continue
            else:
                current, error = _remote_task_meta_etag(arguments, task_id)
                if error:
                    raise ValueError(
                        f"{action}: cannot verify the authoritative task version before "
                        "the commit; refusing to write (retry)"
                    )
                if base_etag is not None and current != base_etag:
                    last_conflict = "a peer committed a newer task version during the commit window"
                    continue
            _write_task(arguments, task)
            if not _push_task_files(
                arguments,
                task_id,
                exclude=exclude or [],
                result_paths=result_paths,
                include_meta=False,
            ):
                raise ValueError(f"{action}: task sync failed (retry)")
        commit = _commit_task_meta(task_id, task, base_etag, team)
        if not commit.get("ok"):
            if commit.get("conflict"):
                last_conflict = "a peer committed a newer task version during the commit window"
                continue
            raise ValueError(
                f"{action}: the conditional task meta commit failed: "
                f"{commit.get('error') or 'unknown controller error'}; failing "
                "closed (never degrading to an unconditional push)"
            )
        if base_service_domain:
            # #E-1 (a++ Step 4 / F2): same coordination-plane mirror as
            # _sync_task — the service commit landed authoritatively;
            # the S3 meta.json (read by the handoff pending check) is
            # re-pushed unguarded, loud on failure, never failing the
            # commit.
            mirror = _filesync(
                dict(
                    arguments,
                    action="push",
                    path=f"shared/tasks/{task_id}/meta.json",
                )
            )
            if not mirror.get("ok"):
                print(
                    f"teamharness: F2 mirror of task {task_id} meta.json to "
                    f"shared storage failed (the service commit already "
                    f"landed; re-pushed on the next sync): "
                    f"{mirror.get('error')}",
                    file=sys.stderr,
                )
        return task, result, True
    raise ValueError(f"{action}: {last_conflict}; reload and retry")


def _pull_project(arguments: dict[str, Any], project_id: str) -> bool:
    """Pull a project's meta.json from shared storage (single file) so a
    Controller-level write (pause / resume / replan) takes effect on the next
    read.

    Mirrors _pull_task's field-preservation pattern, but for the single
    authoritative file (shared/projects/{id}/meta.json) instead of a task
    directory (E3): plan.md/result.md are derived/data files and the
    Controller only ever writes meta.json. The pull uses a single-file
    `mc cp` (the normalized path has 4 segments, so _normalize_shared_path
    treats it as a file, not a directory), which is an order of magnitude
    cheaper than a directory mirror.

    After the pull, if the authoritative fields (status / tasks / plan_type)
    differ from the pre-pull local copy, plan.md is re-rendered from the new
    meta (D2) so the derived plan document stays consistent with the single
    source of truth. Fields that the remote copy omits (older versions) are
    back-filled from the local copy to avoid clobbering them.

    Returns True on a successful pull (even when the remote object does not
    exist — the pull is best-effort); callers ignore the return value and
    proceed to read local state, which yields "project not found" naturally
    when the project does not exist.
    """
    existing = _read_json(_project_state_path(arguments, project_id))
    sync_args = dict(arguments)
    sync_args.update({
        "action": "pull",
        "path": f"shared/projects/{project_id}/meta.json",
    })
    result = _filesync(sync_args)
    if not result.get("ok"):
        return False
    pulled = _read_json(_project_state_path(arguments, project_id))
    if not pulled:
        return False

    changed = any(pulled.get(key) != existing.get(key) for key in ("status", "tasks", "plan_type"))
    if existing:
        # Back-fill fields the remote copy omits (older versions). String
        # fields use _first_text; reply_route is a dict and must be preserved
        # as-is when the remote omits it.
        for snake, camel in (
            ("source_room_id", "sourceRoomId"),
            ("team_id", "teamId"),
        ):
            if _first_text(pulled.get(snake), pulled.get(camel)):
                continue
            preserved = _first_text(existing.get(snake), existing.get(camel))
            if preserved:
                pulled[snake] = preserved
        if not pulled.get("reply_route") and existing.get("reply_route"):
            pulled["reply_route"] = existing["reply_route"]
        _write_json(_project_state_path(arguments, project_id), pulled)
    if changed:
        _write_project_plan(_project_dir(arguments, project_id), pulled)
    return True


# All four are monkeypatch-sensitive (15-name set); no self-calls, so no
# rebinding to proxies is needed.
refs.define("_sync_task", _sync_task)
refs.define("_sync_project", _sync_project)
refs.define("_pull_task", _pull_task)
refs.define("_pull_project", _pull_project)
refs.define("_load_authoritative_task", _load_authoritative_task)
refs.define("_load_authoritative_task_optional", _load_authoritative_task_optional)

# Rebind to a proxy so a test monkeypatch of server._pull_task is visible
# inside this module (same pattern as taskflow's _write_task).
_pull_task = refs.proxy("_pull_task")


