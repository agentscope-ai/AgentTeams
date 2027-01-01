# Task inspection and team attention

Use your existing Controller identity. Replace `alpha` with your team and `{id}` with the identifier returned by the task list.

```http
GET /api/v1/tasks?team=alpha
GET /api/v1/tasks/{id}?team=alpha
GET /api/v1/tasks/{id}/files?team=alpha
GET /api/v1/tasks/{id}/traces?team=alpha
```

Inspect the main task, execution steps and dependencies first. The files endpoint lists declared outputs. Use the main task ID for traces across the main task and its executions. The CLI equivalents for listing tasks and reading traces are `agt get tasks --team alpha -o json` and `agt tracing task <main-task-id> --team alpha`.

## Tasks requested by coordinators

A valid Human explicitly listed with `role: coordinator` in the original Team `spec.humanMembers` can ask the Leader to create a task in that team's room. An empty role, ordinary membership or `accessibleTeams` alone grants no such right. Audit previously persisted coordinator roles before upgrading.

The requester can follow their own tasks, steps and results in read-only mode. Both `requester` and `task_origin.requester` hold the original sender's Matrix ID. The Leader remains `assigned_to`. Manager handoffs and direct messages retain their existing rules.

The requesting coordinator and current Team Admin share one review card. Matrix `m.mentions.user_ids` records the recipients at issue time. The first committed decision stands. Repeating it preserves the original reviewer. A conflicting decision or stale submission returns 409. A revoked reviewer gets 403 and the other reviewer can still decide. Approval waits if neither qualifies. Room membership updates asynchronously and cannot erase history already synced to clients.

## Continuing work and upgrades

Persist follows the same goal. Set a deadline or token budget when requested. Turning off monitoring preserves the task.

Finish any required work on the old protocol before upgrading. The new version does not resume or redispatch those executions. At startup, the Controller imports valid historical projects as read-only snapshots when storage supports strict conditional creation. Original records and files remain in place. Existing tasks are never overwritten. Query `GET /api/v1/tasks?team=alpha&scope=archived` for records with `task_kind=history`. A snapshot shows the title, original status and recorded steps. It cannot reactivate approvals or restart work.

## Team attention

`GET /api/v1/teams/{name}/attention` reads tasks in the authorized team, including older tasks with unanswered questions. An inaccessible team returns 404. Filter by `status` with `open` (default), `overdue`, `resolved` or `all`. The `limit` parameter defaults to 200 and accepts 1 through 1000.

The response includes `items` and the returned row `count`. A true `truncated` flag means more matches exist. The `X-Attention-Skipped` header counts unreadable or invalid task records. An empty result with skipped records cannot establish that the inbox is clear. The server applies the row limit after reading and sorting. See `BenchmarkGetTeamAttention` for read costs.

## Worker checkpoint endpoints

The Controller proxies two read-only endpoints of each worker's QwenPaw app
(checkpoint system, QwenPaw ≥ 2.1) so humans and frontends can inspect a
worker's execution timeline — auto snapshots after every response round plus
manual `/checkpoint snapshot`, stored in the worker's `checkpoints/shadow.git`.

| Endpoint | Meaning |
|:--|:--|
| `GET /api/v1/workers/{name}/checkpoints/graph` | Checkpoint graph (nodes with kind/timestamp/query preview, sessions, summary). Optional `?limit=` (1..1000). |
| `GET /api/v1/workers/{name}/checkpoints/status` | `auto_enabled`, `has_checkpoints`, `workspace_dir`. |

- **Scope**: same worker read authorization as `GET /api/v1/workers/{name}`
  — team leaders / L2 humans only see workers in their teams; unknown or
  out-of-scope workers are hidden as `404`.
- **Embedded mode only**: the endpoints proxy the worker's qwenpaw app inside
  the shared docker network. The upstream address is resolved from the
  effective container prefix (`AGENTTEAMS_PROXY_CONTAINER_PREFIX`, or derived
  from `AGENTTEAMS_RESOURCE_PREFIX` when auto-prefixing is enabled; empty when
  disabled — the same value the docker backend uses for container naming) and
  the effective console port resolved through the same system-wins env chain
  used at container creation (the system env always defines
  `AGENTTEAMS_CONSOLE_PORT`, so a conflicting `Worker.spec.env` value is
  discarded and the container always listens on `8088`). In kube mode
  they return `503`.
- **Degradation**: a worker running QwenPaw < 2.1 has no checkpoint router,
  so the upstream `404` is translated to `502` with
  `checkpoint API unavailable (requires QwenPaw 2.1)`.
- Forwarding is fixed-path (graph / status) with a strict query whitelist —
  not a generic reverse proxy.

Error responses:

| Code | Meaning |
|:--|:--|
| `400` | Invalid worker name / unsupported subpath or query parameter / invalid `limit`. |
| `404` | Worker not found / caller does not own it (existence hidden). |
| `502` | Worker app unreachable, pre-2.1 checkpoint API, or upstream error. |
| `503` | Kube mode (no stable worker pod DNS to proxy). |

## Worker knowledge base (workspace files) endpoints

The Controller proxies four endpoints of each worker's QwenPaw app
(QwenPaw ≥ 2.1) so L2 humans and frontends can inspect — and, where the
caller's Human CR permits, update — a worker's knowledge base: the
long-term memory file `MEMORY.md`, the daily note tree `memory/`, and the
distilled knowledge tree `digest/`.

| Endpoint | Meaning |
|:--|:--|
| `GET /api/v1/workers/{name}/workspace-files/tree` | Paginated listing of one knowledge directory: `?path=` (required, `memory` / `digest` or any subpath of them), optional `?cursor=` (opaque) and `?limit=` (1..500). Returns `{directory, entries[], has_more, next_cursor}`. |
| `GET /api/v1/workers/{name}/workspace-files/file-metadata` | `?path=` (required, an allowed knowledge file): `{etag, modified_at, path, preview_kind, size}`. |
| `GET /api/v1/workers/{name}/workspace-files/file-content` | `?path=` (required) plus optional `?offset=` (≥0) and `?limit=` (1..1048576): a bounded UTF-8 chunk `{content, eof, next_offset, truncated, etag, ...}` — continue with `offset=next_offset` while `truncated` is true. |
| `PUT /api/v1/workers/{name}/workspace-files/file-content` | Save one knowledge file: `?path=` (required), body `{"content": "<text>"}` (1 MiB cap, non-empty) and the `If-Match` header (see the concurrency rule below). Returns the new `{etag, path, size}`. |
| `GET /api/v1/workers/{name}/workspace-files/file-download` | Stream one knowledge file as an attachment: `?path=` (required). Forwards the upstream `Content-Disposition` / `Content-Length` / `ETag` headers. |

- **Scope**: same worker read authorization as `GET /api/v1/workers/{name}`
  and the checkpoint endpoints — team leaders / L2 humans only see workers
  in their accessible teams; unknown or out-of-scope workers are hidden as
  `404`.
- **Write scope**: `PUT file-content` is allowed for admin/manager (any
  team); an L2 human may write only workers in their own teams while
  `Human.spec.workspaceFileAccess` is explicitly `"readwrite"` — the
  default is `read` (an empty or unset value means read-only), so a
  controller upgrade cannot silently grant pre-existing humans write
  access; L1 grants a user write access by setting the field to
  `readwrite`. Team leaders stay read-only on this API. Cross-team writes
  hide the worker as `404` (existence must not be probeable); an in-scope
  caller without write permission gets an explicit `403`.
- **Concurrency (ETag)**: before a write the proxy probes `file-metadata`.
  For an existing file the `If-Match` header is mandatory (a worker
  auto-appends to its memory files, so an unconditional overwrite would be
  a lost update) and for a new file it must be absent. An upstream ETag
  mismatch passes through as `409` — reload the file and retry.
- **Write limits**: the body is capped at 1 MiB (the read chunk cap),
  `content` must be a non-empty string, and every successful write is
  audit-logged by the controller (worker, path, caller, byte count).
- **`workspaceFileAccess` (Human CRD field)**: `read` | `readwrite`
  (default is `read` when empty — write is an explicit opt-in) — the
  per-user read/write permission L1 can set on a human's access to team
  knowledge base files. Settable at human creation (`agt apply`) and
  through `PUT /api/v1/humans/{name}` (that update API carries the field
  in its updatable set, shipped with the humans-update PR).
- **Path allowlist (knowledge boundary)**: only `MEMORY.md`,
  `memory/**` and `digest/**` are addressable — for reads and writes
  alike. Every other workspace
  location — `SOUL.md`, `PROFILE.md`, `TODO.md`, `checkpoints/`, `skills/`,
  and all dot directories (`.copaw/agent.json` carries the worker's
  credentials) — is rejected with `400` before the request reaches the
  worker. Roots match on the exact first segment, so `memories/` and
  `memoryX/` are not prefixes of `memory/`. File roots are single
  top-level files: `MEMORY.md` is addressable, but `MEMORY.md/foo` is
  rejected (`MEMORY.md` is one file, not a directory — nested files must
  live under `memory/` or `digest/`).
- **Root pinned**: the QwenPaw `root=workspace` parameter (the agent's own
  storage root, as opposed to `root=project`, the primary bound project
  directory) is fixed server-side and is not part of the client query
  surface.
- **Embedded mode only**: the endpoints proxy the worker's qwenpaw app
  inside the shared docker network, using the effective container prefix
  and the system-wins console port — the same address resolution as the
  checkpoint endpoints. In kube mode they return `503`.
- **Version gate (passthrough 404)**: a worker running QwenPaw < 2.1 has no
  workspace file router, so every request is an upstream `404` passed
  through verbatim. To distinguish "worker too old" from "file missing",
  probe `file-metadata?path=MEMORY.md` — that file exists in every
  initialized QwenPaw workspace, so a `404` there means the worker is
  pre-2.1 (or its workspace is not initialized) while other `404`s are
  plain missing files.
- **Runtime scope**: the endpoints target workers running the QwenPaw app
  (`qwenpaw` runtime). Workers on other runtimes have no QwenPaw workspace
  API: when that runtime's app serves the console port the proxy passes its
  response through verbatim (typically `404`); when nothing listens it
  returns `502`. The MEMORY.md probe is therefore only meaningful for
  QwenPaw workers.
- Forwarding is fixed-path (tree / file-metadata / file-content GET+PUT /
  file-download) with a strict query whitelist — not a generic reverse
  proxy. The multipart `file-upload` endpoint and the rest of the
  workspace API surface remain unreachable.

## Worker tool-approval endpoints

Each QwenPaw worker's agent profile carries a tool-execution security level
(`approval_level` in the worker's `agent.json`) that decides which tool calls
run automatically and which pause for a human approval. The Controller
proxies a minimal read/write surface of the worker's
`/workspace/running-config` API so L2 humans can manage this level for
workers in their own teams:

| Endpoint | Meaning |
|:--|:--|
| `GET /api/v1/workers/{name}/approval` | Current level: `{"approval_level": "AUTO"}`. |
| `PUT /api/v1/workers/{name}/approval` | Set the level. Body: `{"approval_level": "STRICT"}`. |

- **Levels**: `STRICT` (every tool call needs approval) / `SMART` (low-risk
  tools auto-allowed) / `AUTO` (only guarded tools — the upstream default) /
  `OFF` (guard disabled). Any other value is rejected with `400` before the
  worker is touched (the upstream model does not validate the value — the
  proxy is the validation boundary).
- **OFF is elevated**: `approval_level=OFF` disables Tool Guard entirely, so
  it is a security-policy operation rather than ordinary configuration.
  Default L2 humans get `403` on `OFF` — they may switch among the guarded
  levels (`STRICT`/`SMART`/`AUTO`) only. `OFF` requires the elevated
  tool-approval capability that the L2 permission design (#1220) defines and
  admins grant explicitly; admin/manager keep the full range until that
  capability model lands.
- **Write scope**: `PUT` is allowed for admin/manager (any team); an L2 human
  may set only workers in their own teams — cross-team workers hide as `404`
  (existence is not probeable). Team leaders stay read-only (`403` on `PUT`,
  the same boundary as the knowledge base write API).
- **Safe write**: the upstream `PUT /workspace/running-config` persists the
  *full* running-config object, so the proxy performs GET → change only
  `approval_level` → PUT the whole object back; every other field round trips
  verbatim. An upstream `409` (concurrent config change) is passed through so
  clients retry with a fresh `GET`.
- **Embedded mode only**: same worker addressing as the checkpoint proxy
  (effective container prefix + system-wins console port). Kube mode returns
  `503`.
- **Degradation**: a worker on a QwenPaw version without the running-config
  router surfaces the upstream `404` verbatim (version gate).
- Every successful change is audit-logged (worker, new level, caller, role).

Error responses:

| Code | Meaning |
|:--|:--|
| `400` | Invalid worker name / unsupported subpath or query parameter / path outside the knowledge allowlist / out-of-bounds `limit` or `offset` / (write) missing or misplaced `If-Match`, over-size or empty body. |
| `403` | (write only) in-scope caller without write permission — read-only human or team leader. |
| `404` | Worker not found or not in the caller's teams (existence hidden); or (passthrough) the file does not exist — see the version-gate probe above. |
| `409` / `416` | (passthrough) the file changed while being read / while waiting for the write (ETag mismatch — reload and retry) / offset beyond end of file. |
| `502` | Worker app unreachable, or an upstream error (status echoed in the body). |

| `400` | Invalid worker name / invalid request body / `approval_level` not in the fixed set. |
| `403` | Team leader attempting `PUT` (read-only) / L2 human setting `OFF` (elevated capability required, #1220). |
| `404` | Worker not found / caller does not own it (existence hidden) / pre-2.x worker (version gate, passthrough). |
| `409` | Concurrent upstream config change (retry with a fresh `GET`). |
| `502` | Worker app unreachable or upstream error. |
| `503` | Kube mode (no stable worker pod DNS to proxy). |

## Worker tool-settings endpoints

Each QwenPaw worker's agent profile carries a per-tool table
(`tools.builtin_tools`): which built-in tools are enabled and which execute
asynchronously. The Controller proxies a minimal read/write surface of the
worker's `/api/tools` API so L2 humans can manage the tools of workers in
their own teams — no `docker exec` required.

| Endpoint | Meaning |
|:--|:--|
| `GET /api/v1/workers/{name}/tools` | Tool list: `{"tools": [ {name, enabled, description, asyncExecution, icon, requiresConfig}, ... ], "total": N}`. |
| `PATCH /api/v1/workers/{name}/tools/{tool}` | Declarative update. Body: one or both of `{"enabled": bool, "asyncExecution": bool}`. |

- **Declarative, retry-safe**: the proxy reads the current table first and
  issues the worker-local mutation only for each field whose requested value
  differs from the current one (the worker-local toggle endpoint flips state
  without a body, so a bare forward would double-flip on a retry). A PATCH
  that changes nothing is a `200` no-op with zero upstream writes.
- **Concurrent-safe**: because the worker-local enabled mutation is a blind
  toggle, the read-decide-mutate sequence runs under a per-(worker, tool)
  lock and the mutation response is verified to carry the requested
  `enabled` value. Two overlapping `PATCH {"enabled":true}` requests both
  return `200` and leave the tool enabled (the second observes the first's
  write and no-ops); a verification mismatch is a `502`, never a false `200`.
- **State only, never configuration**: the entry exposes
  `requiresConfig` (a flag) but never the tool's configuration values —
  they can hold credentials.
- **Write scope**: `PATCH` is allowed for admin/manager (any worker); an L2
  human may patch only workers in their own teams — cross-team workers hide
  as `404` (existence is not probeable). Team leaders stay read-only
  (`403` on `PATCH`, the same boundary as the approval endpoint).
- **Unknown field names are rejected** with `400` (fail-closed); the
  controller-facing names are camelCase (`asyncExecution`, `requiresConfig`).
- **Runtime-aware**: the tool-settings model is QwenPaw-specific; workers on
  another runtime surface `400`. **Embedded mode only** (kube mode `503`).
- **Failure semantics**: unknown worker/tool `404`; upstream error `502`
  (a QwenPaw build without the `/api/tools` router is a `502` "API
  unavailable"); a malformed upstream list fails closed with `502` rather
  than a partial list.
- **Live effect**: the worker-local mutation saves the agent profile and
  hot-reloads the agent; the worker's sync loop persists the profile to the
  shared store.
- Every successful change is audit-logged (worker, tool, changed fields with
  old/new values, caller, role).
