# TaskForge wire surface (controller gateway)

The TeamHarness kernel adapter
(`plugins/teamharness/mcp/lifecycle/taskforge_client.py`).

## Source

- Upstream: TaskForge release repository
- Path: `core/schemas/`

## Files to be mirrored

The following contract files will be mirrored from `core/schemas/`:

| File | Covers |
| --- | --- |
| `project.v1.json` | Project resource (client constant `PROJECTS`) |
| `task.v1.json` | Task resource, actions and sub-resources (`TASKS`, `task_action()`, `task_sub()`) |
| `loop.json` | Loop resource (client constant `LOOPS`) |
| `event.json` | Event shape (client constant `EVENTS`) |

The names track the client's intended path layout and are provisional:
the mirror step copies the authoritative published files as-is, whatever
their final names are. Final file names follow the TaskForge 0.1.0 release.
The kernel adapter additionally uses `KERNEL_TASKS`, a controller-specific
compatibility route (see below); it is not an upstream TaskForge schema.

## Controller configuration

The kernel adapter uses the controller's `/api/v1` gateway surface. The
cutover stack must enable the route and meta cutovers:

- `AGENTTEAMS_KERNEL_TASKFORGE=1` on the controller/worker side;
- `AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER=1`;
- `AGENTTEAMS_TASKFORGE_META_CUTOVER=1`;
- `AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND=file` (default) or `r1`.

The adapter creates tasks through the dedicated controller route
`POST /api/v1/taskforge/kernel/tasks`, not `POST /api/v1/tasks`. The
latter stays owned by the task/v1 protocol `CreateTask` handler on R1
stacks, where it verifies Matrix provenance, derives the task identity and
returns the receipt envelope. Kernel creates are agent-authored service
rows with leader-chosen ids; the controller requires a Manager, Team
Leader or Admin caller and forwards the create to the service with that
caller's claims, so project ACL and attribution still apply. The adapter
sends a stable per-task `Idempotency-Key` and retains its GET-before-create
reconciliation. If the flag is enabled without a controller URL or token,
the adapter returns `kernel_adapter_misconfigured` and never falls back to
local `meta.json` writes.

Task lists are read at `GET /api/v1/tasks?project_uid=...&limit=200`. The
service returns `next_offset` for a full page; the adapter follows it and
fails closed with `task_list_truncated` if an older service returns a full
page without pagination.

## Current status

Unpublished placeholder. TaskForge 0.1.0 is not released yet, so this
directory intentionally contains no schema files. Do not hand-write
schemas here — inventing a contract before the release would freeze a
wire surface the TaskForge team has not published.

## Mirror timing

After TaskForge 0.1.0 is released, the release pipeline syncs
`core/schemas/*` into this directory. The bundle copy under
`plugins/agentteams-teamharness/contracts/taskforge/` is re-synced in the
same commit; byte equality is pinned by the compatibility-copy drift
test (`plugins/tests/agentteams-teamharness/golden/
test_compatibility_copy_drift.py`).
