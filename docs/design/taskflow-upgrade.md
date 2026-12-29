# Upgrading from TaskFlow

Use the common `task` tool for new work. Send `create` once for an authorized
request, or reuse the registered main ID from the handoff and send `plan`.
Upgrade the Controller and the TeamHarness bundles together so pending
handoffs receive the current planning instructions.

The upgrade does not rewrite task IDs, rooms, history, receipts, or artifacts.
Keep the original storage and room memberships mounted. Use existing Task
details and room history to inspect completed work. Do not replay completed
requests or copy accepted outputs into a new task.

| State before upgrade | How to continue |
| --- | --- |
| Registered main Task without an execution plan | Use `task plan` on the same ID with the original request. |
| Controller-managed Task | Keep using `task` and the prepared execution context. |
| Existing legacy main plan or Project node | Resume the original plan, roll forward pending assignments, and review the original submissions through the compatibility tool. |
| Old client retrying `start_task` | Check for the persisted plan first. For an existing legacy plan use `advance_task`. For an unregistered request use the common Task intake. |

## Compatibility scope

Normal MCP discovery omits `taskflow`. Older clients can still call it directly
to finish persisted work. If the client requires discovery, set
`AGENTTEAMS_LEGACY_TASKFLOW=1` **only for the compatibility MCP process**.
This changes discovery only. It never enables `start_task`, overrides the
runtime role, or lets the Manager access legacy operations. For example, as a
Leader with mcporter, inspect the original assignment with

```sh
AGENTTEAMS_LEGACY_TASKFLOW=1 mcporter call --stdio python3 \
  --stdio-arg /opt/agentteams/plugins/teamharness/mcp/server.py \
  taskflow --args '{"action":"check_task","payload":{"taskId":"existing-id"}}'
```

Use the legacy execution and delegation skills only for these assignments.
ProjectFlow and Loop still depend on the compatibility dispatcher until
their own retirement. Remove the process override once those assignments end.
