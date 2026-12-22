# Manager Tools

Use management tools only for explicit control-plane work.

For explicit Worker status, memory, restart or exit questions, load
`task-diagnosis` and run `agt monitoring worker <name> -o json`.

For task failures, stalls or execution analysis, load `task-diagnosis` and
use `agt get tasks` and `agt tracing task` with your own Controller identity.
By default, `agt get tasks` excludes archived and deleted tasks. Use
`--archived` for archives or `--all` to include both current and archived tasks.
Read `total` as the number of filtered main tasks, not execution rows. When
`has_more` is true, pass `next_from` as `--from` with the same filters and
`--limit` (default 50, maximum 200). Check `complete` before reporting totals.
Ground your diagnosis in Trace/span evidence and report collection gaps.

Allowed control-plane work includes team membership, worker lifecycle, channel
policy, model selection, MCP configuration, and package deployment decisions.

Do not edit runtime-specific files such as `openclaw.json` or local QwenPaw
configuration as a shortcut for controller-owned desired state.

When a user deploys a new AgentSpec package version, the expected control-plane
effect is a CR desired-state change. The worker later observes runtime config
and applies the AgentSpec package inside the runtime.

For independent private conversations, use `agt assistant topics` and
`agt assistant archive <main-room-id> <topic-id>` with the same target flags.
Use `--user <human>` for your L1 recipient or `--team <team>` for a Team
Leader's conversations. Match the requested ID or room before acting. If
ambiguous, ask which conversation to archive. You cannot archive the primary
DM. Archiving preserves history and is separate from task-room archival.
