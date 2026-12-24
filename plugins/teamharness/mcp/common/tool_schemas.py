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
            "For same-agent Project Work handoff from any requester/source "
            "session into a Matrix task room, use the PROJECT_REQUESTED "
            "self-trigger payload with sender.session and target.session; the "
            "tool sends a Matrix event with a TeamHarness trigger marker so "
            "the target task room receives it as the current event. "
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
                    "description": "Delivery target channel: matrix for Matrix room sends and PROJECT_REQUESTED task-room triggers, or an external channel such as dingtalk for external sends.",
                },
                "sender": {
                    "type": "object",
                    "description": (
                        "Source Matrix account and requester/source session for "
                        "same-agent self-trigger handoff. For PROJECT_REQUESTED, "
                        "sender.agent must be the current runtime Matrix user id "
                        "such as @leader:matrix.local, not a role name like "
                        "leader or a workspace name like default."
                    ),
                    "additionalProperties": True,
                    "properties": {
                        "agent": {
                            "type": "string",
                            "description": (
                                "Current runtime Matrix user id for the sender, "
                                "for example @leader:matrix.local. Must match "
                                "agentId for PROJECT_REQUESTED self-trigger."
                            ),
                        },
                        "session": {
                            "type": "object",
                            "additionalProperties": True,
                            "properties": {
                                "channel": {"type": "string"},
                                "id": {"type": "string"},
                            },
                        },
                    },
                },
                "target": {
                    "type": "string",
                    "description": (
                        "Matrix room or user target for cross-room sends, for example user:@leader:domain or "
                        "room:!room:domain. For PROJECT_REQUESTED self-trigger, "
                        "pass the target task room as a room:!room:domain string."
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
                        "Required for PROJECT_REQUESTED; do not put the route "
                        "only in message text."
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
                        "Current runtime Matrix user id, for example "
                        "@leader:matrix.local. For PROJECT_REQUESTED, this "
                        "must match sender.agent; do not pass role names such "
                        "as leader or workspace names such as default."
                    ),
                },
                "type": {
                    "type": "string",
                    "enum": ["PROJECT_REQUESTED", "REVISION_REQUEST"],
                    "description": "Top-level message type alias. PROJECT_REQUESTED is the v1 allowlisted self-trigger type. REVISION_REQUEST is the wake-semantic type used to ask a worker to rework a rejected submission: in API coordination mode it is delivered without the progress_only projection flag so the target worker wakes on it.",
                },
                "message": {
                    "oneOf": [
                        {
                            "type": "object",
                            "required": ["type", "text"],
                            "additionalProperties": True,
                            "properties": {
                                "type": {
                                    "type": "string",
                                    "enum": ["PROJECT_REQUESTED"],
                                    "description": "Trigger type. v1 only allows PROJECT_REQUESTED.",
                                },
                                "text": {
                                    "type": "string",
                                    "description": "Synthetic current-event body to enqueue in the target Matrix task room.",
                                },
                            },
                        },
                        {"type": "string"},
                    ],
                    "description": (
                        "Message body. For PROJECT_REQUESTED handoff, pass a "
                        "JSON object with type and text, not a serialized JSON "
                        "string. Serialized JSON object strings are accepted "
                        "only for compatibility."
                    ),
                },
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
            "isolation: create a dedicated room for a project or quick task, "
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
                    "description": "Safe task id or compatibility project id used when projectId is omitted.",
                },
                "projectId": {
                    "type": "string",
                    "description": "Project reference: the readable project key on create (shared/projects/{projectId}), or the service-minted project_uid. Project task rooms are named from the human title plus a short project id (localized) and reused only by this id; after project create room.meta stores projectId=project_uid and projectKey=the readable key.",
                },
                "name": {
                    "type": "string",
                    "description": "Human-readable title for create_task_room. When projectId is present, the Matrix room name uses the localized title plus a short project id.",
                },
                "source": {
                    "type": "string",
                    "description": "Optional requester/source label such as matrix, dingtalk, or wechat. Source metadata is kept for context only and does not decide task-room reuse.",
                },
                "sourceRoomId": {
                    "type": "string",
                    "description": "Optional original requester room/conversation id kept as metadata for project/requester routing.",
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
    "projectflow": {
        "description": (
            "Manage explicitly requested Project Work, never ordinary direct replies. "
            "For ordinary task requests use task create/plan, including multiple workers "
            "or dependencies. Manage existing projects, including DAG and Loop "
            "plans, query ready nodes, and record loop iterations. "
            "start_project combines task-room creation, "
            "initial DAG storage and first ready assignments; supply create_project "
            "fields plus tasks with specs for initially ready nodes. complete_project persists the "
            "terminal state locally and syncs it to shared storage before "
            "the PROJECT_COMPLETED event is emitted; if that sync fails the "
            "action returns a retryable failure with the event withheld, so "
            "retry it once storage recovers."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": [
                        "start_project",
                        "advance_project",
                        "create_project",
                        "create_quick_project",
                        "resolve_project",
                        "plan_dag",
                        "plan_loop",
                        "ready_nodes",
                        "ready_loop_nodes",
                        "record_loop_iteration",
                        "accept_task_result",
                        "mark_requester_report_sent",
                        "pause_project",
                        "resume_project",
                        "complete_project",
                        "list_events",
                    ],
                    "description": "Project operation to perform.",
                },
                "team": {
                    "type": "string",
                    "description": "For list_events: team whose S2 event stream to read (default: the current runtime team).",
                },
                "since": {
                    "type": "string",
                    "description": "For list_events: RFC3339 timestamp; only events with occurred_at >= since.",
                },
                "types": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "For list_events: filter by event_type (the closed SIG-* markers).",
                },
                "taskId": {
                    "type": "string",
                    "description": "For list_events: only events for this task_id.",
                },
                "cursor": {
                    "type": "string",
                    "description": "For list_events: opaque pagination cursor from a previous next_cursor.",
                },
                "limit": {
                    "type": "integer",
                    "description": "For list_events: page size (default 50, max 200).",
                },
                "recent": {
                    "type": "boolean",
                    "description": (
                        "For list_events: opt into the mtime-sorted "
                        "recent-window fast path (#1702) — read only the "
                        "most-recently-written max(20, 4 x limit) live "
                        "event files and serve pages newest-first; "
                        "'approximate' is true when the window does not "
                        "cover every live file (see "
                        "contracts/signal-mapping.json 'retention')."
                    ),
                },
                "projectId": {
                    "type": "string",
                    "description": "Readable project key (shared/projects/{projectId}) used on create; the service mints the canonical project_uid (26-char Crockford ULID). project uid/key/alias references are resolved server-side before use.",
                },
                "payload": {
                    "type": "object",
                    "description": "Project payload; flat arguments are also accepted.",
                    "additionalProperties": True,
                },
                "tasks": {
                    "type": "array",
                    "description": "DAG or Loop task nodes. Each node needs taskId (or task_id), not id; use parentTaskId for a subtask's parent, assignedTo for its Worker and dependsOn for execution prerequisites. A coordinating parent is not delegated to a Worker.",
                    "items": {
                        "type": "object",
                        "properties": {
                            "taskId": {"type": "string", "description": "Required safe task identifier (task_id is also accepted)."},
                            "title": {"type": "string"},
                            "assignedTo": {"type": "string"},
                            "dependsOn": {"type": "array", "items": {"type": "string"}},
                            "parentTaskId": {"type": "string"},
                        },
                        "additionalProperties": True,
                    },
                },
                "taskId": {
                    "type": "string",
                    "description": "For plan_loop, the task the loop iterates; recorded in the loop dict as task_id and checked against the task meta.",
                },
                "loopId": {
                    "type": "string",
                    "description": "For plan_loop, the Loop CRD identity recorded as the consistency anchor in the loop dict; the CRD itself is not read by plan_loop. When omitted, the anchor of the existing loop is preserved on re-plans.",
                },
                "replyRoute": {
                    "type": "object",
                    "description": "Requester route for accepted outcome reports from external or cross-session requests.",
                    "additionalProperties": True,
                },
                "sourceRoomId": {
                    "type": "string",
                    "description": "Stable external requester room/conversation id to persist with external project and task state.",
                },
                "spec": {
                    "type": "string",
                    "description": "For start_project, the shared original contract materialized into each execution leaf's spec; leaf specs still define their own assignments.",
                },
                "report": {
                    "type": "string",
                    "description": "Verified final user report for complete_project; saved before terminal state and delivery.",
                },
                "accepted": {
                    "type": "boolean",
                    "description": (
                        "For accept_task_result, false records revision for a "
                        "SUCCESS result. REVISION_NEEDED remains revision, while "
                        "BLOCKED and INTERRUPTED remain blocked."
                    ),
                },
                "submissionId": {
                    "type": "string",
                    "description": (
                        "Current submit_task identity required by normal "
                        "accept_task_result requests. Only migration of a "
                        "persisted legacy submission without an identity may omit it."
                    ),
                },
                "publishArtifacts": {
                    "type": "boolean",
                    "description": "For accept_task_result or complete_project, true explicitly publishes project artifacts immediately. Default is false so callers can publish after the requester report message exists.",
                },
                "workspaceDir": {
                    "type": "string",
                    "description": "Runtime workspace containing shared/projects.",
                },
            },
            "additionalProperties": True,
        },
    },
    "taskflow": {
        "description": (
            "Compatibility operations for existing legacy tasks and attention governance. For new main-task collaboration use the task tool or agt task CLI. Project is optional existing membership, never created implicitly. "
            "For advance_task pass mainTaskId; for accept_task_result pass payload {mainTaskId, taskId, submissionId, resultStatus, accepted}. "
            "leader delegates and checks tasks; worker or remote-member "
            "acknowledges and submits results; a leader can also ACK and submit its own assigned subtasks. worker or leader raises in-flight "
            "attention (approval / decision / escalation) with request_attention. "
            "Do not use for direct questions, readiness checks, or ordinary "
            "conversation."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "role": {
                    "type": "string",
                    "enum": ["leader", "worker", "remote-member"],
                    "description": "Caller TeamHarness role; inferred from runtime config when omitted.",
                },
                "action": {
                    "type": "string",
                    "enum": [
                        "start_task",
                        "advance_task",
                        "accept_task_result",
                        "complete_task",
                        "delegate_task",
                        "ack_task",
                        "submit_task",
                        "check_task",
                        "cancel_task",
                        "report_progress",
                        "checkpoint_task",
                        "request_attention",
                        "review_task",
                    ],
                    "description": (
                        "Task lifecycle operation. checkpoint_task saves payload.checkpoint with the next version, completed_steps, remaining_steps, operation (id/state/evidence), persisted artifacts (key/sha256/size), and optional saved result and pending delivery. Persist artifacts first; this action verifies their digests. "
                        "Use before/after an external side effect and at step boundaries. submit_task saves its own canonical "
                        "result. Call it directly after prior operations are verified. report_progress records a "
                        "non-terminal progress note on an in-flight task (state "
                        "unchanged, no leader notification). request_attention "
                        "pulls a human decision (kind: approval / decision / "
                        "escalation / other) out of the group chat while the task "
                        "is still in flight. Pass payload.resolved=true to close "
                        "the open record of that kind (no new ping); the call is "
                        "rejected when no record of that kind exists. "
                        "review_task records a critic/leader review (verdict: "
                        "pass / fail, optional note and scorecard) on a "
                        "submitted task; the reviewer must differ from the "
                        "submitting identity. With the protocol.enforce switch "
                        "on, delegate_task requires payload.decisionClass "
                        "(r1..r6) and unanswered attention re-requests stall "
                        "the task (2 -> decision_status blocked, 3 -> frozen; "
                        "only a resolved approval record unfreezes a frozen "
                        "task). Operator contract: closing a kind=approval "
                        "record (and unfreezing a frozen task) requires a "
                        "trusted human runtime role (AGENTTEAMS_AGENT_ROLE=human "
                        "or member.role=human in the runtime config); a caller "
                        "without a trusted role is denied by design — payload "
                        "role / channel / decider / evidence strings are "
                        "provenance, never authority."
                    ),
                },
                "projectId": {
                    "type": "string",
                    "description": "Project reference for the delegated task: project_uid or owner-scoped project key. The service resolves it within the caller's scope (ambiguous key/alias in two addressable scopes -> 409) and the task joins the canonical project_uid.",
                },
                "taskId": {
                    "type": "string",
                    "description": "Safe task id used under shared/tasks/{taskId}.",
                },
                "submissionId": {
                    "type": "string",
                    "description": (
                        "Current submit_task identity required when cancel_task "
                        "resolves a normal submitted result."
                    ),
                },
                "payload": {
                    "type": "object",
                    "description": (
                        "Task payload; flat arguments are also accepted. "
                        "advance_task requires mainTaskId. accept_task_result "
                        "requires mainTaskId (the coordinating main), taskId "
                        "(the execution subtask), submissionId, resultStatus "
                        "and accepted. request_attention additionally accepts "
                        "nmh {kind:'nmh_question', node, index, total, phase, "
                        "options?, suggested?, expires_at?, options_echo?} — the "
                        "optional NMH structured envelope that lands on the "
                        "record; and, on the terminal answer (nmh.phase='lock' "
                        "or nmh.index==nmh.total), nmhLock {nodes:[{id,status,"
                        "answer}], spec_ref?} to persist task.nmhLock."
                    ),
                    "additionalProperties": True,
                },
                "mainTaskId": {
                    "type": "string",
                    "description": "Coordinating main Task ID, required for advance_task and accept_task_result; distinct from the execution taskId.",
                },
                "spec": {
                    "type": "string",
                    "description": "Original request for start_task; execution contract for delegate_task.",
                },
                "summary": {
                    "type": "string",
                    "description": "Required non-blank result summary for submit_task, including when resultMarkdown is supplied.",
                },
                "report": {
                    "type": "string",
                    "description": "Required verified final report text for complete_task; saves the main Task result and notifies the requester.",
                },
                "resultMarkdown": {
                    "type": "string",
                    "description": (
                        "Optional complete result.md body saved with submit_task. "
                        "Omit to preserve an existing report; retries require identical text."
                    ),
                },
                "deliverables": {
                    "type": "array",
                    "description": "Shared deliverable paths included in submit_task.",
                    "items": {"type": "string"},
                },
                "conclusions": {
                    "type": "array",
                    "description": (
                        "Completion-report conclusions for submit_task: 3-5 "
                        "short one-line strings (what was done, verified, or "
                        "left open). Fewer than 3 warns by default and is "
                        "rejected when AGENTTEAMS_TASK_CONCLUSIONS_STRICT is "
                        "on; more than 5 are all recorded on the task meta, "
                        "but the completion event shows the first 5 with a "
                        "pointer to shared/tasks/{taskId}/meta.json."
                    ),
                    "items": {"type": "string"},
                },
                "reason": {
                    "type": "string",
                    "description": "Required cancellation reason for cancel_task.",
                },
                "replacementTaskId": {
                    "type": "string",
                    "description": "Optional replacement task id for cancel_task.",
                },
                "assignedTo": {
                    "type": "string",
                    "description": "Worker Matrix id or stable member name assigned to delegate_task.",
                },
                "roomId": {
                    "type": "string",
                    "description": "Required for delegate_task: Matrix task room id. Can also be passed as payload.roomId.",
                },
                "decisionClass": {
                    "type": "string",
                    "description": "Use r3 for delegate_task, including first assignment. Other classes: r1 result acceptance, r2 cancellation, r4 loop review, r5 project lifecycle, r6 attention escalation. Required while protocol.enforce is on.",
                },
                "workspaceDir": {
                    "type": "string",
                    "description": "Runtime workspace containing shared/tasks.",
                },
            },
            "additionalProperties": True,
        },
    },
    "checklist": {
        "description": (
            "Task checklist — the service-policy gate. 'get' reads the "
            "entries with the done/total counters and the current task "
            "version; 'write' replaces the whole list (max 50 entries, "
            "each text max 500 characters; an empty list clears the "
            "checklist). A non-empty checklist blocks task.accept until "
            "done == total (the accept fails with checklist_incomplete). "
            "Pass baseVersion from a fresh 'get' for the CAS gate; a "
            "stale baseVersion fails with conflict_version."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "action": {
                    "type": "string",
                    "enum": ["write", "get"],
                    "description": "write replaces the checklist; get reads it.",
                },
                "taskId": {
                    "type": "string",
                    "description": "Safe task id.",
                },
                "items": {
                    "type": "array",
                    "items": {
                        "type": "object",
                        "properties": {
                            "text": {
                                "type": "string",
                                "description": "Entry text (max 500 characters).",
                            },
                            "done": {
                                "type": "boolean",
                                "description": "Whether the entry is finished.",
                            },
                        },
                        "required": ["text"],
                    },
                    "description": "write only: full replacement list; [] clears the checklist.",
                },
                "baseVersion": {
                    "type": "integer",
                    "description": "write only: CAS gate (If-Match task version from a fresh get); omit to write unconditionally.",
                },
            },
            "required": ["action", "taskId"],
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

