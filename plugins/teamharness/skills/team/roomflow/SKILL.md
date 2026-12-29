---
name: teamharness-roomflow
description: "Use for TeamHarness room classification and Matrix task-room setup: roomflow describe_room, roomflow create_task_room, source/requester room vs task room detection, task-scoped task-room reuse, and invite handling. Do not use for Task execution or message delivery."
---

# Roomflow

Use this skill when a Leader needs to identify the current Matrix room or
prepare the Matrix task room for manual Task Work.

## Describe Room

Call `roomflow describe_room` when a Matrix room's purpose is unclear.

Classify from Matrix state:

- Source channel / requester room: external channel, or Matrix room whose name
  indicates DM or Team room.
- Task room: Matrix room whose name starts with `TASK：<taskId>`, or
  whose topic/tags carry a Task marker.

Do not infer room purpose from joined-room IDs alone.

## Create Or Reuse Task Room

From a Source channel / requester room, call `roomflow create_task_room` before
creating task state.

Pass a stable `taskId`. The tool normalizes the Matrix room name to
`TASK：<taskId>` and reuses task rooms only by that task id.

Pass the current source metadata exactly as received, such as DingTalk
`sourceRoomId` and `sender`, so task state can keep the requester route.
Do not use source room or sender identity to decide task-room reuse. Different
tasks from the same DingTalk group or same person still get different task
rooms.

Pass the complete Matrix user IDs for Workers who must receive or observe work
in the task room. Use the returned Matrix room as the task room for the
handoff, task state, task delegation, and Worker completion reports.
