# Memory schema ownership: D127 split (mem → PC, platform → ops)

Status: implemented on the service memory/knowledge slice (2026-12-14).

## Decision

- **D127 (confirmed 2026-11-13):** the `mem` database belongs only to
  PowerContext (PC), which migrates it with its own Alembic migrations. The
  platform's memory anchors, scope bindings, knowledge/KG projections, storage
  refs and outbox live in `ops` (v1). The kernel migrates `ops`; PC migrates
  `mem`; no shared tables.
- **D52:** one OceanBase tenant (single-node: the seekdb instance), separate
  databases `res/work/ops/mem`. PC's database is `mem` in that same instance;
  there is no interim `powercontext` database.
- The service has no `MEM_DSN` / mem pool / mem migration runner. Platform
  stores use `AGENTTEAMS_SERVICE_OPS_DSN`:
  - anchors (`pc_anchors`) — `internal/modules/anchors`;
  - memory meta (`memory_outbox`, `storage_refs`, `knowledge_nodes`,
    `knowledge_edges`, promotions/exports/export jobs) —
    `internal/modules/memory/meta`;
  - the internal memory events cursor.
- Platform migrations formerly in `migrations/mem/0001..0008` are now
  `migrations/ops/0030..0037`:

  | old (mem) | new (ops) | table |
  |---|---|---|
  | 0001-pc-anchors | 0030-pc-anchors | `pc_anchors` |
  | 0002-memory-promotions | 0031-memory-promotions | `memory_promotions` |
  | 0003-memory-exports | 0032-memory-exports | `memory_exports` |
  | 0004-knowledge-nodes | 0033-knowledge-nodes | `knowledge_nodes` |
  | 0005-knowledge-edges | 0034-knowledge-edges | `knowledge_edges` |
  | 0006-memory-outbox | 0035-memory-outbox | `memory_outbox` |
  | 0007-storage-refs | 0036-storage-refs | `storage_refs` |
  | 0008-memory-export-jobs | 0037-memory-export-jobs | `memory_export_jobs` |

  The files remain forward-only `CREATE TABLE IF NOT EXISTS` statements; only
  their owner schema and numbers changed. DDL is otherwise unchanged.

## PC database target

PC uses its own environment, never the service DSNs:

- single-node/embedded installer: PC connects to the existing seekdb
  container/instance the service already uses, with
  `POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase` and
  `POWERCONTEXT_SERVER_DATABASE_URL=mysql+aoceanbase://root@agentteams-seekdb:2881/mem?charset=utf8mb4`;
- k8s: the same OceanBase tenant, `kind=oceanbase`, URL database `mem`;
- `POWERCONTEXT_SERVER_DATABASE_KIND=seekdb` is PC's in-process embedded
  engine (a separate PC-local instance) and is not the default because it
  would break the D52 same-instance topology;
- SQLite is rejected at service boot; there is no silent fallback.

PC migrations are PC's offline path
(`powercontext server db-migrate plan/apply/verify`). A fresh database is
created at the PC version's schema head; an existing v1_6_0 database must be
migrated to v1_6_3 before the 1.6.3 server starts. The service migration
runner never touches `mem` (D53/D127).

## Existing dev stacks (one-time cleanup, not a product migration)

`origin/main` has no `modules/powercontext` and no `migrations/mem`, so the
released baseline has no PC/platform-memory tables and there are no
production rows to migrate. Only pre-D127 dev builds of this service slice and disposable dev stacks
applied the old mem platform tables.
For those disposable stacks:

1. Confirm the old mem tables are empty (dev-stack evidence: `pc_anchors`,
   `knowledge_nodes`, `knowledge_edges` all 0). If any row exists, copy it
   into the corresponding new `ops` table after the service runner creates
   `ops` on the new head.
2. Drop the old platform tables from `mem`:

   ```sql
   -- dev stack only; never drop PC's own Alembic tables
   DROP TABLE IF EXISTS mem.knowledge_edges, mem.knowledge_nodes,
     mem.memory_outbox, mem.storage_refs, mem.memory_export_jobs,
     mem.memory_exports, mem.memory_promotions, mem.pc_anchors;
   ```

3. Let the new service head apply `ops/0030..0037` and let PC create its own
   tables in `mem` at v1_6_3. Delete only the stale `mem/schema_migrations`
   rows for 0001..0008 if that dev stack also had the service ledger there.
4. Verify with `SHOW TABLES FROM mem` (PC tables only) and
   `SHOW TABLES FROM ops` (platform tables present).

No product migration path is added for these pre-release tables: the files
were never on `origin/main`, and keeping a second authoritative copy is
exactly what D127 forbids.

## Cascade

The stacked knowledge projection slice was cascaded in the same round: its
DB source/indexer use the `ops` pool and the moved `knowledge_nodes` /
`knowledge_edges` tables, its migration expectations point at
`migrations/ops/0030..0037`, and its integration env is
`AGENTTEAMS_TEST_OPS_DSN`. The memory slice lands first.
