---
name: teamharness-communication
description: "Use for TeamHarness message delivery details after a flow has decided a message must be sent: current-session reply, NO_REPLY, cross-room/cross-channel message tool payloads, and requester replyRoute reports. Do not use to choose work mode, create rooms, delegate, check, or accept tasks."
---

# Communication

This skill expands the TEAMS.md Communication Contract.


For ordinary direct replies and lightweight one-off answers in the current
room/session, answer directly. Use the `message` MCP tool only when a message
must leave the current runtime conversation.

Use `NO_REPLY` exactly when the current event is a low-information
acknowledgement, self echo, or non-actionable mention-only message. Do not add
extra explanation to `NO_REPLY`.

Prevent ping-pong loops. Do not let acknowledgements, mention-only messages, or
same-room status echoes create repeated cross-room or cross-agent replies.

## Channel / Room Selection Protocol

Use this protocol after another TeamHarness flow has already decided that a
message should be sent.

1. If the reply belongs in the current runtime session, answer directly.
2. If a task requester report is needed, prefer the task's `reply_route`.
3. Use the Task room for task-visible coordination: task request messages,
   Worker assignments, Worker completion/blocker reports, and downstream
   delegation notices.
4. If the selected destination is an external channel, another Matrix room, or
   another runtime session, use the `message` MCP tool.
5. If the destination is missing or ambiguous, do not guess. Restore    task state first, or ask for the missing routing detail.

Use the Source channel / requester room for direct replies and requester-facing
reports only when the current session or recorded `reply_route` points there.
Use a task `reply_route` for requester-facing reports.

Do not treat a Task room assignment, Worker completion, Worker blocker report,
or downstream delegation as a requester report unless the recorded requester
route is exactly that current room.

## Requester Report Delivery Protocol

Use this protocol only after task state says a requester report is needed,
for example after final acceptance or a blocker that requires the requester to
act. Keep ordinary intermediate progress in the Task room; do not wake a
Manager to supervise each step. When the verified final requester report is
pending, delivery to that requester route is mandatory.

Prefer `reply_route`:

```json
{
  "channel": "dingtalk",
  "target_user": "sender_001",
  "target_session": "aaaaaaaa"
}
```

Matrix DM requester reports use the same route shape, with `targetSession`
pointing at the original DM room:

```json
{
  "channel": "matrix",
  "target_user": "@admin:matrix.local",
  "target_session": "!admin-dm:matrix.local"
}
```

For Matrix DM-originated tasks, `requester=@user` is identity only. It is not
enough to deliver a requester report after the Leader wakes up in a Task room.
Use the persisted Matrix `reply_route` and send to its `target_session`.

For legacy tasks without `reply_route`, parse `requester` only when it uses a
known encoding:

| Legacy requester | Delivery |
|---|---|
| `matrix:!roomid:domain` | `message` with `channel: "matrix"` and `target: "room:!roomid:domain"` |
| `dingtalk:{user_id}:{session_id}` | `message` with `channel: "dingtalk"`, `targetUser`, and `targetSession` |

Do not guess missing channel, user, room, or session values. If a legacy Matrix
requester points at the current room/session, answer directly instead of using
the `message` tool.

## Message Tool Protocol

Use the `message` MCP tool only for explicit cross-room, cross-channel, or
cross-session sends. Do not use it for normal replies in the current
room/session; answer directly instead.

Use the recorded `replyRoute` to deliver the verified task report.

Requester reports are usually informational. Do not use Matrix mention syntax
for descriptive owners, executors, reviewers, or participants in the report
body. Use plain names unless the report intentionally asks that member to
respond or take action.

```json
{
  "action": "send",
  "replyRoute": {
    "channel": "dingtalk",
    "targetUser": "sender_001",
    "targetSession": "aaaaaaaa"
  },
  "text": "<verified task report>"
}
```

Keep the returned Matrix `messageId` when the requester report is sent to a
Matrix room. Use that id as `parentEventId` for any immediately published
report files so the files attach to the report message.

For DingTalk, Feishu, WeChat, or other non-Matrix requester reports, do not
describe workspace files as chat attachments or visible file cards. The
`artifact` tool publishes Matrix room files only. If report files exist, include
the important `shared/...` paths in the report text and say they are available
from the shared workspace or platform object-storage view.

For cross-session requester reports, pass the recorded `replyRoute`:

```json
{
  "action": "send",
  "replyRoute": {
    "channel": "dingtalk",
    "targetUser": "sender_001",
    "targetSession": "aaaaaaaa"
  },
  "text": "Task A is ready."
}
```

For Matrix DM requester reports, pass the recorded Matrix route:

```json
{
  "action": "send",
  "replyRoute": {
    "channel": "matrix",
    "targetUser": "@admin:matrix.local",
    "targetSession": "!admin-dm:matrix.local"
  },
  "text": "Task A is ready."
}
```

For DingTalk requester reports that should notify the original sender, add
`mentionSender: true`. Use this only with the recorded DingTalk requester route;
the message tool will use stored session metadata to mention the sender. If the
recorded DingTalk session webhook or sender metadata is missing, the tool
returns `ok: false` and does not fall back to normal delivery. Do not mark the
requester report as sent after that failure.

```json
{
  "action": "send",
  "replyRoute": {
    "channel": "dingtalk",
    "targetUser": "sender_001",
    "targetSession": "aaaaaaaa"
  },
  "mentionSender": true,
  "text": "Task A is ready."
}
```

For cross-room Matrix sends, pass a channel target:

```json
{
  "action": "send",
  "channel": "matrix",
  "target": "room:!source-room:matrix.local",
  "text": "Task A has moved to the task room. I will report back here when accepted."
}
```
