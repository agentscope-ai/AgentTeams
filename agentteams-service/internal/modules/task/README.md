# task module (TaskForge)

The task module owns the `work` schema (projects / loops / tasks / triggers
plus the workflow tables). Per decision D81 the workflow tables live in
`work` and share a transaction with tasks/loops; project/team references
are plain columns with no cross-schema FK. Per decision D42 it is a plugin
module of the service: its own version / migration / release, routed by the
kernel, never exposed on the public listener.

## Process model

Two mount modes, same data plane:

- **In-process**: `cmd/agentteams-service` builds the store on the `work`
  pool, mounts the handler on the internal mux, and runs the scheduler /
  scanner goroutines in the service process.
- **Supervised** (`TASKFORGE_SUPERVISED=1`): the kernel supervisor starts
  the standalone `taskforge` binary (default name on PATH; the service
  image places it at `/usr/local/bin/taskforge`) on a private UDS
  (`<module-socket-dir>/taskforge.sock`, 0600). The supervisor injects
  exactly `MODULE_ID`, `MODULE_SOCKET`, `MODULE_INTERNAL_TOKEN` (per-boot)
  and the `TASKFORGE_{WORK,OPS,CFG}_DSN`, `TASKFORGE_LOG_LEVEL`,
  `TASKFORGE_PROTOCOL_ENFORCE` env — nothing else. The kernel
  reverse-proxies `/internal/v1/*` to the socket and reads module health
  from it (ready timeout 1 min, max 3 restarts). Turning the flag off
  returns to in-process with no data-plane change.

## API surface

`/internal/v1/*` task routes (tasks, workflow, approvals, attention,
checkpoints, cron, operations) on the internal listener only. Routes are
Bearer-guarded with the internal token and wrapped in the kernel identity
middleware; Higress never routes `/internal/v1` to the public address. The
handler keeps a route catalog next to the mux so the drift gate can compare
the live mux against the static catalog.

## Migrations

All `work`-schema DDL lives in `migrations/work/` (0001-0055) and is
executed by the single kernel runner in `internal/kernel/db` in apply
order; there is no second migration system. 0051-0053 and 0055 folded the
former task-module-local migration bundle into the unified line on
2026-11-18; the old `modules/taskforge` package (with its own migrations
directory) is retired and removed. See
[docs/design/migration-and-module-contract.md](../../../docs/design/migration-and-module-contract.md).

## Boundaries

- No cross-schema FK; cross-domain references are ID + events only.
- The module never opens a public listener: UDS 0600 + per-boot token.
- Controller-side task meta writes are stopped (U4-1);
  service + `work` schema is the task-meta source of truth, and the
  controller import path is read-only.
