# memory module

Status: the internal memory domain and gateway of `agentteams-service`. It is
mounted only on the internal face (`/internal/v1/mem/*`, shared bearer plus
signed claims); there is no public `/api/v1/mem` or controller route.

Placement: memory is an `agentteams-service` domain. The content authority is
the PowerContext module (Python, its own `mem` database with PC Alembic
migrations); the platform metadata lives in the service `ops` schema (D127),
applied by the single service migration runner (`internal/kernel/db`, files
under `migrations/ops` 0030-0037). The anchor registry is the service
`pc_anchors` table (`internal/modules/anchors`); memory never keeps a second
registry.

## Packages

| Package | What it provides |
|---|---|
| `memory` (root) | Four anchor kinds (`human/team/agent/project`, aliasing `anchors.Type`), `Anchor` parse/JSON, entries/provenance/patch, the revision-CAS `Store` contract, typed conflicts, anchor-scoped idempotency keys. |
| `memory/gateway` | The internal HTTP gateway: bearer + claims authentication, actor-to-anchor authorization, anchor first-write registration, PowerContext content mapping, same-transaction outbox writes, and the outbox cursor handler. |
| `memory/meta` | `MemoryMetaStore` contract over the `ops` schema: outbox (same-transaction writes via `Tx`), object-store refs, derived knowledge tables. MySQL implementation with sqlmock tests and a DDL drift gate; a real-DB integration test is gated by `AGENTTEAMS_TEST_OPS_DSN`. |

## Schema (migrations/ops 0030-0037, D127)

| File | Table |
|---|---|
| `0030-pc-anchors.sql` | `pc_anchors` — the one anchor registry; memory tables reference `(anchor_type, anchor_id)`, never a second registry |
| `0031-memory-promotions.sql` | promotion audit trail (reserved: no writer yet) |
| `0032-memory-exports.sql` | completed exports (reserved: no runner yet) |
| `0033-knowledge-nodes.sql` | derived KB nodes (drop/rebuild; filled by the knowledge indexer when wired) |
| `0034-knowledge-edges.sql` | derived KG edges (drop/rebuild; filled by the knowledge indexer when wired) |
| `0035-memory-outbox.sql` | memory domain event log, written in the same transaction as content writes |
| `0036-storage-refs.sql` | object-store GC reference source (reserved: no GC yet) |
| `0037-memory-export-jobs.sql` | async export job state (reserved: no runner yet) |

`0031`, `0032`, `0036` and `0037` are schema-only reservations: no code in
this module writes them beyond the meta CRUD surface, and no GC/export job
runner exists.

## Gateway routes

All routes are under `/internal/v1/mem` and require the kernel internal bearer
plus signed claims:

| Method | Path | Semantics |
|---|---|---|
| GET | `/anchors` | authorized anchors of the caller (`all=true` for L1) |
| GET | `/backend` | content-seam status (`powercontext-proxy` / `unwired`, configured/reachable/writable) |
| POST | `/anchors/{anchor}/entries` | create |
| GET | `/anchors/{anchor}/entries?q=` | search |
| PUT | `/anchors/{anchor}/entries/{id}` | replace (`If-Match`) |
| DELETE | `/anchors/{anchor}/entries/{id}` | forget (`If-Match`) |
| POST | `/anchors/{anchor}/entries/{id}/restore` | restore (`If-Match`) |
| GET | `/anchors/{anchor}/export` | export |

The PowerContext module proxy routes (`/internal/v1/mem/scopes`,
`/internal/v1/mem/search`, ...) keep their own paths under the same prefix;
the gateway patterns are more specific, so both faces coexist on the kernel
ServeMux (`gateway/mux_conflict_test.go` proves it).

Actor authorization reuses the kernel claims pattern (`X-Atf-*` + shared
bearer; `task.ClaimsVerifier`): L1 (`system`/`manager`/privileged human) may
touch every anchor; `team_leader` its team/project; `worker` its own agent
anchor; `human` its own human anchor plus its team/project claims. Anything
else is 403; an anchor with no `pc_anchors` row is 404.

Error mapping keeps the service's frozen `httputil` codes: 409 revision
conflict → `already_exists` + `current {revision,etag,text}`; missing
`If-Match` → HTTP 428 with `invalid_request`; content backend not
wired/unreachable → 503 `upstream_unavailable`.

## Content backend

`gateway.PCProxyBackend` maps one platform entry to one PowerContext 1.6.3
Atomic Memory artifact of family `atomic-memory`:

| Platform | PowerContext |
|---|---|
| entry id | `artifact_id` (server-assigned, `art_…`) |
| revision | content revision (`ArtifactRevision.revision`) |
| ETag | `"<revision>"` (PC uses `"revision:<N>"`; translated in the adapter) |
| text / content_type | `content.text` (NFC-trimmed, ≤8192 bytes) / `content.kind` |

Routes used through the module proxy: `POST /v1/scopes/{s}/artifacts`
(create), `GET/PUT /v1/scopes/{s}/artifacts/atomic-memory/{id}` (read /
If-Match CAS replace; 428/412 → typed conflict), `GET …/{id}/state`
(state + state_version), `POST /v1/atomic-memory/lifecycle` (forget),
`POST /v1/atomic-memory/restorations` (restore), `POST
/v1/atomic-memory/search` and `POST /v1/atomic-memory/list` (search/export).

`gateway.UnwiredBackend` is the fail-closed wiring when the PowerContext proxy
is disabled: every content operation answers an honest 503 and no local
fallback store exists.

Known PowerContext limitations, kept as documented behavior:

- No create-idempotency replay and no provenance persistence. The gateway
  rejects a non-empty `Idempotency-Key` and any non-empty `provenance` with
  `400 invalid_request` before touching the backend or outbox, instead of
  accepting and dropping them. Platform-level idempotency/provenance storage
  is a follow-up.
- Forget keeps the PowerContext content revision (no platform +1 tombstone);
  restore targets the current content revision and returns the next one.
- Export is sorted by artifact id (the PC list has no creation order) and caps
  at 10k entries; search returns PC relevance order and at most 100 hits; an
  empty query maps to list(active).

## Same-transaction outbox and events cursor

Every successful content write through the gateway (create / replace / forget
/ restore) appends one `memory_outbox` event inside the same `meta.Store.Tx`
transaction: the PowerContext call runs in the Tx callback, so a backend
failure rolls the transaction back and appends nothing. Event:
`aggregate_type=entry`, `aggregate_id=<entry id>`, `event_type ∈ {
memory.entry.created, memory.entry.updated, memory.entry.deleted }` (restore
is an update of the tombstoned entry), payload = compact JSON change fact
(event type, entry id, resulting revision/etag, timestamp, scope id) — no
content, no secrets.

`GET /internal/v1/modules/memory/events?after_seq=N&limit=M` (internal mux,
same shared-bearer + claims gating as the mfgraph events endpoint) is a
read-only cursor over `memory_outbox.seq` ascending: default limit 20, cap 200,
`next_after_seq` = last returned seq (unchanged cursor on an empty page). It is
mounted only when the ops pool is wired. The handler never mutates state — the
consumer owns its cursor.

## Configuration

- `AGENTTEAMS_SERVICE_MEMORY_GATEWAY_ENABLED` (default `false`) mounts the
  gateway. Boot validation requires `AGENTTEAMS_SERVICE_OPS_DSN` and a
  non-empty `AGENTTEAMS_SERVICE_CLAIMS_SECRET`.
- Content operations are served by the PowerContext module proxy only when
  `AGENTTEAMS_SERVICE_POWERCONTEXT_ENABLED=true` and
  `AGENTTEAMS_SERVICE_POWERCONTEXT_PROXY_ENABLED=true`; otherwise they answer
  an honest 503.

## Not implemented (follow-ups)

- Public `/api/v1/mem` routes, controller routes/UI, runtime/MCP/Skill
  integration.
- Outbox publisher/consumer delivery loop, export job runner, storage GC,
  promotion/grants business logic (their tables are reserved).
- Platform-level create idempotency and provenance persistence.
- Live end-to-end verification against a running PowerContext stack.
