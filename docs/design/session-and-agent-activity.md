# Sessions and agent activity

Status: design note — current behavior plus a proposed normalized descriptor.
This explains how "session" is used across Harness runtimes, what the Controller
exposes today, and what a runtime-neutral session/child-session surface needs.
Layer ownership is in [state-and-storage-layers.md](state-and-storage-layers.md).

## 1. Terms

|"session" in daily use|What it actually is|
|---|---|
| Matrix room|Transport and execution envelope; one room can host many conversations|
| Native runtime session|The Harness's private conversation/state unit (not standardized)|
| Chat (QwenPaw)|`ChatSpec` per `(user, channel)`; `session_id="matrix:{room_id}"`|

## 2. Native session model per runtime

Each Harness owns its conversation format. The Controller can coordinate
recovery without reading every transcript. See the [per-Harness recovery
contract](harness-recovery-boundaries.md#per-harness-implementation-boundary)
for the adapter responsibilities in the independent runtime repositories.

| Runtime | How the adapter handles continuation |
|---|---|
| QwenPaw | Checks the saved session and checkpoint digest. The chat API can map Matrix chats to rooms. |
| Codex | Checks the cached task thread against the checkpoint and rebuilds missing threads. |
| Hermes | Checks its native session store and expiry before reusing warm state. |
| DeepSeek Harness | Uses checkpoint-bound session markers and handles missing sessions. |
| OpenClaw | Uses shared recovery calls and checks the native transcript. |
| OpenHuman | Uses shared recovery calls to validate the session and recover saved replies. |

## 3. Controller session cache

The [session handler](../../agentteams-controller/internal/server/worker_session.go)
serves `GET` and `PUT` at `/api/v1/runtime/sessions`. The caller authenticates
as the Worker and identifies a single work item. For a task, supply the team
and task ID. For a message, supply the Matrix event key.

The Controller saves a descriptor at
`agents/<worker>/runtime/sessions/<runtime>/<workKey>.json`. It records
the Worker start, generation, native reference and digest, checkpoint version
and digest, configuration generation and expiry. Writes use conditional
updates. The [shared client](../../shared/lib/worker_sessions.py) checks
compatibility before reuse. Reusing a session still requires current execution
and tool permissions.

This endpoint does not enumerate sessions or return transcripts. The
descriptor alone cannot establish that a task completed.

## 4. Room mapping

QwenPaw uses `matrix:{room_id}` as the Matrix session ID. In the default
isolated mode each sender has a separate chat. In shared mode the room is
also the user key. The [Worker chats API](worker-chats-api.md) checks room
participation for L2 users and excludes sessions with no Matrix room mapping.
A project spawn can be linked to its parent even if it has no room of its own.

## 5. What is exposed today

| Surface | Route | Scope | Content |
|---|---|---|---|
| Worker chats | `GET /api/v1/workers/{name}/chats[/{chat_id}[/status]]` | QwenPaw in embedded mode | Saved chats subject to room and team access checks |
| Project spawns | `GET /api/v1/projects/{id}/spawns[/{sessionId}/messages]` | Project access | QwenPaw spawn metadata and messages |
| Native session cache | `GET` and `PUT` on `/api/v1/runtime/sessions` | Worker identity | One work-item descriptor (§3) |
| Worker checkpoints | `GET /api/v1/workers/{name}/checkpoints/{sub}` | QwenPaw | Saved workspace checkpoints |
| Matrix room content | Matrix API | Room participants | Room events, including [progress blocks](runtime-block-protocol.md) |

The [Controller routes](../../agentteams-controller/internal/server/http.go)
do not provide a cross-runtime list of native sessions or child transcripts.

## 6. Proposed normalized `RuntimeSession` descriptor

Add a read-only, descriptor-only session surface; native content stays on the
owning runtime (sensitivity/ACL for non-QwenPaw transcripts is not designed here).

```text
RuntimeSession {
  session_id, worker_or_member, runtime,
  parent_session_id?, root_session_id?, room_id?,
  work_scope { kind: task|message, team_id?, task_id?, room_id?, event_key? }?,
  title, created_at, updated_at, status: idle|running|done|failed,
  source: native|controller-cache|external-push, content_route?, child_count
}
```

Rules: the Controller stores descriptors only and exposes them read-only under
the existing worker scopes; no native ref/digest/transcript leaks to L2/L3;
`ListSessions` is an optional adapter contract — runtimes that cannot list
return an explicit empty capability, never synthesized data. The controller
cache (§3) is the natural source for task/message items; enrichment adds
title/room/status/child fields without weakening its ETag/CAS invariants.

## 7. Child/subagent session visibility

The project spawn API depends on QwenPaw linkage in `chats.json`. Other adapters
would need a way to report the relationship between a parent and its children.
Possible extensions include the following.

1. **Nested activity only** — adapter observes native child-session start/end
   and emits nested progress runs over the existing Matrix progress path
   without changing the session API.
2. **Session index** — the bridge writes a small index (root+children ids,
   parent, origin, work key, status, updated_at) next to the mirrored native
   sessions; the Controller adds a read-only embedded-mode route and the
   workbench a runtime-aware session tree. Recommended target.
3. **Generalize the existing surface** — dispatch `/workers/{name}/chats` by
   `spec.runtime`; let the spawn aggregator read a harness session index too.

Keep room grouping in the UI separate from recovery. The cache descriptor
identifies an individual work item, even when several items share a room.

## 8. Invariants and non-goals

- Keep each native session format private to its Harness.
- `m.thread` and room turns are message features, not sessions.
- Do not expose native transcripts for non-QwenPaw runtimes before their
  sensitivity/ACL model exists; no room-per-session model (many sessions per
  room and roomless child sessions are both required, §4).

## Related reading

- [Worker chats API](worker-chats-api.md) — QwenPaw content surface/boundary;
  [runtime block protocol](runtime-block-protocol.md) — progress blocks, `run_id`.
- [Harness recovery boundaries](harness-recovery-boundaries.md) — session reuse;
  [state and storage layers](state-and-storage-layers.md) — session stores/caches.
