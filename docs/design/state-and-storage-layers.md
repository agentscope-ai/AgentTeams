# State and storage layers

To plan a restore, identify what failed first. A Worker replacement can reuse
its mirrored files. A deployment restore also needs Controller resources,
Matrix history and any local files excluded from synchronization.

## Layers at a glance

| # | Layer | Where | Contents | Durability |
|---|---|---|---|---|
| L0 | Container scratch | container disk (`/tmp`, caches, `mc` alias files) | build caches, transient console state | Ephemeral |
| L1 | Agent homes | Worker home and Manager workspace | Only synchronized paths survive loss of the local volume |
| L2 | Object storage | One configured bucket with multiple prefixes | Shared files, task metadata, credentials, artifacts and delivery records |
| L3 | Controller resources | Embedded kine SQLite or the Kubernetes API | Resource specifications and status |
| L4 | Matrix | Homeserver storage | Room membership, timeline and event history |

## 1. Local disk and Agent homes

A Worker projects its configuration and mirrors files under
`agents/<name>/`. The exact exclusions depend on the Harness. For example,
Controller-managed credentials and local session data have different
recovery rules. Check [Harness recovery boundaries](harness-recovery-boundaries.md)
before reusing a local session or replacing a Worker.

The Manager uses `/root/manager-workspace`. In the local installation the
shared-file mirror does not back up this workspace. In `k8s` and `aliyun`
modes, the [Manager startup script](../../manager/scripts/init/start-manager-agent.sh)
pulls from the `manager/` prefix and pushes selected workspace files back.
The push excludes paths such as `.openclaw/` and `.cache/`. Preserve the
workspace volume for files outside the mirror.

## 2. Object storage: one bucket, in-bucket prefixes

The [Controller configuration](../../agentteams-controller/internal/config/config.go)
defaults `AGENTTEAMS_FS_BUCKET` to `agentteams-storage`. The provider may be
managed MinIO, OSS or a compatible S3 backend. The paths below are relative to
the bucket root. Use the complete bucket for migration, including prefixes
created by optional components.

| Prefix | Writer | Notes |
|---|---|---|
| `agents/<name>/…` | Controller projection and Worker home mirror | `runtime/runtime.yaml` is the member contract (`agentteams-controller/internal/service/runtime_config.go`) |
| `agents/<name>/credentials/matrix/password` | Controller | Controller-provisioned credential (`agentteams-controller/internal/service/deployer.go`) |
| `shared/tasks/<id>/…`, `shared/projects/…` | Task storage and read-only project history | `meta.json`, `spec.md`, `result.md`, workspace, reports (`plugins/teamharness/mcp/common/paths.py`) |
| `shared/knowledge/…` | Shared knowledge writers | TeamHarness resolves the read-only `global-shared/` alias using the configured global prefix (`plugins/teamharness/mcp/artifact/filesync.py`) |
| `teams/<team>/shared/{tasks,projects,knowledge}/…` | Controller and team members | Team-scoped metadata and files. The `projects/` prefix holds historical records. |
| `manager/…` | Manager | Selected files in Kubernetes and Aliyun modes (§1) |
| `agentteams-config/{workers,teams,humans}/…`, `agentteams-config/packages/…` | Controller | Resource manifests and package archives (`agentteams-controller/internal/config/config.go`; `agentteams-controller/internal/executor/package.go`) |
| `humans/<name>/files/…`, `.trash/`, `.uploads/`, `.control/…` | Controller human file API | `.control/` holds quota/trash/presign/lock state (`agentteams-controller/internal/server/human_files_handler.go`) |
| `control/coordination/{pending,completed}/…`, `control/task-native/…` | Controller | durable Matrix delivery queue and native-operation idempotency ledger (`agentteams-controller/internal/server/coordination_outbox.go`; `agentteams-controller/internal/server/task_native_operation.go`) |

## 3. Controller resources

The embedded Controller stores its [kine database](../../agentteams-controller/internal/store/kine.go)
at `<DataDir>/agentteams.db`. The default directory is
`/data/agentteams-controller`. In a Kubernetes deployment, the Kubernetes API
holds Worker, Manager, Team and Human resources. Files under
`agentteams-config/` provide declarative input. They do not capture all
live status or replace a database or cluster backup.

## 4. Recovery boundaries

| Failure | What to restore or check |
|---|---|
| Bucket loss | Restore the bucket, including task metadata, artifacts and delivery records from a consistent point. Verify references and pending work before restarting writers. |
| Embedded volume loss | Restore the Controller database and any other services sharing that volume. Check the actual mounts before assuming MinIO or Matrix data survived. |
| Cluster resource loss | Recover resources and their backing secrets from the cluster backup. Verify identities against the object keys before reconciling. |
| Manager or Worker replacement | Restore local-only files from the corresponding volume, refresh credential bindings and check the mirrored workspace. |
| Matrix data loss | Restore the homeserver and verify membership and event history. Coordination receipts alone cannot reconstruct a room. |

When [switching object backends](storage-external-s3-backend.md), account for
writes on the target before switching back. A bucket rollback cannot roll back
Matrix events or Controller resource changes. See also
[Sessions and agent activity](session-and-agent-activity.md) for the difference
between conversation history and a reusable runtime session.
