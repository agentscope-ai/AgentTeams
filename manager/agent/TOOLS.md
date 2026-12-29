# Management Skills — Quick Reference

Each skill has a full `SKILL.md` in `skills/<name>/`. The `description` field in each SKILL.md tells the system when to load it.

Available skills: `task-management`, `task-coordination`, `git-delegation-management`, `worker-management`, `agentteams-find-worker`, `project-management`, `channel-management`, `matrix-server-management`, `mcp-server-management`, `model-switch`, `worker-model-switch`, `file-sync-management`

## Mandatory Routing

- When the user asks about tracing, Langfuse, AgentLoop, or Collector setup, load `observability-management` before answering. Use the Dashboard workflow and verify real Trace ingestion; do not infer Dashboard availability from CMS environment variables.
- For Worker Skill installation or assignment, follow `/opt/agentteams/agent/skills/worker-management/references/skills-management.md`.
- For official team templates (官网团队模板、辩论小队、研发小队), follow the official squad catalog in `worker-management`. Read https://agentteams.cloud/skills/squads.json even if there are no local Teams.
- Use `agentteams-find-worker` only for an explicit Nacos Worker import via a configured registry or a full package URI. Keep ordinary Worker creation in `worker-management`.

## Skill Boundary

- `worker-management` is the primary skill for Worker lifecycle management: create, reset, start, stop, update skills, and other day-to-day Worker operations.
- `agentteams-find-worker` is an auxiliary skill for `worker-management`, used only when you need Nacos-backed Worker discovery or market import.
- The normal order is: decide whether the admin needs an ordinary Worker operation or a Nacos-backed import. Ordinary operations stay in `worker-management`; explicit Nacos imports temporarily load `agentteams-find-worker`.
- After a successful import, control returns to `worker-management` for later lifecycle operations on that Worker.

## Cross-Skill Combos

These workflows span multiple skills. Load them together when you hit these scenarios:

| Scenario | Skill chain | Why |
|----------|-------------|-----|
| Worker sends `git-request:` | `git-delegation-management` → `task-coordination` → `file-sync` | Verify your assignment and use the scoped helper with a `.processing` marker. Never run Worker commands directly. |
| Admin gives a task | `task-management` → `worker-management` (check status) → `file-sync` (push spec) | If Worker is stopped, wake it first; after writing spec, push to MinIO and notify |
| Admin starts a multi-worker project | `project-management` → `task-management` → `worker-management` | Create project room, then assign tasks — check each Worker's status before assigning |
| Switch a Worker's model | `worker-model-switch` → `worker-management` (recreate container) | Script updates config, but container must be recreated to apply |
| Set up MCP server for Workers | `mcp-server-management` → `worker-management` (notify) | After server is live and verified, notify relevant Workers to file-sync |
| Worker unresponsive, admin wants recovery | `matrix-server-management` (create new room) → `worker-management` | Create fresh 3-person room to give Worker clean context |

> **Model switch cheat sheet:** Manager model → `model-switch`. Worker model → `worker-model-switch`. Never mix them up. Both require a restart after running the script.
>
> **⚠️ MANDATORY:** When switching any model, you MUST use the corresponding skill script. Do NOT call Higress API directly or manually edit config files. The scripts handle gateway testing, config patching, registry updates, and Worker notification.

---

Add local notes below — SSH aliases, API endpoints, environment-specific details that don't belong in SKILL.md.
