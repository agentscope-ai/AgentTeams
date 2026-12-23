---
name: team-management
description: Use when admin requests creating or deleting a team, importing a team, managing team composition, adding/removing workers from a team, or delegating tasks to a Team Leader.
---

# Team Management

A Team consists of 1 Team Leader + N Workers. The Team Leader is a special Worker with management skills that handles task decomposition and assignment within the team. Manager delegates tasks to Team Leaders, not directly to team workers.

## Team deletion

Before deleting or replacing a Team, follow “Deleting a Team” in `references/team-lifecycle.md`. Complete task cleanup before deleting the Team.

## Team checks

For creation, imports and requested optimization, follow the TeamHarness
`resource-management` guide at
`/opt/agentteams/plugins/teamharness/skills/manager/resource-management/team-checks.md`
when available. Review role ownership, dependencies and handoffs before creation
and verify readiness afterwards. Use diagnostics only on an explicit request.

## Quick Create

Before creating a Team, read `references/create-team.md` and confirm its Team Admin. If the requester has not specified one, ask them to choose the current conversation user or another existing Human using the `team-admin` dropdown described there. Wait for their selection; never silently assign Global Admin.

```bash
# 1. Create each Worker CR with worker-management, then reference them
agt create team \
  --name <TEAM_NAME> \
  --leader-name <LEADER_NAME> \
  --admin <HUMAN_RESOURCE_NAME> \
  --workers <w1>,<w2>

# 2. @mention the Leader in Leader Room to assign task
```

The Team command fails if a referenced Worker does not exist. Configure model, runtime, image, resources, identity, skills, MCP, channel policy, and lifecycle on each Worker CR. After Team reconciliation, @mention the Leader in the Leader Room; the Leader will coordinate referenced workers in the Team Room.

> Full workflow: read `references/create-team.md`

If admin asks for CPU or memory requests/limits, update `Worker.spec.resources`. Changing resources recreates that Worker's container, so confirm it is not mid-task.

## Gotchas

- **Team Leader is a Worker container** — same runtime, but with team-leader-agent skills instead of worker-agent skills
- **Team workers only talk to their Leader** — their groupAllowFrom has [Leader, Team Admin], NOT Manager
- **Manager only talks to Team Leader** — never @mention team workers directly
- **Team Room includes Team Admin** — it's Leader + Team Admin + all team workers (no Global Admin unless they are Team Admin)
- **Leader Room is standard 3-party** — Manager + Global Admin + Leader (same as regular worker room)
- **Leader DM is Team Admin ↔ Leader** — for team-level management
- **Choose Team Admin explicitly** — use `agt create team --admin <HUMAN_RESOURCE_NAME>`; the wrapper uses `--team-admin`. You must supply an existing Human. Never assume Global Admin.
- **Delegated tasks use `--delegated-to-team`** — so heartbeat knows to check with Leader, not workers
- **Team never owns Worker runtime configuration or lifecycle** — update the referenced Worker CR directly

## Operation Reference

| Admin wants to... | Read | Command |
|---|---|---|
| Create a new team | `references/create-team.md` | `agt create team` |
| Understand team lifecycle | `references/team-lifecycle.md` | — |
| Delegate task to team | `references/team-task-delegation.md` | — |
| Add/remove worker from team | `references/team-lifecycle.md` | `agt get teams` |
| Stop/delete a member Worker | `references/team-lifecycle.md` | `scripts/lifecycle-worker.sh` (per worker) |
