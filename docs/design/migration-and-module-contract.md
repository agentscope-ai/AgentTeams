# agentteams-service: unified migration line and module contract

Status: implemented (U5-1..U5-5, 2026-11-18/19). This is the single live
migration and module-contract reference for agentteams-service; the
earlier module-local task-migration line it supersedes is retired (see §3).

## 1. One migration line

All agentteams-service DDL is embedded in the Go module and applied by the
single runner in `agentteams-service/internal/kernel/db` (`migrate.go`).
Five schemas, forward-only, lexical `NNN` file order:

| Schema | Files | Owner |
|---|---|---|
| `res` | 0001-0015 | kernel (R2 resources slice) |
| `ops` | 0001-0005, 0024-0029 | kernel (outbox / audit / idempotency / leases) |
| `work` | 0001-0055 | task module (decision D81) |
| `cfg` | 0001-0012 | config models namespace |
| `mem` | 0001-0001 | PowerContext anchor registry (R2) |

Runner rules:

- One `schema_migrations` bookkeeping table per schema:
  `(version, filename, checksum_sha256, applied_at)`.
- Multi-statement files are split per statement and applied in one
  transaction per file; a failure rolls the file back.
- DDL autocommits inside a file, so a crash mid-file leaves partial DDL.
  The runner tolerates the resulting duplicate-field / duplicate-key
  errors on the next boot, records the version, and continues.
- A cross-instance upgrade lease (`ops.upgrade_leases`, scope
  `kernel:upgrade`) serializes migrations across service replicas.
- Boot-time verification: the runner re-checks every recorded file against
  the current embedded bytes (sha256). A mismatched checksum, a renamed
  file, or a checksum-carrying row whose file left the embed set fails the
  boot; rows from pre-checksum ledgers are backfilled in place; a
  checksum-less row with no embedded file warns and boots (manual ledger
  rows, e.g. test fixtures).
- **Frozen migrations are immutable.** Never edit an applied file; the
  checksum makes any drift fail closed instead of silently re-applying.

## 2. Module contract (D42 / D81)

- **D42** — TaskForge is a plugin module of the service: independent
  version / migration / release, kernel routing, no public exposure.
- **D81** — workflow tables live in the `work` schema / task module; same
  transaction as tasks/loops; project/team IDs are plain columns, no FK.

Process model of the task module:

- In-process: the kernel process builds the task store on the `work` pool,
  mounts the handler on the internal mux, and runs the scheduler/scanner.
- Supervised (`TASKFORGE_SUPERVISED=1`): the kernel supervisor starts the
  `taskforge` binary on a private UDS (0600, per-boot internal token, DSNs
  injected); the kernel reverse-proxies `/internal/v1/*` to it. Module
  health is read from the socket; ready timeout 1 min, max 3 restarts.
- The module never listens publicly; `/internal/v1` is Bearer-guarded and
  never routed by Higress to the public address.

See [agentteams-service/internal/modules/task/README.md](../../agentteams-service/internal/modules/task/README.md)
for the module-side view.

## 3. Retired line: module-local task migrations

Earlier work carried a module-local task migration bundle under
`modules/taskforge/migrations`. That line is retired: its DDL was folded into the unified `work` line as 0051-0053
(2026-11-18) and the `modules/taskforge` package was removed (U5-1).
The frozen file headers in `migrations/work/0051-0053` keep a short
provenance comment; those comments are immutable records of origin, not
live design references — do not maintain or extend them.
