# Team Lifecycle

## Team States

- **Active**: Leader and workers are running, team is operational
- **Degraded**: Some workers stopped or unavailable, Leader still running
- **Pending**: Team references are valid but required Worker identities or rooms are not ready yet

Check status: `agt get team <TEAM_NAME>`

## Adding a Worker to an Existing Team

1. Create the Worker CR first if it does not already exist
2. Update `Team.spec.workerMembers` via `agt update team` or `agt apply -f`
3. Controller joins the referenced Worker to the Team Room and updates coordination context

## Removing a Worker from a Team

1. Remove the Worker reference from `Team.spec.workerMembers`
2. Controller removes Team-owned communication policy and updates coordination context
3. The Worker CR, container, credentials, and Worker-owned configuration remain intact

## Deleting a Team

Use this order for an authorized deletion, including deletion before a same-name rebuild. Make sure the request covers permanent removal of task messages and files, including completed and archived work. If the scope is unclear, confirm it before cancelling anything. Removing a member or pausing work does not authorize deletion.

1. Identify the exact Team with `agt get teams -o json`. Record its resource name, storage team name and teamRoomID. List `agt get tasks --team <TEAM> --all -o json` using the owning team ID. Follow every `next_from` with `--from` while `has_more` is true. Require a complete result. Check task ownership and collect distinct task `room_id` values. Never target a source room, Team chat, private chat or another team's tasks.
2. Stop all active main tasks first. For each, run `agt task cancel <MAIN_ID> --team <TEAM> --reason "Team deletion"`. This covers unfinished executions. Recheck main and child states before removing any room. If synchronization is pending, retry with the same reason. A cancellation receipt alone does not prove running tools stopped. If execution continues, wait for the Leader to confirm it has stopped.
3. Check `agt task-room status <ROOM_ID>` for each task room. Require a task room. If still open, run `agt task-room archive <ROOM_ID>`. Recheck that it is archived and can_delete is true, then run `agt task-room delete <ROOM_ID>` and verify deleted is true. Check `agt task-room list --team <TEAM>` for remaining archived task rooms, including on retries. Only remove rooms with verified ownership. Never delete storage manually.
4. Repeat the full task and archived room checks. Only when both are empty and the Team identity is unchanged, run `agt delete team <TEAM_NAME>` with the resource name. Verify removal with `agt get teams -o json` before recreating the Team. Keep referenced Workers intact.

If any check fails, ownership is ambiguous, or new work appears, stop before deleting the Team. Report the affected task or room and the failed step.

## Task Delegation to Teams

When Manager receives a task that semantically matches a Team's name,
description, Leader, or Worker roster:

1. Use `manage-state.sh --action add-finite --delegated-to-team <TEAM>` to track
2. @mention the Team Leader in the Leader Room with the task
3. Team Leader handles decomposition and assignment internally
4. Manager only checks with Team Leader for progress (never team workers)

The Team API does not expose structured team-level domain/expertise/capability
fields for automatic filtering. Worker-level skills may describe individual
members, but Manager delegation is not backed by a structured Team filter.
