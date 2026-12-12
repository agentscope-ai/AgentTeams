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

Native sessions are **private to each Harness** and never migrate between them;
the Controller treats them as caches
(see `docs/design/harness-recovery-boundaries.md:16`).

| Runtime | Native session unit | Where it lives | Controller exposure |
|---|---|---|---|
| QwenPaw | `ChatSpec` per `(user, channel)`; Matrix chats keyed `matrix:{room_id}`; spawn subagent sessions have no room namespace | QwenPaw app store, mirrored under `.qwenpaw/workspaces/default/` (`agentteams-controller/internal/server/project_handler.go:2661-2665`); room mapping `docs/design/worker-chats-api.md:107-118` | Read-only content proxy (`/workers/{name}/chats…`), QwenPaw-only |
| Hermes | Native `SessionStore` rows, `source='matrix'`, expiry-checked | `.hermes/state.db` (`shared/lib/agentteams_receipts.py:187-193`; contract `docs/design/harness-recovery-boundaries.md:44`) | None |
| DSH (managed) | One native session per **work item**: `session-task-<32hex>` / `session-message-<32hex>` | `$DSH_HOME/sessions/`, whole dir mirrored to `agents/<name>/.dsh/sessions/` (`deepseek-harness/scripts/matrix_bridge.py:756-768,952-959,375-382`; restore `deepseek-harness/scripts/deepseek-harness-worker-entrypoint.sh:90-103`) | Root receipt only (§4) |
| DSH (legacy Manager) | One stable session per room: `session-agentteams-<sha256(room)[:32]>` in `matrix-bridge-state.json` (`deepseek-harness/scripts/bridge_state.py:49-59`; `deepseek-harness/scripts/matrix_bridge.py:1564`) | Same home; the “stable DSH session per Matrix room” claim (`deepseek-harness/plugins/teamharness/adapters/deepseek-harness/COMPATIBILITY.md:40`) holds for this path only | None |
| Pi | One long-lived native session per room (RPC mode, resumed by id); JSONL files under `$PI_CODING_AGENT_DIR/sessions/`, receipt markers in custom entries | Native Pi session store; bridge image not vendored in this repository (`shared/lib/agentteams_receipts.py:236-262`) | None |

The same scanner also covers OpenClaw SQLite/JSONL, Codex bridge state and
OpenHuman/DSH checkpoint files (`shared/lib/agentteams_receipts.py:161-235`).

## 3. Controller session cache (the only cross-runtime descriptor)

`GET|PUT /api/v1/runtime/sessions` is worker-authenticated and keyed by a work
scope: `kind=task&team=&task=` or `kind=message&event_key=`
(`agentteams-controller/internal/server/http.go:480-481`;
`agentteams-controller/internal/server/worker_session.go:81-94`). The descriptor lives at
`agents/<worker>/runtime/sessions/<runtime>/<workKey>.json` (`agentteams-controller/internal/server/worker_session.go:206`;
work keys `agentteams-controller/internal/service/worker_matrix_state.go:195-201`) and holds
instance/process/generation, `native_ref`, `native_digest`, checkpoint/config
generations and expiry (`agentteams-controller/internal/server/worker_session.go:23-49`). Writes require ETag/CAS plus
current execution facts (`agentteams-controller/internal/server/worker_session.go:288-324`); the descriptor is never an
execution checkpoint and no native session crosses Harness boundaries
(`agentteams-controller/internal/server/worker_session.go:31-33`). Shared client contract:
`shared/lib/worker_sessions.py:1-6,44-70`.

It is **not** a session list: no enumeration, title, room/status or child list,
and no L1/L2 read route. Writers visible here are QwenPaw and DSH
(`qwenpaw/adapters/matrix/agentteams_matrix/task_execution.py:11`;
`deepseek-harness/plugins/teamharness/adapters/deepseek-harness/managed-native.js:27`);
the other bridges are pinned images and today feed only the receipt ledger
(`shared/lib/agentteams_receipts.py:236-262`).

## 4. Room mapping

A room is an execution envelope, not a session: the member contract projects
personal/team rooms in `agents/<name>/runtime/runtime.yaml`
(`agentteams-controller/internal/service/runtime_config.go:34`), and the adapter decides what a turn
belongs to. QwenPaw keys Matrix chats as `matrix:{room_id}`, so a room holds
1:N chats (per user, plus subagents) (`docs/design/worker-chats-api.md:107-118`).
DSH managed workers do not continue a room conversation — each message event
gets a new `session-message-*`; only the legacy Manager path keeps one room
session (§2). Subagent sessions are roomless by construction, which is why
room-level participation filters never expose them
(`docs/design/worker-chats-api.md:117-118`).

## 5. What is exposed today

| Surface | Route | Scope | Content |
|---|---|---|---|
| Worker chats | `GET /api/v1/workers/{name}/chats[/{id}[/status]]` | QwenPaw only (400 otherwise), embedded mode | QwenPaw saved agent context, L2 room-participation filtered (`docs/design/worker-chats-api.md:61-147`; `agentteams-controller/internal/server/worker_chats.go:276-282`) |
| Project spawns | `GET /api/v1/projects/{id}/spawns[/{sessionId}/messages]` | QwenPaw only | Spawn sessions/messages from `chats.json` (`agentteams-controller/internal/server/project_handler.go:2288-2309,2661-2699`; `agentteams-controller/internal/server/http.go:522-523`) |
| Native session cache | `GET`/`PUT` `/api/v1/runtime/sessions` | Worker-auth only | One work-item descriptor, no list (§3) |
| Worker checkpoints | `GET /api/v1/workers/{name}/checkpoints/{sub}` | QwenPaw only | QwenPaw scroll history (`agentteams-controller/internal/server/worker_checkpoints.go:156-160`) |
| Matrix room content | Matrix API | All runtimes | Transport truth; progress blocks are display data (`docs/design/runtime-block-protocol.md:37`) |

QwenPaw has content + children + room mapping; DSH/Pi/Hermes have no controller
read surface, so a UI shows only worker-level status and raw Matrix messages.
Child sessions are invisible end to end: the DSH adapter observes only the root
(`deepseek-harness/plugins/teamharness/adapters/deepseek-harness/runner.js:231-241`; `deepseek-harness/plugins/teamharness/adapters/deepseek-harness/matrix-progress.js:44-50`; `deepseek-harness/scripts/matrix_bridge.py:609-620`).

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

Only QwenPaw spawn sessions surface today, via `chats.json` metadata. For DSH
(and future runtimes with native children) child sessions are durable in the
native home but unreachable: parent/depth/origin live only in the native
header and the mirrored sessions directory is opaque. Options, by cost:

1. **Nested activity only** — adapter observes native child-session start/end
   and emits nested progress runs over the existing Matrix progress path
   (`run_id` reserved, `docs/design/runtime-block-protocol.md:37`); no API change.
2. **Session index** — the bridge writes a small index (root+children ids,
   parent, origin, work key, status, updated_at) next to the mirrored native
   sessions; the Controller adds a read-only embedded-mode route and the
   workbench a runtime-aware session tree. Recommended target.
3. **Generalize the existing surface** — dispatch `/workers/{name}/chats` by
   `spec.runtime`; let the spawn aggregator read a harness session index too.

Room-scoped continuation is a separate decision: restoring the legacy room
session for managed workers improves continuity but weakens per-event
recovery/idempotency (native_ref is per work item today).

## 8. Invariants and non-goals

- Native formats stay private and unmigrated; the Controller never parses or
  rewrites a native session.
- `m.thread` and room turns are message features, not sessions.
- Do not expose native transcripts for non-QwenPaw runtimes before their
  sensitivity/ACL model exists; no room-per-session model (many sessions per
  room and roomless child sessions are both required, §4).

## Related reading

- [Worker chats API](worker-chats-api.md) — QwenPaw content surface/boundary;
  [runtime block protocol](runtime-block-protocol.md) — progress blocks, `run_id`.
- [Harness recovery boundaries](harness-recovery-boundaries.md) — session reuse;
  [state and storage layers](state-and-storage-layers.md) — session stores/caches.
