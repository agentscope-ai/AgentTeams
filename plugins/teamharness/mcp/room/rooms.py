# roomflow room create/list/archive and room meta bindings (-a2: real module)
from __future__ import annotations

import hashlib

import json
import os

import time

from pathlib import Path

from typing import Any

import urllib.error

import urllib.parse

import urllib.request

# Cross-group imports are top-level absolutes (see lifecycle/transitions.py
# note): mcp/ on sys.path keeps one module identity in both load modes.
from mcp.common import refs
from mcp.common.config import _load_runtime_config, _runtime_team_admin_user_id, _section
from mcp.common.identity import _canonical_room_id
from mcp.common.io import _read_json
from mcp.common.payload import _payload, _safe_id, _string_list
from mcp.common.paths import _optional_shared_root
from mcp.roomflow_tool import RoomDescribeDeps, describe_room as _describe_room_impl
from .matrix import (
    _auto_join_task_humans,
    _ensure_matrix_room_members,
    _matrix_env,
    _matrix_invite_to_room,
    _matrix_room_member_user_ids,
    _matrix_user_id,
    _team_human_matrix_ids,
    _team_leader_matrix_id,
)
from .mention import _matrix_target
from mcp.transport.route import _reply_route_from_requester

# Monkeypatch-sensitive (15-name set): resolve at call time.
_write_json = refs.proxy("_write_json")


def _roomflow_room_meta(room_kind: str = "task_room", project_id: str = "", project_key: str = "") -> dict[str, Any]:
    config = _load_runtime_config()
    team = _section(config, "team")
    meta: dict[str, Any] = {
        "schemaVersion": 1,
        "roomKind": room_kind,
        "lifecycle": "persistent" if room_kind == "project_room" else "ephemeral",
        "createdBy": "teamharness",
    }
    if room_kind == "project_room" and project_id:
        meta["projectId"] = project_id
        if project_key:
            meta["projectKey"] = project_key
    team_name = str(team.get("name") or "").strip()
    if team_name:
        meta["teamName"] = team_name

    admin = _section(team, "admin")
    admin_user_id = str(admin.get("matrixUserId") or admin.get("matrix_user_id") or "").strip()
    if admin_user_id:
        admin_meta: dict[str, Any] = {"userId": admin_user_id}
        admin_name = str(admin.get("name") or admin.get("runtimeName") or admin.get("runtime_name") or "").strip()
        if admin_name:
            admin_meta["name"] = admin_name
        meta["teamAdmin"] = admin_meta

    members = team.get("members")
    if isinstance(members, list):
        worker_members: list[dict[str, Any]] = []
        human_members: list[dict[str, Any]] = []
        for member in members:
            if not isinstance(member, dict):
                continue
            user_id = str(member.get("matrixUserId") or member.get("matrix_user_id") or "").strip()
            if not user_id:
                continue
            role = str(member.get("role") or "").strip().lower().replace("_", "-")
            display_name = str(member.get("name") or member.get("runtimeName") or member.get("runtime_name") or "").strip()
            if role in {"team-leader", "teamleader", "leader"}:
                if "leaderWorker" not in meta:
                    leader_meta: dict[str, Any] = {"userId": user_id}
                    if display_name:
                        leader_meta["workerName"] = display_name
                    meta["leaderWorker"] = leader_meta
                continue
            if role == "worker":
                worker_meta: dict[str, Any] = {"userId": user_id}
                if display_name:
                    worker_meta["workerName"] = display_name
                worker_members.append(worker_meta)
                continue
            human_meta: dict[str, Any] = {"userId": user_id}
            if display_name:
                human_meta["name"] = display_name
            human_members.append(human_meta)
        if worker_members:
            meta["workerMembers"] = worker_members
        if human_members:
            meta["humanMembers"] = human_members
    return meta


def _write_matrix_room_meta(room_id: str, content: dict[str, Any]) -> None:
    homeserver, token = _matrix_env("roomflow")
    encoded_room = urllib.parse.quote(room_id, safe="")
    request = urllib.request.Request(
        f"{homeserver}/_matrix/client/v3/rooms/{encoded_room}/state/room.meta/",
        data=json.dumps(content).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="PUT",
    )
    with urllib.request.urlopen(request, timeout=10) as response:
        response.read()


def _read_matrix_room_meta(room_id: str) -> dict[str, Any] | None:
    """Read room.meta; None when it is absent or unreadable."""
    homeserver, token = _matrix_env("roomflow")
    encoded_room = urllib.parse.quote(room_id, safe="")
    request = urllib.request.Request(
        f"{homeserver}/_matrix/client/v3/rooms/{encoded_room}/state/room.meta/",
        headers={"Authorization": f"Bearer {token}"},
        method="GET",
    )
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = json.loads(response.read().decode("utf-8") or "{}")
    except (urllib.error.HTTPError, urllib.error.URLError, TimeoutError, OSError, ValueError):
        return None
    return data if isinstance(data, dict) else None


def _set_room_project(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    """Point room.meta at the canonical project identity after project create.

    The project room is created before the project row exists (the room id is
    part of the create request), so create_task_room can only write the
    caller's readable key. After the service mints the 26-char project_uid,
    projectflow calls this action to make room.meta match the row:
    projectId=project_uid and projectKey=the readable key. Existing meta
    fields (team/member projection) are preserved; a no-op re-sync writes
    nothing.
    """
    room_id = str(payload.get("roomId") or payload.get("room_id") or "").strip()
    project_uid = str(payload.get("projectUid") or payload.get("project_uid") or "").strip()
    project_key = str(payload.get("projectKey") or payload.get("project_key") or "").strip()
    if not room_id.startswith("!"):
        return {"ok": False, "tool": "roomflow", "action": "set_room_project", "error": "roomId must be a Matrix room id"}
    if not project_uid:
        return {"ok": False, "tool": "roomflow", "action": "set_room_project", "error": "projectUid is required"}
    existing = _read_matrix_room_meta(room_id)
    if existing is None:
        meta = _roomflow_room_meta("project_room", project_uid, project_key)
    else:
        meta = existing
        kind = str(meta.get("roomKind") or "").strip()
        if kind and kind != "project_room":
            return {"ok": False, "tool": "roomflow", "action": "set_room_project", "error": f"room.meta roomKind={kind} is not a project room"}
        current_uid = str(meta.get("projectId") or "").strip()
        current_key = str(meta.get("projectKey") or "").strip()
        if current_uid == project_uid and (not project_key or current_key == project_key):
            return {
                "ok": True, "tool": "roomflow", "action": "set_room_project",
                "roomId": room_id, "projectId": project_uid, "projectKey": project_key, "updated": False,
            }
        meta["projectId"] = project_uid
        # The readable key travels alongside the uid so consumers that need
        # the shared/projects/<key> path still have it. When the caller does
        # not know the key, keep an existing projectKey; a stale projectId
        # value (the old key) is never kept as projectKey.
        if project_key:
            meta["projectKey"] = project_key
        elif current_key and current_key != current_uid:
            meta["projectKey"] = current_key
        elif current_uid and current_uid != project_uid:
            meta["projectKey"] = current_uid
        meta["roomKind"] = "project_room"
        meta["lifecycle"] = "persistent"
    try:
        _write_matrix_room_meta(room_id, meta)
    except urllib.error.HTTPError as exc:
        error = exc.read().decode("utf-8", errors="replace")[:200]
        return {"ok": False, "tool": "roomflow", "action": "set_room_project", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "set_room_project", "error": f"Matrix API error: {exc}"}
    return {
        "ok": True, "tool": "roomflow", "action": "set_room_project",
        "roomId": room_id, "projectId": project_uid, "projectKey": project_key, "updated": True,
    }


def _roomflow(arguments: dict[str, Any]) -> dict[str, Any]:
    action = str(arguments.get("action") or "create_task_room")
    payload = _payload(arguments)
    if action == "create_task_room":
        return _create_task_room(arguments, payload)
    if action == "list_rooms":
        return _list_rooms(arguments)
    if action == "describe_room":
        return _describe_room_impl(
            arguments,
            payload,
            RoomDescribeDeps(
                matrix_env=_matrix_env,
                matrix_user_id=_matrix_user_id,
                canonical_room_id=_canonical_room_id,
            ),
        )
    if action == "archive_room":
        return _archive_room(arguments, payload)
    if action == "set_room_project":
        return _set_room_project(arguments, payload)
    return {"ok": False, "tool": "roomflow", "action": action, "error": f"unsupported action: {action}"}


def _task_room_name(value: Any, display_name: Any = "") -> str:
    """Visible task-room name: human label plus a short id, localized.

    The room alias/meta keeps the full project id for identity; this helper
    only controls what humans and Agents see in Matrix, so the opaque id
    alone ("TASK:task-…") no longer becomes the room name.
    """
    raw = str(value or "").strip()
    lowered = raw.lower()
    for prefix in ("task:", "task：", "project:", "project："):
        if lowered.startswith(prefix):
            raw = raw[len(prefix) :].strip()
            break
    if raw.lower().startswith("task-"):
        raw = raw[5:]
    short = raw[:8]
    label = str(display_name or "").strip()
    if len(label) > 28:
        label = label[:28] + "…"
    language = (os.getenv("AGENTTEAMS_LANGUAGE") or os.getenv("LANG") or "zh").lower()
    english = language.startswith("en")
    if not label:
        return f"TASK: {short}" if english else f"任务：{short}"
    return f"TASK: {label} · {short}" if english else f"任务：{label} · {short}"


def _project_room_name(value: Any, display_name: Any = "") -> str:
    """Visible project-room name for the project-owned Matrix room."""
    raw = str(value or "").strip()
    lowered = raw.lower()
    for prefix in ("project:", "project：", "task:", "task："):
        if lowered.startswith(prefix):
            raw = raw[len(prefix):].strip()
            break
    short = raw[:8]
    label = str(display_name or "").strip()
    if len(label) > 28:
        label = label[:28] + "…"
    language = (os.getenv("AGENTTEAMS_LANGUAGE") or os.getenv("LANG") or "zh").lower()
    if language.startswith("en"):
        return f"PROJECT: {label} · {short}" if label else f"PROJECT: {short}"
    return f"项目：{label} · {short}" if label else f"项目：{short}"

def _accountable_user_ids(creator: str = "") -> list[str]:
    """Accountable users (TH-10): the team leader first, then the human
    team members (which include the team admin), deduped, minus the
    creator (the creator is in the task room as its creator)."""
    users: list[str] = []
    leader = _team_leader_matrix_id()
    if leader and leader != creator:
        users.append(leader)
    for user in _team_human_matrix_ids():
        if user and user != creator and user not in users:
            users.append(user)
    return users


def _verify_accountable_in_room(room_id: str, accountable: list[str]) -> dict[str, Any]:
    """Post-create member check (TH-10): every accountable user must be
    joined or invited — an existing invite already counts, which keeps
    repeated create_task_room calls idempotent. Missing users are
    re-invited and reported in ``reInvited``."""
    if not accountable:
        return {"invited": [], "verified": True, "reInvited": []}
    members = set(_matrix_room_member_user_ids(room_id))
    missing = [user for user in accountable if user not in members]
    for user in missing:
        _matrix_invite_to_room(room_id, user)
    return {"invited": list(accountable), "verified": True, "reInvited": missing}


def _create_task_room(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    try:
        raw_project_id = payload.get("projectId") or payload.get("project_id") or payload.get("taskId")
        project_id = _safe_id(raw_project_id, "projectId")
    except ValueError as exc:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": str(exc)}
    task_id = project_id
    display_name = str(payload.get("name") or arguments.get("name") or "").strip()
    room_kind = str(payload.get("roomKind") or payload.get("room_kind") or "task_room").strip()
    if room_kind not in {"task_room", "project_room"}:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": "roomKind must be task_room or project_room"}
    name = _project_room_name(project_id, display_name) if room_kind == "project_room" else _task_room_name(project_id, display_name)
    if not name:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": "projectId is required"}
    source = str(payload.get("source") or "").strip()
    topic = str(payload.get("topic") or "").strip()
    if not topic:
        suffix = f" [source: {source}]" if source else ""
        language = (os.getenv("AGENTTEAMS_LANGUAGE") or os.getenv("LANG") or "zh").lower()
        topic_label = display_name or task_id
        label = "Project room" if room_kind == "project_room" else "Task room"
        label_zh = "项目房间" if room_kind == "project_room" else "任务房间"
        topic = (
            f"{label}: {topic_label}{suffix}"
            if language.startswith("en")
            else f"{label_zh}：{topic_label}{suffix}"
        )
    invite = _string_list(payload.get("invite") if "invite" in payload else arguments.get("invite"))
    admin = str(payload.get("admin") or payload.get("adminUser") or payload.get("admin_user") or _runtime_team_admin_user_id()).strip()
    if admin and admin not in invite:
        invite.append(admin)

    creator = _matrix_user_id()
    # TH-10: accountable users (team leader + human members) must be in
    # the task room: they join the invite pre-create (after the admin),
    # and the post-create check re-invites anyone still missing.
    accountable = _accountable_user_ids(creator)
    for user in accountable:
        if user not in invite:
            invite.append(user)
    power_users: dict[str, int] = {}
    if creator:
        power_users[creator] = 100
    if admin:
        power_users[admin] = 100

    body: dict[str, Any] = {
        "name": name,
        "topic": topic,
        "invite": invite,
        "preset": "trusted_private_chat",
    }
    if power_users:
        body["power_level_content_override"] = {"users": power_users}
    binding = _roomflow_project_room_binding(arguments, payload, project_id)
    if binding.get("error"):
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": binding["error"]}
    room_meta = _roomflow_room_meta(room_kind, project_id)

    base: dict[str, Any] = {
        "ok": True,
        "tool": "roomflow",
        "action": "create_task_room",
        "projectId": project_id,
        "taskId": task_id,
        "roomKind": room_kind,
        "name": name,
        "source": source,
        "topic": topic,
        "invite": invite,
        "content": body,
    }
    if binding.get("projectRoomKey"):
        base["projectRoomKey"] = binding["projectRoomKey"]
    if binding.get("sourceRoomId"):
        base["sourceRoomId"] = binding["sourceRoomId"]
    if binding.get("sender"):
        base["sender"] = binding["sender"]
    existing_room_id = _bound_room_id(binding)
    if existing_room_id:
        base["roomId"] = existing_room_id
        base["target"] = f"room:{existing_room_id}"
        base["reused"] = True
        if arguments.get("dryRun"):
            base["dryRun"] = True
            return base
        try:
            _ensure_matrix_room_members(existing_room_id, invite)
            _write_matrix_room_meta(existing_room_id, room_meta)
            base["accountable"] = _verify_accountable_in_room(existing_room_id, accountable)
            base["membership"] = _auto_join_task_humans(existing_room_id, str(room_meta.get("teamName") or ""))
        except ValueError as exc:
            return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": str(exc)}
        except urllib.error.HTTPError as exc:
            error = exc.read().decode("utf-8", errors="replace")[:200]
            return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: {exc}"}
        return base

    if arguments.get("dryRun"):
        base["dryRun"] = True
        return base

    try:
        homeserver, token = _matrix_env("roomflow")
    except ValueError as exc:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": str(exc)}
    request = urllib.request.Request(
        f"{homeserver}/_matrix/client/v3/createRoom",
        data=json.dumps(body).encode("utf-8"),
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = json.loads(response.read().decode("utf-8") or "{}")
    except urllib.error.HTTPError as exc:
        error = exc.read().decode("utf-8", errors="replace")[:200]
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: {exc}"}
    room_id = str(data.get("room_id") or "")
    if not room_id:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": "Matrix createRoom response missing room_id", "response": data}
    base["roomId"] = room_id
    base["target"] = f"room:{room_id}"
    try:
        _write_matrix_room_meta(room_id, room_meta)
    except urllib.error.HTTPError as exc:
        error = exc.read().decode("utf-8", errors="replace")[:200]
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: {exc}"}
    # TH-10: the room binding is written before the accountable check,
    # so a failed check is retryable through the reuse path instead of
    # creating a second room.
    _write_roomflow_project_room_binding(binding, room_id, base)
    try:
        base["accountable"] = _verify_accountable_in_room(room_id, accountable)
        base["membership"] = _auto_join_task_humans(room_id, str(room_meta.get("teamName") or ""))
    except urllib.error.HTTPError as exc:
        error = exc.read().decode("utf-8", errors="replace")[:200]
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "create_task_room", "error": f"Matrix API error: {exc}"}
    return base


def _roomflow_project_room_binding(arguments: dict[str, Any], payload: dict[str, Any], project_id: str) -> dict[str, Any]:
    source, source_room_id = _external_source_room_ref(payload)
    sender = _external_sender_ref(payload)
    project_room_key = f"project:{project_id}"
    binding: dict[str, Any] = {
        "projectId": project_id,
        "source": source,
        "sourceRoomId": source_room_id,
        "projectRoomKey": project_room_key,
    }
    if sender:
        binding["sender"] = sender
    shared_root = _optional_shared_root(arguments)
    if not shared_root:
        return binding
    digest = hashlib.sha256(project_room_key.encode("utf-8")).hexdigest()[:16]
    path = shared_root / "roomflow" / "project-rooms" / f"{project_id}-{digest}.json"
    record = _read_json(path)
    binding["path"] = path
    binding["record"] = record
    return binding


def _external_source_room_ref(payload: dict[str, Any]) -> tuple[str, str]:
    source = str(payload.get("source") or "").strip().lower()
    if not source or source == "matrix":
        return "", ""
    return source, str(payload.get("sourceRoomId") or payload.get("source_room_id") or "").strip()


def _external_sender_ref(payload: dict[str, Any]) -> str:
    for key in (
        "sender",
        "senderId",
        "sender_id",
        "senderUserId",
        "sender_user_id",
        "sourceUserId",
        "source_user_id",
        "targetUser",
        "target_user",
    ):
        value = str(payload.get(key) or "").strip()
        if value:
            return value
    route = payload.get("replyRoute") or payload.get("reply_route")
    if isinstance(route, dict):
        for key in ("targetUser", "target_user", "sender", "senderId", "sender_id"):
            value = str(route.get(key) or "").strip()
            if value:
                return value
    requester_route = _reply_route_from_requester(payload.get("requester"))
    return str(requester_route.get("target_user") or "").strip()


def _bound_room_id(binding: dict[str, Any]) -> str:
    record = binding.get("record")
    if not isinstance(record, dict):
        return ""
    return str(record.get("roomId") or record.get("room_id") or "").strip()


def _write_roomflow_project_room_binding(binding: dict[str, Any], room_id: str, base: dict[str, Any]) -> None:
    path = binding.get("path")
    if not isinstance(path, Path):
        return
    record = dict(binding.get("record") if isinstance(binding.get("record"), dict) else {})
    record.update(
        {
            "projectId": binding.get("projectId"),
            "source": binding.get("source"),
            "sourceRoomId": binding.get("sourceRoomId"),
            "projectRoomKey": binding.get("projectRoomKey"),
            "roomId": room_id,
            "target": f"room:{room_id}",
            "updatedAt": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "taskId": base.get("taskId"),
            "name": base.get("name"),
        }
    )
    if binding.get("sender"):
        record["sender"] = binding.get("sender")
    if "createdAt" not in record:
        record["createdAt"] = record["updatedAt"]
    _write_json(path, record)


def _list_rooms(arguments: dict[str, Any]) -> dict[str, Any]:
    if arguments.get("dryRun"):
        return {"ok": True, "tool": "roomflow", "action": "list_rooms", "dryRun": True}
    try:
        homeserver, token = _matrix_env("roomflow")
    except ValueError as exc:
        return {"ok": False, "tool": "roomflow", "action": "list_rooms", "error": str(exc)}
    request = urllib.request.Request(
        f"{homeserver}/_matrix/client/v3/joined_rooms",
        headers={"Authorization": f"Bearer {token}"},
        method="GET",
    )
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            data = json.loads(response.read().decode("utf-8") or "{}")
    except urllib.error.HTTPError as exc:
        error = exc.read().decode("utf-8", errors="replace")[:200]
        return {"ok": False, "tool": "roomflow", "action": "list_rooms", "error": f"Matrix API error: HTTP {exc.code}: {error}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "list_rooms", "error": f"Matrix API error: {exc}"}
    rooms = data.get("joined_rooms") if isinstance(data.get("joined_rooms"), list) else []
    return {"ok": True, "tool": "roomflow", "action": "list_rooms", "rooms": rooms, "count": len(rooms)}


def _archive_room(arguments: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    target = str(payload.get("roomId") or payload.get("room_id") or arguments.get("target") or "").strip()
    try:
        target_kind, room_id = _matrix_target(target)
    except ValueError as exc:
        return {"ok": False, "tool": "roomflow", "action": "archive_room", "error": str(exc)}
    if target_kind != "room":
        return {"ok": False, "tool": "roomflow", "action": "archive_room", "error": "archive_room requires a Matrix room target"}
    base = {"ok": True, "tool": "roomflow", "action": "archive_room", "roomId": room_id, "target": f"room:{room_id}"}
    if arguments.get("dryRun"):
        base["dryRun"] = True
        return base
    controller = os.getenv("AGENTTEAMS_CONTROLLER_URL", "").strip().rstrip("/")
    token = os.getenv("AGENTTEAMS_AUTH_TOKEN", "").strip()
    if not token:
        try:
            token = Path(os.environ["AGENTTEAMS_AUTH_TOKEN_FILE"]).read_text().strip()
        except (OSError, KeyError):
            pass
    if not controller or not token:
        return {"ok": False, "tool": "roomflow", "action": "archive_room", "error": "Controller archive capability and your Agent credential are required; leaving a room is not task archival"}
    encoded_room = urllib.parse.quote(room_id, safe="")
    request = urllib.request.Request(
        f"{controller}/api/v1/task-rooms/{encoded_room}/archive",
        data=b"{}",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(request, timeout=10):
            pass
    except urllib.error.HTTPError as exc:
        exc.close()
        return {"ok": False, "tool": "roomflow", "action": "archive_room", "error": f"Controller archive failed: HTTP {exc.code}"}
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return {"ok": False, "tool": "roomflow", "action": "archive_room", "error": f"Controller archive request failed: {type(exc).__name__}"}
    base["archived"] = True
    return base


def _runtime_team_room_id() -> str:
    team = _section(_load_runtime_config(), "team")
    return str(team.get("teamRoomId") or team.get("team_room_id") or "").strip()
