# TOOL_SCHEMAS registration table for the MCP tools.
from __future__ import annotations

from typing import Any
from mcp.common.task_cli import TASK_SCHEMA

TOOL_SCHEMAS: dict[str, dict[str, Any]] = {
    "task": TASK_SCHEMA,
    "health": {
        "description": (
            "Check TeamHarness MCP server availability and basic tool wiring. "
            "This is not runtime worker health, QwenPaw process health, storage "
            "status, or controller readiness."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {},
            "additionalProperties": True,
        },
    },
    "message": {
        "description": (
            "Send a TeamHarness message only when the output must leave the "
            "current runtime conversation: Matrix cross-room sends, external "
            "cross-channel sends, or requester replyRoute/cross-session reports. "
            "Do not use this tool for normal replies in the current room/session; "
            "answer directly instead."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["send"],
                    "description": "Only send is supported.",
                },
                "channel": {
                    "type": "string",
                    "description": "Delivery target channel: matrix for Matrix room sends, or an external channel such as dingtalk for external sends.",
                },
                "target": {
                    "type": "string",
                    "description": (
                        "Matrix room or user target for cross-room sends, for example user:@leader:domain or "
                        "room:!room:domain."
                    ),
                },
                "taskId": {
                    "type": "string",
                    "description": "Task that owns a long report when sending to a different room. Omit for non-task messages or when sending directly to the task room.",
                },
                "replyRoute": {
                    "type": "object",
                    "description": (
                        "Structured requester route for cross-session reports. "
                    ),
                    "additionalProperties": True,
                    "properties": {
                        "channel": {"type": "string"},
                        "target": {"type": "string"},
                        "targetUser": {"type": "string"},
                        "targetSession": {"type": "string"},
                        "mentionSender": {"type": "boolean"},
                    },
                },
                "targetUser": {
                    "type": "string",
                    "description": "External-channel recipient user id; required for non-Matrix sends.",
                },
                "targetSession": {
                    "type": "string",
                    "description": "External-channel session id; required for non-Matrix sends.",
                },
                "agentId": {
                    "type": "string",
                    "description": (
                        "Current runtime Matrix user id."
                    ),
                },
                "message": {"oneOf": [{"type": "string"}, {"type": "object"}]},
                "text": {
                    "type": "string",
                    "description": "Plain message text for ordinary cross-room or external sends. message and body aliases are also accepted.",
                },
                "requesterReplyRoute": {
                    "type": "object",
                    "additionalProperties": True,
                    "description": "Original requester route supplied by the runtime; preserve it across handoffs.",
                },
                "tasks": {
                    "type": "array",
                    "description": "For Manager-to-Leader handoff, register each original main Task before delivery. Pass an array, not serialized JSON; preserve taskId, title and complete spec.",
                    "items": {
                        "type": "object",
                        "required": ["taskId", "title", "spec"],
                        "properties": {
                            "taskId": {"type": "string"},
                            "title": {"type": "string"},
                            "spec": {"type": "string"},
                        },
                    },
                },
                "dryRun": {
                    "type": "boolean",
                    "description": "Return the resolved payload without sending.",
                },
                "mentionSender": {
                    "type": "boolean",
                    "description": "For DingTalk requester reports, mention the original sender when session metadata has sender_staff_id.",
                },
            },
            "additionalProperties": True,
        },
    },
    "roomflow": {
        "description": (
            "Manage Matrix task rooms for TeamHarness execution-channel "
            "isolation: create a dedicated room for a task, "
            "list joined rooms, describe one Matrix room by room name/topic/tags, "
            "or archive a task room. Task rooms are internal Leader/Worker "
            "execution channels, not requester reply channels."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["create_task_room", "list_rooms", "describe_room", "archive_room"],
                    "description": "Room operation to perform.",
                },
                "taskId": {
                    "type": "string",
                    "description": "Stable task id for task room reuse.",
                },
                "name": {
                    "type": "string",
                    "description": "Human-readable title for create_task_room. When taskId is present, Matrix room name uses TASK：<taskId>.",
                },
                "source": {
                    "type": "string",
                    "description": "Optional requester/source label such as matrix, dingtalk, or wechat. Source metadata is kept for context only and does not decide task-room reuse.",
                },
                "sourceRoomId": {
                    "type": "string",
                    "description": "Optional original requester room/conversation id kept as metadata for task/requester routing.",
                },
                "sender": {
                    "type": "string",
                    "description": "Optional original external sender identity kept as metadata. It does not decide task-room reuse.",
                },
                "topic": {
                    "type": "string",
                    "description": "Optional Matrix room topic. Defaults to a task-room topic.",
                },
                "invite": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Matrix user ids to invite. A comma-separated string is also accepted.",
                },
                "admin": {
                    "type": "string",
                    "description": "Optional Team Admin Matrix user id to invite and grant power level 100.",
                },
                "roomId": {
                    "type": "string",
                    "description": "Matrix room id for describe_room or archive_room, with or without room: prefix.",
                },
                "sessionId": {
                    "type": "string",
                    "description": "Matrix session id accepted by describe_room, for example matrix:!room:domain.",
                },
                "payload": {
                    "type": "object",
                    "description": "Room payload; flat arguments are also accepted.",
                    "additionalProperties": True,
                },
                "dryRun": {
                    "type": "boolean",
                    "description": "Return the resolved room operation without calling Matrix.",
                },
            },
            "additionalProperties": True,
        },
    },
    "filesync": {
        "description": (
            "Explicitly list, stat, pull, push, cat, or delete TeamHarness "
            "shared artifacts under shared/ or read-only global-shared. "
            "Use this for deliberate shared file operations, not periodic "
            "workspace sync or runtime package updates."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["list", "stat", "pull", "push", "cat", "delete"],
                    "description": (
                        "Shared artifact operation to perform. cat reads one "
                        "remote object (content) without touching local "
                        "state; delete removes one remote object (the "
                        "retention sweep uses it for the mirror prune)."
                    ),
                },
                "path": {
                    "type": "string",
                    "description": "Relative path beginning with shared/ or global-shared/.",
                },
                "workspaceDir": {
                    "type": "string",
                    "description": "Runtime workspace containing the shared/ tree; usually inferred.",
                },
                "storage": {
                    "type": "object",
                    "description": "Optional storage prefixes such as sharedPrefix or globalSharedPrefix.",
                    "additionalProperties": True,
                },
                "exclude": {
                    "type": "array",
                    "description": "Optional patterns excluded during push.",
                    "items": {"type": "string"},
                },
                "dryRun": {
                    "type": "boolean",
                    "description": "Return the mc command without executing it.",
                },
            },
            "additionalProperties": True,
        },
    },
    "artifact": {
        "description": (
            "Publish a workspace file or an ordered image album to a Matrix room. "
            "Use this for explicit user-visible room files, not shared storage sync. "
            "The file path must be relative to workspaceDir and must not escape it."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["publish_file", "publish_album"],
                    "description": "publish_file sends one file in one message. publish_album sends multiple images in one message. The Leader can choose either or combine them according to user preferences.",
                },
                "images": {
                    # DeepSeek rejects array bounds during discovery. publish_album enforces them.
                    "type": "array",
                    "description": "Provide 2 to 20 ordered PNG, JPEG, GIF or WebP images for publish_album. First is the cover.",
                    "items": {"type": "object", "required": ["path"], "properties": {
                        "path": {"type": "string"}, "filename": {"type": "string"}, "caption": {"type": "string"}
                    }},
                },
                "path": {
                    "type": "string",
                    "description": "Workspace-relative file path, for example reports/summary.md or shared/tasks/task-001/result.md.",
                },
                "filename": {
                    "type": "string",
                    "description": "Optional display filename for the Matrix room file. Defaults to the source basename.",
                },
                "target": {
                    "type": "string",
                    "description": "Matrix room target, for example room:!room:domain.",
                },
                "roomId": {
                    "type": "string",
                    "description": "Matrix room id target, with or without room: prefix.",
                },
                "parentEventId": {
                    "type": "string",
                    "description": "Optional Matrix text event id. A single file attaches to it. An album replies to it.",
                },
                "attachmentParentEventId": {
                    "type": "string",
                    "description": "Alias for parentEventId.",
                },
                "matrixAttachmentParentEventId": {
                    "type": "string",
                    "description": "Alias for parentEventId.",
                },
                "replyRoute": {
                    "type": "object",
                    "description": "Optional Matrix replyRoute whose targetSession identifies the target room.",
                    "additionalProperties": True,
                },
                "workspaceDir": {
                    "type": "string",
                    "description": "Runtime workspace containing the file.",
                },
                "taskId": {
                    "type": "string",
                    "description": "Optional task id whose requester/leader the publish summary should mention when no parent event sender is resolvable.",
                },
                "mentions": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Optional full Matrix user ids (@localpart:domain) to mention in the attachment caption. Invalid values are dropped; short names are not expanded.",
                },
                "caption": {
                    "type": "string",
                    "description": "Optional natural reply to the user. It appears in the same Matrix message immediately before the attachment.",
                },
                "publishId": {
                    "type": "string",
                    "description": "Optional caller-chosen id for this publish. Retries of a failed or lost publish must reuse the same value (or omit it) so the homeserver deduplicates the same room+filename+content; pass a fresh value to deliberately re-notify on unchanged content.",
                },
            },
            "additionalProperties": True,
        },
    },
    "build_review_context": {
        "description": (
            "Assemble the review context for one task: exactly two ref "
            "classes — S2 signal refs (the closed SIG-* event types "
            "emitted for this task, read from the local events mirror) "
            "and artifact refs (the task's deliverables and result_path). "
            "Group history and chat noise are never included; a task with "
            "no refs returns an empty set, not an error. Read-only and "
            "local: this tool never contacts Matrix."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "taskId": {
                    "type": "string",
                    "description": "Safe task id used under shared/tasks/{taskId}.",
                },
                "team": {
                    "type": "string",
                    "description": "Team whose S2 event stream to read (default: the current runtime team).",
                },
                "workspaceDir": {
                    "type": "string",
                    "description": "Runtime workspace containing shared/; usually inferred.",
                },
            },
            "additionalProperties": True,
        },
    },
}


