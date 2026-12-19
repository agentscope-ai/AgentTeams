# Resources module operations

Generated from agentteams-service/internal/kernel/operations/resources-operations.json — do not edit.

Regenerate with: go run ./cmd/gen-operations -module resources

| Operation | Method | Path | Authz | Audit | Description |
|---|---|---|---|---|---|
| `human.create` | POST | `/api/v1/humans` | create/human | yes | Create a human account (proxied to the controller) |
| `human.delete` | DELETE | `/api/v1/humans/{name}` | delete/human | yes | Delete a human account (proxied to the controller) |
| `human.get` | GET | `/api/v1/humans/{name}` | get/human | no | Get one human by name |
| `human.list` | GET | `/api/v1/humans` | list/human | no | List humans |
| `human.update` | PUT | `/api/v1/humans/{name}` | update/human | yes | Update a human account (proxied to the controller) |
| `manager.create` | POST | `/api/v1/managers` | create/manager | yes | Create a manager (service-native row + controller provision outbox) |
| `manager.delete` | DELETE | `/api/v1/managers/{name}` | delete/manager | yes | Delete a manager (service-native tombstone; controller deprovision via outbox) |
| `manager.get` | GET | `/api/v1/managers/{name}` | get/manager | no | Get one manager by name (admin/manager only; caller-scoped room) |
| `manager.list` | GET | `/api/v1/managers` | list/manager | no | List managers (admin/manager only; response mirrors controller ManagerResponse) |
| `manager.update` | PUT | `/api/v1/managers/{name}` | update/manager | yes | Update a manager (service-native row + controller provision outbox) |
| `resource.import` | POST | `/internal/v1/resources/import` | import/resource | no | Controller -> service resource projection: import Human/Manager/Team CR documents into res.humans/res.managers/res.teams and their projection tables (shared bearer + RFC3339 timestamp replay window) |
| `team.create` | POST | `/api/v1/teams` | create/team | yes | Create a team (proxied to the controller) |
| `team.delete` | DELETE | `/api/v1/teams/{name}` | delete/team | yes | Delete a team (proxied to the controller) |
| `team.get` | GET | `/api/v1/teams/{name}` | get/team | no | Get one team by name |
| `team.list` | GET | `/api/v1/teams` | list/team | no | List teams |
| `team.update` | PUT | `/api/v1/teams/{name}` | update/team | yes | Update a team (proxied to the controller) |
| `worker.create` | POST | `/api/v1/workers` | create/worker | yes | Create a worker (service R1 slice; container is started by the controller) |
| `worker.delete` | DELETE | `/api/v1/workers/{name}` | delete/worker | yes | Delete a worker (native R2-5 tombstone; deprovision is dispatched asynchronously) |
| `worker.get` | GET | `/api/v1/workers/{name}` | get/worker | no | Get one worker by name |
| `worker.list` | GET | `/api/v1/workers` | list/worker | no | List workers |
| `worker.status` | POST | `/internal/v1/workers/status` | receive/worker | yes | Controller -> service observation writeback: upsert observed worker status rows (shared bearer + RFC3339 timestamp replay window) |
| `worker.update` | PUT | `/api/v1/workers/{name}` | update/worker | yes | Update the worker spec (proxied to the controller; on 2xx the response spec is mirrored into res.workers) |

## Parameters

### human.create

- `name` (body) (required) — Human name
- `spec` (body) — Human spec (displayName, email, permissionLevel, accessibleTeams, capabilities, modelAccess)

### human.delete

- `name` (path) (required) — Human name

### human.get

- `name` (path) (required) — Human name

### human.update

- `name` (path) (required) — Human name
- `spec` (body) (required) — Human spec (controller envelope)

### manager.create

- `name` (body) (required) — Manager name
- `spec` (body) — Manager spec (model, modelProvider, runtime, soul, agents, skills, mcpServers, env, state)

### manager.delete

- `name` (path) (required) — Manager name

### manager.get

- `name` (path) (required) — Manager name

### manager.update

- `name` (path) (required) — Manager name
- `spec` (body) (required) — Manager spec (controller envelope)

### resource.import

- `humans` (body) — Array of raw Human CR JSON documents
- `managers` (body) — Array of raw Manager CR JSON documents
- `teams` (body) — Array of raw Team CR JSON documents

### team.create

- `name` (body) (required) — Team name
- `spec` (body) — Team spec (description, admin, members, leaderName, heartbeatEvery)

### team.delete

- `name` (path) (required) — Team name

### team.get

- `name` (path) (required) — Team name

### team.update

- `name` (path) (required) — Team name
- `spec` (body) (required) — Team spec (controller envelope)

### worker.create

- `name` (body) (required) — Worker name
- `team` (body) — Owning team
- `runtime` (body) — Worker runtime (qwenpaw/openclaw/hermes)
- `image` (body) — Worker image override

### worker.delete

- `name` (path) (required) — Worker name

### worker.get

- `name` (path) (required) — Worker name

### worker.list

- `team` (query) — Filter by team
- `limit` (query) — Page size
- `cursor` (query) — Page cursor

### worker.status

- `workers` (body) (required) — Array of {name, generation, phase, containerState?, matrixUserID?, roomID?, message?, lastActiveAt?, agentStatus?, runningTaskCount?, lastRunAt?, lastFinishAt?}

### worker.update

- `name` (path) (required) — Worker name
- `spec` (body) (required) — Worker spec (controller envelope; If-Match / Idempotency-Key honored end to end)

