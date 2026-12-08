# Config module operations

Generated from agentteams-service/internal/kernel/operations/config-operations.json — do not edit.

Regenerate with: go run ./cmd/gen-operations -module config

| Operation | Method | Path | Authz | Audit | Description |
|---|---|---|---|---|---|
| `channel.list` | GET | `/internal/v1/config/channels` | list/channel | no | List channels |
| `channel.upsert` | POST | `/internal/v1/config/channels` | upsert/channel | yes | Create or update a channel |
| `feature.list` | GET | `/internal/v1/config/features` | list/feature | no | List feature flags |
| `feature.upsert` | POST | `/internal/v1/config/features` | upsert/feature | yes | Create or update a feature flag |
| `grant.list` | GET | `/internal/v1/config/grants` | list/grant | no | List route grants |
| `grant.upsert` | POST | `/internal/v1/config/grants` | upsert/grant | yes | Create or update a subject-to-route grant |
| `mcp_server.list` | GET | `/internal/v1/config/mcp-servers` | list/mcp_server | no | List MCP servers |
| `mcp_server.upsert` | POST | `/internal/v1/config/mcp-servers` | upsert/mcp_server | yes | Create or update an MCP server entry |
| `module_pin.list` | GET | `/internal/v1/config/module-pins` | list/module_pin | no | List module version pins |
| `module_pin.upsert` | POST | `/internal/v1/config/module-pins` | upsert/module_pin | yes | Create or update a module version pin |
| `policy.list` | GET | `/internal/v1/config/policies` | list/policy | no | List policies |
| `policy.upsert` | POST | `/internal/v1/config/policies` | upsert/policy | yes | Create or update a policy (quota/approval/allowlist enforced on task routes) |
| `provider.list` | GET | `/internal/v1/config/providers` | list/provider | no | List model providers (cfg schema; internal face behind shared bearer + HMAC claims guard) |
| `provider.upsert` | POST | `/internal/v1/config/providers` | upsert/provider | yes | Create or update a model provider (version-stamped) |
| `route.list` | GET | `/internal/v1/config/routes` | list/route | no | List model routes |
| `route.upsert` | POST | `/internal/v1/config/routes` | upsert/route | yes | Create or update a model route (model alias priority routing) |
| `runtime_default.list` | GET | `/internal/v1/config/runtime/defaults` | list/runtime_default | no | List runtime defaults |
| `runtime_default.upsert` | POST | `/internal/v1/config/runtime/defaults` | upsert/runtime_default | yes | Create or update a runtime default value |
| `runtime_surface.list` | GET | `/internal/v1/config/runtime/surfaces` | list/runtime_surface | no | List runtime surfaces |
| `runtime_surface.upsert` | POST | `/internal/v1/config/runtime/surfaces` | upsert/runtime_surface | yes | Create or update a runtime surface definition |

## Parameters

### channel.list

- `kind` (query) — Filter by kind

### channel.upsert

- `channel_id` (body) (required) — Channel id (key)
- `kind` (body) — Channel kind
- `name` (body) — Display name
- `definition` (body) (required) — Channel definition (JSON object)
- `enabled` (body) — Enabled flag

### feature.upsert

- `name` (body) (required) — Feature name (key)
- `enabled` (body) — Enabled flag
- `value` (body) — Feature value (JSON)

### grant.list

- `subject_type` (query) — Filter by subject type
- `subject_id` (query) — Filter by subject id

### grant.upsert

- `grant_id` (body) (required) — Grant id (key)
- `subject_type` (body) — Subject type (worker/team/human)
- `subject_id` (body) — Subject id
- `route_id` (body) — Granted route
- `enabled` (body) — Enabled flag

### mcp_server.upsert

- `server_id` (body) (required) — Server id (key)
- `name` (body) — Display name
- `endpoint` (body) — MCP endpoint URL
- `transport` (body) — Transport (stdio/sse/http)
- `enabled` (body) — Enabled flag

### module_pin.upsert

- `module` (body) (required) — Module name (key)
- `version` (body) — Pinned version
- `channel` (body) — Channel (stable/beta)
- `enabled` (body) — Enabled flag

### policy.list

- `kind` (query) — Filter by kind
- `scope` (query) — Filter by scope

### policy.upsert

- `policy_id` (body) (required) — Policy id (key)
- `kind` (body) — Policy kind
- `scope` (body) — Policy scope
- `definition` (body) (required) — Policy definition (JSON object)

### provider.upsert

- `provider_id` (body) (required) — Provider id (key)
- `name` (body) — Display name
- `kind` (body) — Provider kind
- `base_url` (body) — Provider base URL
- `api_style` (body) — API style (openai/anthropic/...)
- `enabled` (body) — Enabled flag

### route.list

- `provider_id` (query) — Filter by provider

### route.upsert

- `route_id` (body) (required) — Route id (key)
- `provider_id` (body) — Owning provider
- `model` (body) — Model id
- `alias` (body) — Model alias
- `priority` (body) — Routing priority
- `enabled` (body) — Enabled flag

### runtime_default.upsert

- `name` (body) (required) — Default name (key)
- `value` (body) (required) — Default value (JSON)

### runtime_surface.list

- `runtime` (query) — Filter by runtime

### runtime_surface.upsert

- `runtime` (body) (required) — Runtime name (key)
- `name` (body) (required) — Surface name (key)
- `definition` (body) (required) — Surface definition (JSON object)

