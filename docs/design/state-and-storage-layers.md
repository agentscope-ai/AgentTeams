# State and storage layers

Status: authoritative design map. This is the single reference for **where
AgentTeams state lives**, which layer owns it, and which failures take it away.
Other design documents link here instead of restating storage paths; when this
map and a component document disagree, fix one of them in the same change.

Scope: Controller, Manager/Worker Harness containers and the
`agentteams-service` data plane. The object-engine option is in
[storage-external-s3-backend.md](storage-external-s3-backend.md); service schema
and module rules are in
`migration-and-module-contract.md` (ships with the agentteams-service stack).

## Layers at a glance

| # | Layer | Where | Contents | Durability |
|---|---|---|---|---|
| L0 | Container scratch | container disk (`/tmp`, caches, `mc` alias files) | build caches, transient console state | Ephemeral |
| L1 | Agent home | Worker `HOME` = `agents/<name>` mirror root; Manager `/root/manager-workspace` | native runtime state, workspaces, profiles | Worker: S3-mirrored except local-only paths. Manager: **local-only** |
| L2 | Object storage | one bucket (`AGENTTEAMS_FS_BUCKET`, default `agentteams-storage`) + in-bucket prefixes | agent/task/project/team trees, human files, config/packages, control records | Durable; object plane of record |
| L3 | Controller control plane | kine SQLite `/data/agentteams-controller/agentteams.db`; K8s API in cluster mode | Worker/Manager/Team/Human CRs and status | Durable via `/data` volume or cluster etcd |
| L4 | Service data plane | seekdb (embedded) or OceanBase (K8s) | `res`, `ops`, `work`, `cfg`, `mem` schemas | Durable; relational plane of record |
| L5 | MFGraph module | `MFGRAPH_DATA_DIR` (default `/data/mfgraph`) + `mfgraph` schema + `ops.module_outbox` | file versions/snapshots and structure events | Durable only if blobs **and** schema are backed up |

## 1. Local disk (per container)

Container `HOME` is the workspace and, for Workers, the local mirror root of
`agents/<name>` (`agentteams-controller/internal/service/worker_env.go:43`;
`qwenpaw/scripts/qwenpaw-worker-entrypoint.sh:40-41,70-81`). The Manager home
`/root/manager-workspace` (`agentteams-controller/internal/service/worker_env.go:102`) is **local-only**: the mirror
scripts never sync it (`manager/scripts/init/start-mc-mirror.sh:4-5`) and boot
pulls only the `manager/` prefix into it
(`manager/scripts/init/start-manager-agent.sh:175,190`).

Local-only paths are part of the contract, not disposable cache: worker
`credentials/**` and SQLite sidecars (excluded in
`qwenpaw/src/qwenpaw_worker/sync.py:510-514`), the QwenPaw secret dir
`$QWENPAW_WORKING_DIR.secret` (`qwenpaw/scripts/qwenpaw-worker-entrypoint.sh:80`), the DSH home
`$HOME/.dsh` (`agentteams-controller/internal/server/worker_dsh_plugins.go:271`),
the Controller `/data` volume (`agentteams-controller/Dockerfile.embedded:107-108`;
`agentteams-controller/internal/store/kine.go:28-43`; `agentteams-controller/internal/config/config.go:337`), the Manager
host workspace, the seekdb volume (`install/README.md:258-268`) and the MFGraph
blob directory (L5).

## 2. Object storage: one bucket, in-bucket prefixes

`AGENTTEAMS_FS_BUCKET` (default `agentteams-storage`) is the only bucket;
storage paths are `<mc alias>/<bucket>/<prefix>`
(`agentteams-controller/internal/config/config.go:356-363,459`). The initializer
creates top-level markers under `shared/knowledge/`, `shared/tasks/`, `workers/`,
`agentteams-config/{workers,teams,humans}/`, `agents/` and `humans/`
(`agentteams-controller/internal/initializer/initializer.go:194-207`).

| Prefix | Writer | Notes |
|---|---|---|
| `agents/<name>/…` | Controller projection + Worker home mirror | `runtime/runtime.yaml` is the member contract (`agentteams-controller/internal/service/runtime_config.go:34`) |
| `agents/<name>/credentials/matrix/password` | Controller | worker push excludes `credentials/**` (`agentteams-controller/internal/service/deployer.go:522`) |
| `shared/tasks/<id>/…`, `shared/projects/…` | TeamHarness task/project sync | `meta.json`, `spec.md`, `result.md`, workspace, reports (`plugins/teamharness/mcp/common/paths.py:113`) |
| `shared/knowledge/…`, `global-shared/…` | TeamHarness file sync | `global-shared/` is read-only (`plugins/teamharness/mcp/artifact/filesync.py:116-128`) |
| `teams/<team>/shared/{tasks,projects,knowledge}/…` | service/Controller task tree | team-scoped task metadata (`agentteams-controller/internal/server/task_state_r1.go:229`) |
| `manager/…` | Manager | boot-time pull only; Manager workspace is local-only (§1) |
| `agentteams-config/{workers,teams,humans}/…`, `agentteams-config/packages/…` | Controller | declarative CRD YAML for the fsnotify watcher; package zips (`agentteams-controller/internal/config/config.go:394`; `agentteams-controller/internal/executor/package.go:724-728`) |
| `humans/<name>/files/…`, `.trash/`, `.uploads/`, `.control/…` | Controller human file API | `.control/` holds quota/trash/presign/lock state (`agentteams-controller/internal/server/human_files_handler.go:164-181,222`) |
| `control/coordination/{pending,completed}/…`, `control/task-native/…` | Controller | durable Matrix delivery queue and native-operation idempotency ledger (`agentteams-controller/internal/server/coordination_outbox.go:19-20`; `agentteams-controller/internal/server/task_native_operation.go:54`) |

Workers and the Manager use `mc` copies or `mc mirror` with an exclude list;
the QwenPaw FileSync mirrors `agents/<name>` and `shared` from the same model
(`qwenpaw/src/qwenpaw_worker/sync.py:467-471,554-566`;
`manager/scripts/init/start-mc-mirror.sh:95-107`). Bucket existence is not proof
of a complete worker home.

## 3. Controller control plane

Reconcile state lives in kine SQLite `<DataDir>/agentteams.db`
(`agentteams-controller/internal/store/kine.go:28-43`; default `/data/agentteams-controller`,
`agentteams-controller/internal/config/config.go:337`) or in the Kubernetes API in cluster mode. Only
the **declarative** `agentteams-config/` YAML is an S3 input, mirrored to
`ConfigDir` and watched by fsnotify (`agentteams-controller/internal/config/config.go:394`). A bucket
restore alone does not restore CRs/status in embedded mode.

## 4. Service data plane (`res`/`ops`/`work`/`cfg`/`mem`)

The `agentteams-service` process owns the relational authority. It has its own
public HTTP face (G1 dual mode) and a Controller-facing internal API
(`CONTROLLER_URL`/`INTERNAL_TOKEN`); supervised modules are never public — they
run on private UDSes and are reached only through the service's `/internal/v1`
proxy (`agentteams-service/README.md:41,53-58`;
`agentteams-service/internal/kernel/config/config.go:105-116,240-250,277`). `res` =
registry/ACL/rooms/humans; `ops` = outbox/audit/idempotency/leases/module
outbox; `work` = tasks/workflows/project nodes/`task_artifacts`; `cfg` =
model/MCP/policy/channel config; `mem` = PowerContext anchors. Migration rules:
`migration-and-module-contract.md` (ships with the agentteams-service stack).

Artifact **bytes** live in object storage; the row is identity only:
`work.task_artifacts` stores provider/bucket/object key/sha256/size
(`agentteams-service/migrations/work/0007-task-artifacts.sql:1-2`;
`agentteams-service/internal/modules/task/artifacts_register.go:16-18`;
`plugins/teamharness/mcp/artifact/publish.py:681-711`). The service never talks
object storage directly ("the kernel never talks S3 directly",
`agentteams-service/internal/kernel/module/backup_archive.go:17-20`): a DB-only
backup leaves dangling artifact refs; an S3-only backup loses their work state.

## 5. MFGraph module blobs and events

`mfgraph` is a separately versioned, signed module bundle run as a supervised
child process on a private UDS
(`agentteams-service/internal/kernel/mfgraph/runtime.go:15-59`). It owns file
version/snapshot blobs under `MFGRAPH_DATA_DIR` (default `/data/mfgraph`), its
own `mfgraph` schema, and publishes `mfgraph.workspace_created|branch_created|
commit_created|branch_updated` events, project-scoped, into `ops.module_outbox`
(`.../internal/kernel/mfgraph/config.go:19-21,65-92`;
`.../migrations/ops/0029-module-outbox.sql:1-25`;
`.../internal/kernel/module/hostmanifest_test.go:45-62`;
`.../cmd/agentteams-service/mfgraph_events_handler.go:5-21`). Readiness has a
stalled-outbox state that still answers HTTP 200, so callers read the body
(`.../internal/kernel/mfgraph/monitor.go:16-19`).

The blob dir and schema are **not** covered by the Controller's object-storage
backup or by `storage-external-s3-backend.md`; back them up with the service DB.

## 6. Boundaries and invariants

1. **One bucket, many prefixes.** New trees are new prefixes, never a second
   bucket.
2. **Bytes in the object plane, identity in the relational plane.** An artifact
   or snapshot is a S3 object plus a DB row (path + hash + size); one authority
   writes each side.
3. **No cross-plane direct writes.** The Controller does not write the service
   DB; the service does not write S3. Cross-plane operations go through an API,
   not shared credentials.
4. **Local-only layers stay local-only.** Manager workspace, worker
   credentials/secret dirs, kine SQLite, seekdb volume and `MFGRAPH_DATA_DIR`
   are volumes with their own backup.
5. **The worker home mirror is not the whole home.** The exclude list is part
   of the storage contract.
6. **Native session stores are caches, not authority**
   ([session-and-agent-activity.md](session-and-agent-activity.md)); reuse needs
   a compatible descriptor (`shared/lib/worker_sessions.py:44-56`).

## 7. Failure and rollback implications

| Failure | What is lost | What survives | Recovery note |
|---|---|---|---|
| Bucket object loss | agent trees, task/project/team trees, human files, config/packages, control records | service DB rows (artifact refs dangle), Controller `/data`, local volumes | Restore bucket backup; reconcile `work.task_artifacts` with restored keys before resuming workers |
| Service DB loss | `res`/`ops`/`work`/`cfg`/`mem` authority | object bytes, CRs, MFGraph blobs | Restore DB snapshot; reconcile artifact rows with the bucket |
| Controller `/data` loss (embedded) | kine CR state, embedded MinIO objects, CLI token | service DB; cluster state in kube mode | Restore volume; re-run initializer |
| Manager workspace loss | manager-local workspace state | `manager/` prefix, shared trees | Re-pull; edits since the last push are lost by design |
| Worker replacement | local-only credentials/secret/caches | `agents/<name>` mirror, task/work state | Re-provision; re-pull mirror and re-resolve credentials |
| `MFGRAPH_DATA_DIR` loss | file version/snapshot blobs | service DB, outbox event rows | Restore blobs with the service; events cannot rebuild content |

Object-engine cutover/rollback in
[storage-external-s3-backend.md](storage-external-s3-backend.md) covers the
object plane only; it does **not** roll back `work`-schema task state. Freeze
writers (workers and the service) before switching either plane.

## Related reading

- [Sessions and agent activity](session-and-agent-activity.md) — native sessions,
  the Controller session cache and room mapping.
- [External S3-compatible storage backend](storage-external-s3-backend.md) —
  `storage.provider=s3`, one-bucket migration, cutover and rollback.
- the service stack's ``migration-and-module-contract.md`` — service
  schema/migration rules and the module process contract.
- [Harness recovery boundaries](harness-recovery-boundaries.md) — which layer is
  authoritative during recovery.