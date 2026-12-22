# Task room archive

Archive completed, accepted task rooms after their artifacts are uploaded to
the workspace. Archived rooms disappear from every local member's Matrix sync,
while messages, memberships and workspace artifacts remain available. Restore
before continuing collaboration. Private chats, groups and Team rooms are not
eligible.

## Automatic archiving

The elected Controller scans one minute after startup and waits 24 hours
between scans. Set `AGENTTEAMS_TASK_ROOM_AUTO_ARCHIVE_DAYS` on the Controller
or `controller.taskRoomAutoArchiveDays` in Helm. The default is 15 days.
Use 1–365 whole days or 0 to disable the job. Invalid values disable the job
and produce a log error. Manual archive and restore remain available.

Only completed main tasks with matching task and team room metadata qualify.
Active child tasks prevent archiving. The job reads Tuwunel admin history
without joining the room. The last human or agent message, attachment,
thinking block, tool call or result starts the inactivity window. Edits count.
Encrypted messages count conservatively. Room renames, membership, presence,
receipts, reactions and ordinary system notices do not reset the window.
Legacy adapters can identify process notices with a thinking or tool prefix.
If history contains no qualifying message, the job uses `completed_at`.
Missing or incomplete evidence defers the room to another scan.

Restoring a room grants a new inactivity window from the restore audit event.
Automatic and manual archives use the same homeserver operation. Automatic
archives record `task-room-auto-archive` as the actor and never delete files.

## Request flow and permissions

Dashboard -> Dashboard API -> Controller -> Tuwunel.

The Controller authenticates the existing Human Matrix token or agent Service
Account token. It resolves the current Team CR using `room.meta.teamName` and
the Team's effective storage name. It does not trust browser role parameters,
room power levels or old `teamAdmin` metadata for write authorization.

| Caller | Archive / restore | Delete |
| --- | --- | --- |
| Admin / L1 (ALE) | Yes | Yes |
| Manager | Yes | Yes |
| Current owning Team admin | Yes | Yes |
| Current owning Team Leader | Yes | No |
| Other users | No | No |

Deletion additionally requires an already archived task room. Lifecycle writes
use the Controller's homeserver administrator credential, which stays on the
server. Tuwunel rejects direct lifecycle writes by ordinary Matrix identities.
Successful Controller writes record an audit event with the authenticated caller.

## API and CLI

```text
GET  /api/v1/task-rooms/archived
GET  /api/v1/task-rooms/{roomId}/archive
POST /api/v1/task-rooms/{roomId}/archive
POST /api/v1/task-rooms/{roomId}/unarchive
POST /api/v1/task-rooms/{roomId}/delete

agt task-room list --team <storage-name> --team-admin <matrix-user-id>
agt task-room list --human-member <matrix-user-id>
agt task-room status <room-id>
agt task-room archive <room-id>
agt task-room unarchive <room-id>
agt task-room delete <room-id>
```

List filters `team`, `team_admin` and `human_member` are ANDed. They narrow the
caller's joined archived rooms and accessible Team scope. For the Manager,
the Controller uses its administrative archive index across teams. Filters
never impersonate the filtered account.

Use `agt get tasks [--archived | --all] --from 0 --limit 50` for the task
inventory. Deleted tasks are always excluded. By default archived tasks are
excluded too. The zero-based offset and limit (1–200) count main tasks after
filtering. Execution rows stay on their parent's page. Follow `next_from`
while `has_more` is true. A partial result (`complete: false`) counts only
successfully enumerated tasks in `total`.

Existing Matrix APIs and history permissions serve messages
and attachments. Status returns `is_task_room`, `archived`, `can_archive` and
`can_delete`; Dashboard controls use these server capabilities.

## Packaging and upgrade

The matching Tuwunel source is `agentteams-group/tuwunel-agentteams`, branch
`feat/room-archive`, based on upstream stable v2.0.0. Its server-owned archive
flag uses existing room account-data storage, without a feature-specific schema
migration. Upstream version upgrades can still run their own migrations; retain
a pre-upgrade database backup for rollback.

AgentTeams currently supplies a creator power-level override incompatible with
the upstream room-version-12 default. Embedded startup and Helm retain room
version 10 for newly created rooms. Existing rooms are not rewritten. Helm's
startup probe allows first-boot migrations to finish before liveness checks.

Tuwunel 2.0 logs out devices by default on an admin password reset. Initial
password assignment preserves the newly issued session. Its successful-password
login limit also remains enabled; integration tests reuse one Admin session
across cases rather than logging in repeatedly.

The embedded Controller image copies Tuwunel's static `/usr/bin/tuwunel`; rebuild
it after integrating the image pin. The standalone Helm deployment uses that
Tuwunel image directly. Rebuild Dashboard for its Controller relay and archive UI.
Archive retains task files. Permanent deletion first removes the task directories
bound to the archived room, including their execution files and task-scoped
reports. All bound tasks must be completed or cancelled before deletion. If a
file sweep fails, the room stays archived so the deletion can be retried. A
homeserver error after the file sweep leaves the archived room available for a
retry. The homeserver then applies its existing local purge behavior.
