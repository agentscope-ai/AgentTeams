# Project ACL authority and legacy backfill

Status: 1.2.9 service. The work schema is the single project ACL authority
(D141). `res.project_teams` / `res.project_members` are legacy and are no
longer read or written for project authorization; `res.project_rooms` stays
in res because it is the room-binding projection (12-13).

## ACL authority

- `work.project_members(project_uid, principal_uid, role)` — human direct
  roles. Canonical roles: `owner`, `admin`, `reviewer`, `contributor`,
  `reader`.
- `work.project_teams(project_uid, team_uid, workspace_scope, access_mode)` —
  team grants. `rw` derives contributor, `ro` derives reader. Teams never
  derive admin/reviewer.
- `work.project_acl_audit` — append-only before/after snapshots for ACL
  create, replace, and legacy backfill.

Legacy 1.2.8 rows with `member` / `viewer` (or `write` / `read`) are read
with the same semantics; the ACL API normalizes them to
`contributor` / `reader` on the next write.

## Effective role

```
system (actor type system)                -> admin bypass
direct project_members role               -> overrides team grant (raise or lower)
project_teams access_mode rw              -> contributor
project_teams access_mode ro              -> reader
otherwise                                 -> none
```

- The project owner is the human `project_members` row with role `owner`.
  `projects.owner_id` is not a grant by itself.
- The owner team (`projects.owner_team_id` / `project_teams` rw seed) is a
  governance and memory owner. It is **not** an implicit admin; members get
  contributor via the explicit rw grant.
- `on_behalf_of` is audit-only. The actor's own identity is evaluated; an
  agent does not inherit the represented human's project role.
- A direct role overrides the team-derived role in both directions.
- Non-members read as 404 (hidden existence); a known member whose role is
  too weak for a write gets 403.

Team identity is accepted in either form: the stable `team_uid` or the
`team_slug`. The service expands `work.project_teams` keys with the
`res.teams` alias on read, compares team references equivalently, and
canonicalizes new project owner teams to `team_uid` when resources is
reachable.

## Project creation seeds

`POST /api/v1/projects` (non-standalone) requires a human owner:

- human caller: `owner_human_uid` defaults to the caller;
- agent/manager caller: `owner_human_uid` (or the verified `on_behalf_of`
  human) is required; the calling agent is never owner/admin;
- creator (human) becomes `admin` unless the creator is the owner, in which
  case the owner row is written;
- the owner team gets `work.project_teams` row with
  `workspace_scope=workstreams/<team_uid>/` and `access_mode=rw`;
- project row, creator/owner members, owner-team grant, `res.project_rooms`
  binding, ops audit/history and `project_acl_audit(acl.create)` commit in
  one transaction.

Callers that omit an owner for a non-standalone project get
`400 invalid_request`. Standalone (`owner_scope=global`) task containers
have no team grant; their task access follows task scope.

## Read/write surfaces

Project list/detail/rooms/nodes/history/events and task list/detail/create/
assign/update follow the work ACL. Project lists are no longer filtered by
`owner_team_id`; they are derived from explicit member/team grants. The
default project list hides `cancelled` rows. `GET /tasks?team_id=` filters
through each task's project/task ACL and cannot bypass it.

Workflow project instances require project reader+; workflow/checkpoint/
approval writes require the project write level, and approval decisions
require owner/admin/reviewer. Workstream instances additionally require the
workstream team or project owner/admin; other teams get 404. Global
`GET /events` keeps the 26-T4a task-resource team scope (admin/manager pass,
L2 humans and team leaders are team-scoped and ACL-filtered, workers are
denied). Global approvals are filtered through each task's ACL.

### Task action role gates (A5 narrow slice)

- Review actions `POST /tasks/{id}/reviews`, `/accept` and `/reject` require
  an effective project role `owner`, `admin` or `reviewer`, the system actor,
  or a Team Leader actor (`leader` / `team-leader` / `team_leader`) that
  already holds a project write grant (the design's "lead"). Contributors
  and readers get 403; non-members get the hidden 404. Existing
  self-review, review-missing and dependency gates still run after this
  authorization step.
- Dispatch `POST /tasks/{id}/reassign` requires `owner` or `admin`, the
  system actor, or a Team Leader actor with a project write grant. Reviewer,
  contributor and reader roles get 403; non-members are hidden as 404. The
  Worker denial for reassign is unchanged.
- Worker `POST /tasks/{id}/claim` binds the lease holder to the
  authenticated Worker (`holder_type=worker`, `holder_id=<actor>`); a
  request naming another holder or holder type is rejected with 403. A
  Worker may omit the holder fields and the authenticated identity is used.
  Non-Worker callers keep the existing caller-supplied holder contract.
- Worker `POST /tasks/{id}/submit` requires the caller to be the task's
  current lease holder or assignee (actor types are matched when set);
  other Workers get 403. Exact idempotent resubmissions keep their existing
  replay behavior. Human and leader submit behavior is unchanged.
- Scope/standalone tasks whose access follows the task scope rather than a
  project ACL keep that scope authorization.

Remaining A5 gaps intentionally left for follow-up slices: complete, cancel
and assign still use the generic transition project-write gate; task meta
commit (`PUT /tasks/{id}/meta`) is still project-write with only the Worker
guard; checkpoint creation remains project-write; review-gate configuration,
start and vote keep their existing authorization; `POST /tasks/{id}/renew`
still accepts the caller-supplied holder; and other human-contributor task
mutations keep their prior semantics.

## ACL control plane

The service exposes the project ACL control plane under both its public and
internal prefixes:

| Method | Path | Semantics |
|---|---|---|
| GET | `/projects/{uid}/acl` | detail + `ETag: acl-<version>` |
| PUT | `/projects/{uid}/acl` | whole-list replacement (owner/admin guards) |
| POST | `/projects/{uid}/acl` | invite/update one human or team grant |
| PATCH | `/projects/{uid}/acl/{type}/{principal}` | update role/access mode/workspace scope |
| DELETE | `/projects/{uid}/acl/{type}/{principal}` | remove one grant |
| POST | `/projects/{uid}/acl/transfer-owner` | owner-only transfer; previous owner becomes admin |
| POST | `/projects/{uid}/acl/leave` | member self-remove; owner must transfer first |

All ACL mutations—PUT and the POST/PATCH/DELETE/transfer/leave actions—accept
an optional `If-Match` carrying the ETag from GET. A stale value fails with
`412 acl_precondition_failed` and commits no grant/audit change. The action
handlers set the new ETag on their responses. The owner/admin, peer-admin and
last-owner guards run before the mutation; ownerless projects can be given a
first owner by an admin through invite/replacement. `invite_to_room=true` is
rejected (room membership sync is a separate controller flow), and
`idempotency_key` is accepted but not persisted on the invite body.

### Controller legacy project-read gate

The controller's legacy project-scoped read routes (`/signal-events`,
`/attention`, `/tasks/{taskId}` with traces/artifact, `/spawns`, `/history`,
`/events`) consult the service project ACL through the same signed TaskForge
claims for non-admin callers:

- `RoleManager` / `RoleTeamLeader`: any ACL-hidden, plain 404, 403, transport or
  config failure is returned as hidden 404; an ACL allow also bypasses the old
  legacy team-prefix check.
- `RoleWorker`: project-level routes require a service project ACL grant.
  Task-specific routes may additionally pass the D11 read-only self-read after
  the service task row confirms the project and a created-by/assignee/lease
  relation to that worker. Unrelated tasks and other project-level data stay
  hidden.
- `RoleAdmin`: unchanged service-first/legacy fallback behavior.

The project room bind/unbind routes and project replan require owner/admin;
project pause/resume/complete/cancel already require owner/admin.

### Hidden 404 marker and controller fallback

An ACL-hidden project/task read has the same public `404 not_found` body as
a missing resource, but the service adds the internal response header
`X-Atf-ACL-Hidden: 1`. The controller client maps that header to
`taskforge.ErrACLHidden` and answers a hidden 404 without consulting legacy
storage. Only a plain service `ErrNotFound` (no marker) is allowed to fall
back to legacy metadata for a project that has not been imported yet.
Without the marker, the documented "service 404 -> legacy fallback" rule
would re-expose an ACL-hidden project through the legacy S3/meta path.

## Legacy 1.2.8 ACL backfill

The upgrade changes effective visibility: the old implicit owner-team admin
is gone, and 1.2.8 projects may have no `work.project_members` /
`work.project_teams` rows. Run the add-only backfill as part of the upgrade,
before serving the new ACL rules to legacy traffic.

```sh
# default: dry-run, writes only the report
go run ./cmd/project-acl-migrate \
  -work-dsn "$AGENTTEAMS_SERVICE_WORK_DSN" \
  -res-dsn  "$AGENTTEAMS_SERVICE_RES_DSN" \
  -report ./project-acl-migration-<date>.json

# review the report, then apply
go run ./cmd/project-acl-migrate \
  -work-dsn "$AGENTTEAMS_SERVICE_WORK_DSN" \
  -res-dsn  "$AGENTTEAMS_SERVICE_RES_DSN" \
  -apply -report ./project-acl-migration-<date>.json
```

The step is idempotent, add-only, and never deletes a project, task, room,
member or team row:

| legacy shape | action |
|---|---|
| `created_by_type=human` requester (or `owner_type=human` fallback) | insert `project_members(role=owner)` if the principal has no row; existing rows are kept and reported as `owner.conflict` |
| non-human/absent requester | insert `project_acl_audit(action=acl.backfill.needs_owner)` marker; no owner is fabricated |
| `owner_scope != global` + owner team reference | resolve `res.teams` uid/slug to the stable `team_uid`, insert `work.project_teams(team_uid, rw, workstreams/<team_uid>/)` with `access_mode=rw`; existing rows are counted, not rewritten |
| `owner_scope = global` | no team grant (stays L1-only); human requester may still become direct owner |
| owner team not resolvable | `team.unresolved` report entry; no grant fabricated |

Report counters: `projects`, `excluded`, `owner_inserted`, `team_inserted`,
`already_owner`, `already_team`, `needs_owner`, `needs_team`,
`existing_member_conflicts`, plus the per-project `actions`,
`needs_owner_projects`, `excluded_projects` and `unmatched_exclusions` lists.
A second run reports zero inserted rows.

### Owner mapping (`-owner-map`)

When legacy requester attribution is missing or does not identify the right
owner, pass an explicit operator mapping. The file is one JSON object from a
project identifier to a human username or `human_uid`:

```json
{
  "01EXAMPLEPROJECTUID0000000": "alice",
  "legacy-unique-project-key": "01EXAMPLEHUMANUID00000000"
}
```

`project_uid` is preferred and wins if the token could also be another
project's `project_key`. A `project_key` is accepted only when it identifies
exactly one `work.projects` row; mapping the same project twice is also an
error. Every effective target must resolve to exactly one live `res.humans`
row (tombstoned humans in `human_deletions` are excluded); an unknown or
ambiguous human, an unmatched project identifier, an ambiguous `project_key`,
or a malformed/duplicate-key owner-map file fails the whole run with a
non-zero exit before any ACL or project-owner write. Entries for projects
named by `-exclude-projects` are ignored and reported in
`owner_map_ignored_projects`.

An explicit mapping takes precedence over the legacy requester for owner
selection, but the backfill remains add-only: an existing owner member is
kept and reported as `owner.conflict` (with `source: "owner_map"`) when the
mapped human differs. A mapped human that already has a non-owner member row
is likewise a conflict plus `needs_owner`, never an overwrite. On apply, each
`owner.insert` also synchronizes `work.projects.owner_type='human'` and
`owner_id=<human_uid>` when the row is not already synchronized, and writes
the existing `acl.backfill.owner` audit row.

The report adds `owner_map_entries`, `owner_map_projects`,
`owner_map_inserted`, `owner_map_conflicts`, and
`owner_map_ignored_projects`; mapped `owner.insert` / `owner.conflict`
actions carry `source: "owner_map"`. Owner selection and team-grant behavior
without `-owner-map` are unchanged.

### Excluding projects

Use `-exclude-projects` to skip specific `work.projects` rows, for example
test, probe, or fixture projects that must not receive backfilled ACL grants.
Values match `project_uid` or `project_key`; values may be comma-separated or
the flag may be repeated:

```sh
# comma-separated project_uid / project_key values
go run ./cmd/project-acl-migrate \
  -work-dsn "$AGENTTEAMS_SERVICE_WORK_DSN" \
  -res-dsn  "$AGENTTEAMS_SERVICE_RES_DSN" \
  -exclude-projects "01EXAMPLEPROJECTUID0000000,probe-project-key" \
  -report ./project-acl-migration-<date>.json

# equivalent: repeat the flag once per value
go run ./cmd/project-acl-migrate \
  -work-dsn "$AGENTTEAMS_SERVICE_WORK_DSN" \
  -res-dsn  "$AGENTTEAMS_SERVICE_RES_DSN" \
  -exclude-projects 01EXAMPLEPROJECTUID0000000 \
  -exclude-projects probe-project-key \
  -report ./project-acl-migration-<date>.json
```

Excluded rows are removed immediately after `work.projects` is read, before
any ACL row is planned or written. In both dry-run and apply they contribute no
owner/team insert, audit row, conflict, or `needs_owner` marker. Without the
flag the tool scans every project exactly as before. `project_key` is unique
only within an owner scope (`owner_scope`, owner team), so a key excludes every
row with that key; prefer `project_uid` when it is known and review the
dry-run.

The report adds `excluded` (count), `excluded_projects` (matched
`project_uid`s) and `unmatched_exclusions` (requested values that matched no
project). Non-zero `unmatched_exclusions` is printed as a warning; fix typos or
stale values before applying. Apply with the same `-exclude-projects` values as
the reviewed dry-run. Excluding a project is not an ACL grant: the project
stays without backfilled rows and remains hidden under the new rules until an
owner or team grant is set explicitly.

`needs_owner` projects are queryable:

```sql
SELECT project_uid FROM work.project_acl_audit
WHERE action = 'acl.backfill.needs_owner' ORDER BY project_uid;
```

Rollback is per inserted row from the report (nothing else was changed):

```sql
-- for every owner.insert action in the report
DELETE FROM work.project_members
 WHERE project_uid = ? AND principal_uid = ? AND role = 'owner';
-- for every team.insert action in the report
DELETE FROM work.project_teams
 WHERE project_uid = ? AND team_uid = ?;
-- for every needs_owner.mark action in the report
DELETE FROM work.project_acl_audit
 WHERE project_uid = ? AND action = 'acl.backfill.needs_owner';
```

Run in the same maintenance window, or restore the pre-upgrade backup if
rows were changed after the backfill. Every `owner.insert` also updates
`work.projects.owner_type/owner_id`; rollback of that attribution requires
the pre-upgrade backup or an explicit operator update. Legacy filesystem prefixes
(`teams/<team_slug>/shared/projects`, `shared/projects`) stay read-only;
the new project root is `projects/<project_uid>/` (ACL model §8). Also run
the backfill after any legacy meta import so imported projects enter the
work ACL with the same rules.
