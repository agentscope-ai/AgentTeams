# memory module — W0 contract and mem-schema skeleton (1412)

**Status: contract + skeleton only; no routes and no auth wiring.**

Placement: memory is an `agentteams-service` domain. The content authority is the
PowerContext module (Python, `mem` namespace); the platform meta database is the
service `mem` schema, applied by the single service migration runner
(`internal/kernel/db`, files under `migrations/mem`). Ownership of the Knowledge
API moved Controller → service on 2026-11-18 (`internal/modules/knowledge`), and
the anchor registry is already the service's `pc_anchors` table
(`internal/modules/anchors`).

## Packages

| Package | What it pins |
|---|---|
| `memory` (root) | Four anchor kinds (`human/team/agent/project`, aliasing `anchors.Type`), `Anchor` parse/JSON, entries/provenance/patch, the revision-CAS `Store` contract, typed conflicts, anchor-scoped idempotency. |
| `memory/pc` | PowerContext backend adapter contract: HTTP client (adapter wire: create/replace/forget/restore/search/export), upstream 412/428 → `ErrConflict`, 404/401/403 mapping, in-memory reference store and httptest fake. W1 maps it onto the `powercontext` module proxy; W0 starts no client. |
| `memory/contract` | The W0a behaviour suite run against both adapter reference implementations (in-memory + HTTP fake): two-writer CAS, 409 current body, idempotency replay, forget/restore, anchor isolation, credential-free error strings. |
| `memory/memoryapi` | HTTP semantics of the future gateway (201/200/204/400/403/404/409/428, `If-Match`, `Idempotency-Key`, conflict `current`). **Not mounted** by `cmd/agentteams-service`: registration, authn and actor authz are W1's job. |
| `memory/meta` | `MemoryMetaStore` contract over the `mem` schema: outbox (same-transaction writes via `Tx`), object-store refs, derived knowledge tables. MySQL implementation + sqlmock tests + a DDL drift gate; a real-DB integration test is gated by `AGENTTEAMS_TEST_MEM_DSN`. |

## Schema (migrations/mem)

| File | Table |
|---|---|
| `0001-pc-anchors.sql` (pre-existing) | `pc_anchors` — the one anchor registry; memory tables reference `(anchor_type, anchor_id)`, never a second registry |
| `0002-memory-promotions.sql` | promotion audit trail (W1 writes) |
| `0003-memory-exports.sql` | completed exports |
| `0004-knowledge-nodes.sql` | derived KB nodes (drop/rebuild; W4 indexer) |
| `0005-knowledge-edges.sql` | derived KG edges (drop/rebuild; W4 indexer) |
| `0006-memory-outbox.sql` | memory domain event log, same-transaction writes |
| `0007-storage-refs.sql` | object-store GC reference source |
| `0008-memory-export-jobs.sql` | async export job state |

The graph response shape is owned by `internal/modules/knowledge` (frozen
`GraphResponse`/`GraphNode`); the W0b scope-isolation and deterministic-ordering
rules are pinned by `ProjectGraph` + `graph_projection_test.go` there.

## Not in W0

- No route registration, no authn/authz, no kernel mount (`main.go` untouched).
- No real PowerContext client, no MySQL schema application at boot beyond the
  existing runner (the runner applies the new files like every other mem file).
- No outbox publisher, no index builder, no GC, no export job runner.
## W1 — internal memory gateway (`gateway/`)

Status: mounted on the **internal** face behind the kernel bearer + signed
claims; no public `/api/v1/mem` face exists. Enabled with
`AGENTTEAMS_SERVICE_MEMORY_GATEWAY_ENABLED=true` (default false) and only when
the mem schema and a claims secret are configured.

Routes (all under `/internal/v1/mem`):

| Method | Path | Semantics |
|---|---|---|
| GET | `/anchors` | authorized anchors of the caller (`all=true` for L1) |
| GET | `/backend` | honest content-seam status (`powercontext-proxy` / `unwired`; `writable` false in W1) |
| POST | `/anchors/{anchor}/entries` | create (`Idempotency-Key`) |
| GET | `/anchors/{anchor}/entries?q=` | search |
| PUT | `/anchors/{anchor}/entries/{id}` | replace (`If-Match`) |
| DELETE | `/anchors/{anchor}/entries/{id}` | forget (`If-Match`) |
| POST | `/anchors/{anchor}/entries/{id}/restore` | restore (`If-Match`) |
| GET | `/anchors/{anchor}/export` | export |

The exact PowerContext proxy routes (`/internal/v1/mem/scopes`, `/search`, …)
keep their own paths; the gateway patterns are more specific, so both faces
coexist on the kernel ServeMux (`gateway/mount_test.go` proves it).

Actor authorization reuses the kernel claims pattern (`X-Atf-*` + shared
bearer; `task.ClaimsVerifier`): L1 (`system`/`manager`/privileged human) may
touch every anchor; `team_leader` its team/project; `worker` its own agent
anchor; `human` its own human anchor plus its team/project claims. Anything
else is 403; an anchor with no `pc_anchors` row is 404.

Error mapping keeps the service's frozen `httputil` codes: 409 revision
conflict → `already_exists` + `current {revision,etag,text}`; missing
`If-Match` → HTTP 428 with `invalid_request` (no frozen precondition code);
content backend not wired/unreachable → 503 `upstream_unavailable`.

The content seam (`gateway.PCProxyBackend`) is wired to the PowerContext
module proxy for its status probe only; the memory-entry → PC artifact mapping
is W2, so content operations answer an honest 503 instead of falling back to a
fake local store. `gateway.UnwiredBackend` is the fail-closed wiring when the
PC proxy is disabled.

## Not in W1

- Public `/api/v1/mem` routes and controller changes (none; controller remains
  the caller of the internal face).
- PC entry/artifact mapping and real persistence (W2; see backend seam above).
- Outbox publisher, export jobs runner, storage GC, KB/KG indexer (W3–W5).
