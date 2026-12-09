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
