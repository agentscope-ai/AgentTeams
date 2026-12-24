# Task module operations

Generated from agentteams-service/internal/kernel/operations/task-operations.json — do not edit.

Regenerate with: go run ./cmd/gen-operations -module task

| Operation | Method | Path | Authz | Audit | Description |
|---|---|---|---|---|---|
| `approval.decide` | POST | `/api/v1/approvals/{id}:decide` | update/task | yes | Approve or reject |
| `approval.get` | GET | `/api/v1/approvals/{id}` | get/task | no | Get one approval |
| `approval.list` | GET | `/api/v1/approvals` | list/task | no | List approvals |
| `event.list` | GET | `/api/v1/events` | list/task | no | Task event feed |
| `event.publish` | POST | `/api/v1/events` | publish/event | yes | Publish one domain event into the transactional outbox (controller dual write) |
| `import.conflicts.list` | GET | `/api/v1/imports/{id}/conflicts` | list/import | no | List import conflicts for one batch |
| `import.get` | GET | `/api/v1/imports/{id}` | get/import | no | Get one import batch |
| `import.legacy` | POST | `/api/v1/imports/legacy` | create/import | yes | Import one legacy project meta (dry-run supported) |
| `import.list` | GET | `/api/v1/imports` | list/import | no | List import batches |
| `import.rollback` | POST | `/api/v1/imports/{id}/rollback` | delete/import | yes | Roll back an import batch |
| `loop.create` | POST | `/api/v1/loops` | create/loop | yes | Create a recurring loop |
| `loop.get` | GET | `/api/v1/loops/{name}` | get/loop | no | Get a loop by id or name |
| `loop.iterations` | GET | `/api/v1/loops/{id}/iterations` | list/loop | no | List loop iterations |
| `loop.list` | GET | `/api/v1/loops` | list/loop | no | List loops |
| `loop.occurrence_status` | POST | `/api/v1/loops/{id}/occurrences/{oid}/status` | update/loop | yes | Report loop occurrence delivery state (accepted to delivered to answered); admin only (13/30 section 5) |
| `loop.occurrences` | GET | `/api/v1/loops/{id}/occurrences` | list/loop | no | List loop occurrences |
| `loop.pause` | POST | `/api/v1/loops/{id}/pause` | update/loop | yes | Pause a loop |
| `loop.resume` | POST | `/api/v1/loops/{id}/resume` | update/loop | yes | Resume a loop |
| `loop.trigger` | POST | `/api/v1/loops/{id}/trigger` | update/loop | yes | Create a manual occurrence |
| `notification.deliveries.list` | GET | `/internal/v1/notifications/deliveries` | list/notification | no | List notification deliveries for a channel adapter |
| `notification.delivery.ack` | POST | `/internal/v1/notifications/deliveries/{id}/ack` | update/notification | no | Acknowledge a queued notification delivery |
| `notification.route.upsert` | POST | `/internal/v1/notifications/routes` | update/notification | no | Create or update a notification route (scope + channel + target) |
| `notification.routes.list` | GET | `/internal/v1/notifications/routes` | list/notification | no | List notification routes |
| `occurrence.get` | GET | `/api/v1/occurrences/{id}` | get/occurrence | no | Get one loop occurrence |
| `operation.catalog` | GET | `/api/v1/operations` | list/operation | no | The operation catalog itself |
| `project.acl.get` | GET | `/api/v1/projects/{id}/acl` | get/project | no | Get the project ACL (members, teams, acl_version) |
| `project.acl.invite` | POST | `/api/v1/projects/{id}/acl` | create/project | yes | Invite one human or team to the project ACL (owner/admin) |
| `project.acl.leave` | POST | `/api/v1/projects/{id}/acl/leave` | delete/project | yes | Leave the project by removing the caller's direct role (owner must transfer first) |
| `project.acl.patch` | PATCH | `/api/v1/projects/{id}/acl/{principal_type}/{principal_uid}` | update/project | yes | Change one human role or one team access_mode/workspace_scope (owner/admin) |
| `project.acl.remove` | DELETE | `/api/v1/projects/{id}/acl/{principal_type}/{principal_uid}` | delete/project | yes | Remove one human or team grant from the project ACL (owner/admin) |
| `project.acl.transfer_owner` | POST | `/api/v1/projects/{id}/acl/transfer-owner` | update/project | yes | Transfer project ownership to an existing direct member (owner only) |
| `project.acl.update` | PUT | `/api/v1/projects/{id}/acl` | update/project | yes | Replace project ACL members/teams (admin) |
| `project.artifacts` | GET | `/api/v1/projects/{id}/artifacts` | get/project | no | List the project's artifact declarations (project-scope + task-scope, newest first; uid or key addressed) |
| `project.bindRoom` | PUT | `/api/v1/projects/{id}/rooms` | update/project | yes | Bind one Matrix room to a project (res.project_rooms; room_id strict - an already-bound room or a second primary room answers 409) |
| `project.cancel` | POST | `/api/v1/projects/{id}/cancel` | update/project | yes | Cancel a project |
| `project.complete` | POST | `/api/v1/projects/{id}/complete` | update/project | yes | Complete a project |
| `project.create` | POST | `/api/v1/projects` | create/project | yes | Create a project |
| `project.createNode` | POST | `/api/v1/projects/{id}/nodes` | create/project | yes | Create one project node under the project root or another node (same project; depth-bounded) |
| `project.deleteNode` | DELETE | `/api/v1/projects/{id}/nodes/{nodeId}` | delete/project | yes | Delete one project node; nodes with children require recursive=1 (explicit subtree cascade) |
| `project.events` | GET | `/api/v1/projects/{id}/events` | get/project | no | Read one project's task transition event feed (uid or key addressed) |
| `project.get` | GET | `/api/v1/projects/{id}` | get/project | no | Get one project |
| `project.history` | GET | `/api/v1/projects/{id}/history` | get/project | no | Read the project lifecycle history snapshots (C① service-plane) |
| `project.list` | GET | `/api/v1/projects` | list/project | no | List projects |
| `project.listNodes` | GET | `/api/v1/projects/{id}/nodes` | get/project | no | List a project multi-level node tree (subproject/phase/module), path-ordered |
| `project.meta_commit` | PUT | `/api/v1/projects/{id}/meta` | update/project | yes | CAS commit of the full project meta document (S4 D7; If-Match = document ETag, residual fields merge into projects.metadata_json, response is the updated document + new ETag) |
| `project.org.get` | GET | `/api/v1/project-org` | get/project-org | no | Get the caller's project organization document (groups, assignments, archive, sort, custom/group order; ETag org-<version>; invisible projects filtered) |
| `project.org.update` | PUT | `/api/v1/project-org` | update/project-org | yes | Full-replace the caller's project organization document (owner from claims only; If-Match required, 428 when missing, 409 conflict_version with current ETag when stale; invisible/missing project reference -> 404; duplicate group names/ids -> 400 invalid_request; groups <=500, name <=255, group id <=64, project references <=5000) |
| `project.pause` | POST | `/api/v1/projects/{id}/pause` | update/project | yes | Pause a project |
| `project.replan` | POST | `/api/v1/projects/{id}/replan` | update/project | yes | Emit a project replan intent event (no lifecycle state change) |
| `project.resume` | POST | `/api/v1/projects/{id}/resume` | update/project | yes | Resume a project |
| `project.room_access` | GET | `/internal/v1/projects/room-access` | get/project | no | List ACL principal aliases (direct human members and team grants) for active primary project rooms (controller sync) |
| `project.room_invites` | GET | `/internal/v1/projects/room-invites` | get/project | no | List direct-human project-room invitation targets for active primary project rooms (controller sync) |
| `project.rooms` | GET | `/api/v1/projects/{id}/rooms` | get/project | no | List a project room bindings (uid or key addressed) |
| `project.unbindRoom` | DELETE | `/api/v1/projects/{id}/rooms/{roomId}` | delete/project | yes | Unbind one Matrix room from the project (idempotent 404 when not bound) |
| `task.accept` | POST | `/api/v1/tasks/{id}/accept` | update/task | yes | Accept submitted work |
| `task.approvals.request` | POST | `/api/v1/tasks/{id}/approvals` | update/task | yes | Request a restore approval |
| `task.artifacts` | GET | `/api/v1/tasks/{id}/artifacts` | get/task | no | List task artifacts |
| `task.artifacts.register` | POST | `/api/v1/tasks/{id}/artifacts` | update/task | yes | Register an artifact reference (sha256 required) |
| `task.assign` | POST | `/api/v1/tasks/{id}/assign` | update/task | yes | Move a task to assigned |
| `task.attention.list` | GET | `/api/v1/tasks/{id}/attention` | read/task | no | List attention records and stall counts |
| `task.attention.request` | POST | `/api/v1/tasks/{id}/attention` | update/task | yes | Raise or resolve an attention loop (one open loop per kind) |
| `task.attention.resolve` | POST | `/api/v1/tasks/{id}/attention/resolve` | update/task | yes | Close the latest pending attention record with a structured human answer |
| `task.block` | POST | `/api/v1/tasks/{id}/block` | update/task | yes | Block a task with an optional unblock condition |
| `task.cancel` | POST | `/api/v1/tasks/{id}/cancel` | update/task | yes | Cancel a task |
| `task.checklist.get` | GET | `/api/v1/tasks/{id}/checklist` | read/task | no | Read the task checklist entries with the denormalized done/total counters and the current task version (for the If-Match CAS gate on write) |
| `task.checklist.write` | POST | `/api/v1/tasks/{id}/checklist` | update/task | yes | Replace the task checklist (max 50 items, item text max 500 chars); CAS gate via If-Match task version (mismatch -> 409 conflict_version). A non-empty checklist blocks accept until done == total (409 checklist_incomplete) |
| `task.checkpoints.create` | POST | `/api/v1/tasks/{id}/checkpoints` | update/task | yes | Create a manual checkpoint |
| `task.checkpoints.get` | GET | `/api/v1/tasks/{id}/checkpoints/{cid}` | get/checkpoint | no | Get one task checkpoint |
| `task.checkpoints.list` | GET | `/api/v1/tasks/{id}/checkpoints` | get/checkpoint | no | List task checkpoints |
| `task.checkpoints.restore` | POST | `/api/v1/tasks/{id}/checkpoints/{cid}:restore` | update/task | yes | Restore a checkpoint (dry_run supported) |
| `task.claim` | POST | `/api/v1/tasks/{id}/claim` | update/task | yes | Claim a task lease |
| `task.complete` | POST | `/api/v1/tasks/{id}/complete` | update/task | yes | Complete an in-progress task with its final report and artifacts (S4 D5) |
| `task.create` | POST | `/api/v1/tasks` | create/task | yes | Create a task in a project |
| `task.get` | GET | `/api/v1/tasks/{id}` | get/task | no | Get one task |
| `task.list` | GET | `/api/v1/tasks` | list/task | no | List tasks (project_uid required for non-admin) |
| `task.meta_commit` | PUT | `/api/v1/tasks/{id}/meta` | update/task | yes | CAS commit of the full task meta document (S4 D4; typed fields extracted, residual stored in tasks.metadata_json, response is the taskView with the new version + ETag) |
| `task.prepare` | POST | `/api/v1/tasks/{id}/prepare` | update/task | yes | planned -> prepared |
| `task.progress` | POST | `/api/v1/tasks/{id}/progress` | update/task | yes | Record a progress report on an assigned or in_progress task |
| `task.reassign` | POST | `/api/v1/tasks/{id}/reassign` | update/task | yes | Change the assignee with a version CAS |
| `task.reject` | POST | `/api/v1/tasks/{id}/reject` | update/task | yes | Reject submitted work |
| `task.renew` | POST | `/api/v1/tasks/{id}/renew` | update/task | yes | Renew the live lease (60-3600s, from renew time) |
| `task.reopen` | POST | `/api/v1/tasks/{id}/reopen` | delete/task | yes | Reopen a terminal task as a new attempt from a checkpoint (B13-1; reviewer/lead approval required) |
| `task.restore` | POST | `/api/v1/tasks/{id}/restore` | delete/task | yes | Restore a blocked task (approval required) |
| `task.review.create` | POST | `/api/v1/tasks/{id}/reviews` | create/task | yes | Record a review verdict (submitted tasks; reviewer != submitter) |
| `task.review.get` | GET | `/api/v1/tasks/{id}/reviews` | read/task | no | Read the review record |
| `task.review_gate.configure` | PUT | `/api/v1/tasks/{id}/review-gate` | update/task | yes | Set the A5 review gate: reviewer list and round budget (1..10) |
| `task.review_gate.decide` | POST | `/api/v1/tasks/{id}/review-gate/decide` | decide/task | yes | Admin decision on an escalated gate |
| `task.review_gate.get` | GET | `/api/v1/tasks/{id}/review-gate` | read/task | no | Read the gate state (status, round, budget, reviewers, vote history) |
| `task.review_gate.start` | POST | `/api/v1/tasks/{id}/review-gate/start` | write/task | yes | Open the next review round; escalates to admin when the budget is exhausted |
| `task.review_gate.vote` | POST | `/api/v1/tasks/{id}/review-gate/votes` | write/task | yes | Cast a gate vote; the first cast of the round settles it (first-cast-decides) |
| `task.start` | POST | `/api/v1/tasks/{id}/start` | update/task | yes | Move a task to in_progress |
| `task.submit` | POST | `/api/v1/tasks/{id}/submit` | update/task | yes | Submit work with a submission id |
| `task.timeline` | GET | `/api/v1/tasks/{id}/timeline` | get/task | no | Task event timeline |
| `task.unblock` | POST | `/api/v1/tasks/{id}/unblock` | unblock/task | yes | Manually satisfy a blocked task's unblock condition (L1) |
| `workflow.approval.create` | POST | `/api/v1/workflows/{uid}/approvals` | request/workflow_approval | yes | Record a workflow node approval decision |
| `workflow.approval.list` | GET | `/api/v1/workflows/{uid}/approvals` | list/workflow_approval | no | List workflow node approvals |
| `workflow.checkpoint.create` | POST | `/api/v1/workflows/{uid}/checkpoints` | create/workflow_checkpoint | yes | Create a workflow checkpoint |
| `workflow.checkpoint.list` | GET | `/api/v1/workflows/{uid}/checkpoints` | list/workflow_checkpoint | no | List workflow checkpoints |
| `workflow.events.list` | GET | `/api/v1/workflows/{uid}/events` | list/workflow | no | List the workflow event timeline (keyset pagination on instance seq) |
| `workflow.get` | GET | `/api/v1/workflows/{uid}` | get/workflow | no | Get one workflow instance |
| `workflow.instantiate` | POST | `/api/v1/workflows/{uid}/instantiate` | instantiate/workflow | yes | Instantiate the project workflow instance from a pinned template version |
| `workflow.sync` | POST | `/api/v1/workflows/{uid}/sync` | sync/workflow | yes | Sync a workflow instance from legacy project metadata |
| `workflow.template.create` | POST | `/api/v1/workflows/templates` | create/workflow | yes | Create a workflow template |
| `workflow.template.list` | GET | `/api/v1/workflows/templates` | list/workflow | no | List workflow templates visible to the caller (scope/team/project filters) |
| `workflow.template.publish` | POST | `/api/v1/workflows/templates/{tid}/publish` | publish/workflow | yes | Publish a template version (direct publish; definition bytes immutable) |
| `workflow.template.upgrade` | POST | `/api/v1/workflows/{uid}/upgrade-template` | upgrade/workflow | yes | Explicitly re-pin the project instance to a new published template version |
| `workflow.template.version.get` | GET | `/api/v1/workflows/templates/{tid}/versions/{v}` | get/workflow | no | Read one immutable template version definition (v=0 = current) |
| `workflow.workstream.events` | GET | `/api/v1/workstreams/{project_uid}/{team_uid}/events` | list/workflow | no | Keyset-paginated workstream event timeline (B25: 16 section 4.9 workstream event read side); team-partition ACL, cross-team reads are 404 |
| `workflow.workstream.get` | GET | `/api/v1/workflows/{project_uid}/workstreams/{team_uid}` | get/workflow | no | Read one workstream instance with team-partition ACL (cross-team reads are 404) |
| `workflow.workstream.list` | GET | `/api/v1/workflows/{project_uid}/workstreams` | list/workflow | no | List the project's workstream instances (team-partitioned by caller_team_uid; the owner team sees all) |

## Parameters

### approval.decide

- `decision` (body) (required) — approved|rejected
- `comment` (body) — Comment

### approval.list

- `subject_type` (query) — Filter
- `subject_id` (query) — Filter
- `status` (query) — pending|approved|rejected

### event.list

- `project_uid` (query) — Project filter
- `task_id` (query) — Task filter
- `before` (query) — Unix seconds
- `after` (query) — Unix seconds

### event.publish

- `event_kind` (body) (required) — Notify catalog event kind
- `project_uid` (body) (required) — Project uid
- `task_id` (body) — Optional task id
- `payload` (body) — Event payload object

### import.conflicts.list

- `id` (path) (required) — Import batch id

### import.legacy

- `project_uid` (body) (required) — Mapped project uid
- `meta` (body) (required) — Legacy meta JSON
- `dry_run` (body) — Validate only

### import.list

- `limit` (query) — Page size

### loop.create

- `team_uid` (body) (required) — Team
- `project_uid` (body) (required) — Project
- `name` (body) (required) — Loop name
- `trigger` (body) (required) — cron|interval|event|manual

### loop.occurrence_status

- `status` (body) (required) — delivered|answered
- `task_id` (body) — Execution task id bound when answered

### loop.occurrences

- `status` (query) — pending|skipped|wait_human|accepted|delivered|answered

### loop.pause

- `source` (body) — Pause source

### loop.resume

- `source` (body) — Pause source to release

### occurrence.get

- `id` (path) (required) — Occurrence id

### project.acl.invite

- `principal_type` (body) (required) — human|team
- `principal_uid` (body) (required) — Human principal or team uid
- `role` (body) — Human role: owner/admin/reviewer/contributor/reader
- `access_mode` (body) — Team mode rw|ro (default ro)
- `workspace_scope` (body) — Team workspace scope
- `member_roles` (body) — Team member direct-role exceptions (human_uid + role)

### project.acl.patch

- `principal_type` (path) (required) — human|team
- `principal_uid` (path) (required) — Human principal or team uid
- `role` (body) — New human role
- `access_mode` (body) — New team access_mode rw|ro
- `workspace_scope` (body) — New team workspace_scope

### project.acl.remove

- `principal_type` (path) (required) — human|team
- `principal_uid` (path) (required) — Human principal or team uid

### project.acl.transfer_owner

- `principal_uid` (body) (required) — New owner principal uid

### project.acl.update

- `members` (body) — principal_uid + role (owner/admin/reviewer/member/viewer)
- `teams` (body) — team_uid + access_mode rw/ro + workspace_scope

### project.artifacts

- `limit` (query) — Page size (1..200, default 50)
- `offset` (query) — Page offset (default 0)

### project.bindRoom

- `room_id` (body) (required) — The Matrix room id to bind
- `role` (body) — Binding role: project|task|review|handoff|notification (default project)
- `is_primary` (body) — Mark the room as the project's primary room (default false)

### project.create

- `project_key` (body) (required) — Project key
- `name` (body) (required) — Display name
- `owner_team_id` (body) — Owning team

### project.createNode

- `name` (body) (required) — Node display name
- `node_kind` (body) — subproject|phase|module|... (default subproject)
- `parent_node_id` (body) — Parent node in the same project; omitted = project root
- `metadata_json` (body) — Optional JSON metadata

### project.deleteNode

- `nodeId` (path) (required) — Project node id to delete
- `recursive` (query) — 1/true = delete the node and its descendants; default = leaf only

### project.list

- `owner_scope` (query) — team|global
- `owner_team_id` (query) — Team filter
- `status` (query) — active|paused

### project.meta_commit

- `If-Match` (header) (required) — Document ETag from GET /api/v1/projects/{id}; 428 when missing, 409 conflict on mismatch

### project.org.update

- `If-Match` (header) (required) — Expected org-<version> ETag from GET; 428 when missing, 409 conflict_version with the current ETag when stale
- `groups` (body) — Up to 500 groups: id (<=64), name (<=255), pinned, sort_order; duplicate names or ids -> 400 invalid_request
- `assignments` (body) — Map project_uid -> group id; an empty string is the explicit ungrouped choice
- `archived` (body) — Archived project uids
- `sort` (body) — recent | name | custom (default recent)
- `custom_order` (body) — Global custom project order (project uids)
- `group_orders` (body) — Per-bucket project order; keys are group ids or the pseudo buckets __src:<source> and __none__ (pseudo keys are valid only here)

### project.pause

- `source` (body) — Pause source

### project.resume

- `source` (body) — Pause source to release

### project.unbindRoom

- `roomId` (path) (required) — Matrix room id to unbind

### task.artifacts.register

- `name` (body) (required) — Artifact name
- `object_key` (body) (required) — Relative object-storage key
- `sha256` (body) (required) — 64-hex content hash
- `size` (body) — Bytes

### task.attention.request

- `kind` (body) (required) — approval|decision|escalation|other
- `question` (body) — Question/summary
- `options` (body) — At most 10 {id,label} options
- `suggested` (body) — Must be one of options
- `timeout_at` (body) — RFC3339 deadline
- `resolved` (body) — true closes the open loop
- `resolved_via` (body) — tool|dashboard|im_reply|im_command|api
- `resolved_by` (body) — Display provenance

### task.attention.resolve

- `resolution` (body) (required) — Option id, or free text when evidence.freeform=true
- `comment` (body) — At most 500 characters
- `evidence` (body) — JSON object, at most 4KB
- `kind` (body) — approval|decision|escalation|other (default: latest pending)
- `resolved_via` (body) — dashboard (default)|im_command|api

### task.block

- `reason` (body) (required) — Block reason
- `unblock.kind` (body) — dependency|approval|attention|time
- `unblock.ref_id` (body) — Condition ref

### task.cancel

- `reason` (body) (required) — Required durable cancellation reason
- `replacement_task_id` (body) — Optional replacement task id
- `submission_id` (body) — Submission fence for submitted tasks

### task.checklist.get

- `id` (path) (required) — Task id

### task.checklist.write

- `id` (path) (required) — Task id
- `items` (body) (required) — Full replacement list of {text, done} entries; an empty list clears the checklist

### task.checkpoints.create

- `kind` (body) — manual|imported
- `name` (body) — Checkpoint name

### task.checkpoints.get

- `id` (path) (required) — Task id
- `cid` (path) (required) — Checkpoint id

### task.checkpoints.restore

- `dry_run` (body) — Preview only
- `approval_id` (body) — Approval for blocked status change

### task.claim

- `holder_type` (body) — worker|manager|human
- `holder_id` (body) (required) — Holder id
- `ttl_seconds` (body) — Lease seconds

### task.complete

- `report` (body) (required) — Final report text (required)
- `artifacts` (body) — Artifact refs (each must already be registered on the task)

### task.create

- `project_uid` (body) (required) — Project uid
- `title` (body) (required) — Task title
- `description` (body) — Description
- `priority` (body) — Priority 1-5

### task.list

- `project_uid` (query) — Filter by project
- `status` (query) — Filter by state
- `assignee_id` (query) — Filter by assignee
- `limit` (query) — Page size

### task.meta_commit

- `If-Match` (header) (required) — Expected tasks.version (decimal); 428 when missing, 409 conflict_version on a stale version

### task.progress

- `id` (path) (required) — Task id
- `status` (body) — Progress status note
- `notes` (body) — Progress notes (<= 4000 chars)

### task.reassign

- `assignee_type` (body) (required) — worker|human
- `assignee_id` (body) (required) — Assignee id

### task.reject

- `reason` (body) (required) — Reject reason

### task.renew

- `holder_type` (body) — worker (default)
- `holder_id` (body) (required) — Current lease holder id
- `ttl_seconds` (body) — 60-3600, default 300

### task.reopen

- `checkpoint_id` (body) — Source checkpoint (latest checkpoint if omitted)
- `approval_id` (body) (required) — Approved reopen approval decided by reviewer/lead
- `reason` (body) — Reopen reason

### task.restore

- `approval_id` (body) (required) — Approved restore approval

### task.review.create

- `verdict` (body) (required) — pass|fail
- `note` (body) — Review note

### task.review_gate.configure

- `reviewers` (body) (required) — Non-empty list of {type, id} reviewer targets
- `max_review_rounds` (body) — Round budget, 1..10 (default 3)

### task.review_gate.decide

- `verdict` (body) (required) — approve|reject

### task.review_gate.vote

- `verdict` (body) (required) — approve|reject
- `note` (body) — Vote note

### task.submit

- `submission_id` (body) (required) — Idempotent submission id
- `summary` (body) — Result summary
- `result_status` (body) — SUCCESS|SUCCESS_WITH_NOTES|REVISION_NEEDED|BLOCKED|INTERRUPTED (default SUCCESS)
- `result` (body) — Structured result JSON (digest-fenced)

### task.timeline

- `limit` (query) — Max events

### task.unblock

- `id` (path) (required) — Task id

### workflow.approval.create

- `uid` (path) (required) — Workflow project uid

### workflow.approval.list

- `uid` (path) (required) — Workflow project uid

### workflow.checkpoint.create

- `uid` (path) (required) — Workflow project uid

### workflow.checkpoint.list

- `uid` (path) (required) — Workflow project uid

### workflow.events.list

- `uid` (path) (required) — Workflow project uid
- `cursor` (query) — Last seq already read; events after it are returned
- `limit` (query) — Page size (default 50, max 200)
- `team_uid` (query) — Team partition; a project owned by another team is a 404

### workflow.get

- `uid` (path) (required) — Workflow project uid

### workflow.instantiate

- `uid` (path) (required) — Project uid

### workflow.sync

- `uid` (path) (required) — Workflow project uid

### workflow.template.list

- `scope` (query) — Template scope filter (global/team/project)
- `team_uid` (query) — Caller team uid; makes team-scoped templates visible
- `project_uid` (query) — Caller project uid; makes project-scoped templates visible

### workflow.template.publish

- `tid` (path) (required) — Template id

### workflow.template.upgrade

- `uid` (path) (required) — Project uid

### workflow.template.version.get

- `tid` (path) (required) — Template id
- `v` (path) (required) — Version number (0 = current)

### workflow.workstream.events

- `project_uid` (path) (required) — Project uid
- `team_uid` (path) (required) — Dispatch team uid owning the workstream
- `caller_team_uid` (query) — Caller team uid; must be the workstream team or the project owner team
- `cursor` (query) — Keyset cursor: seq of the last received event
- `limit` (query) — Page size (default 100, max 500)

### workflow.workstream.get

- `project_uid` (path) (required) — Project uid
- `team_uid` (path) (required) — Dispatch team uid owning the workstream
- `caller_team_uid` (query) — Caller team uid; must be the workstream team or the project owner team

### workflow.workstream.list

- `project_uid` (path) (required) — Project uid
- `caller_team_uid` (query) — Caller team uid; team partition (owner team sees all, other teams see only their own)

