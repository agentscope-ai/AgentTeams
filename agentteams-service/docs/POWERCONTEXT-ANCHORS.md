# PowerContext anchor registry

Four AgentTeams anchors map to a PowerContext scope:

| anchor_type | meaning |
|---|---|
| `human` | a human user |
| `team` | a team |
| `agent` | a worker/manager agent |
| `project` | a project or project_node subproject |

The platform mapping lives in the `ops` schema (D127; the `mem` database is
owned by PowerContext's Alembic migrations):

```sql
pc_anchors (
  anchor_type, anchor_id, pc_scope_id, backend_kind,
  capabilities_json, created_at, updated_at
)
```

- `(anchor_type, anchor_id)` is the primary key;
- `pc_scope_id` is unique;
- `backend_kind` defaults to `powercontext`.

A scope is a data partition, **not** an authorization token. Authorization is
resolved by the service ACL/anchor layer before any PC call.

## API

All routes use the service internal auth:

```text
POST /internal/v1/mem/anchors
GET  /internal/v1/mem/anchors/{anchor_type}/{anchor_id}
GET  /internal/v1/mem/anchors-by-scope/{pc_scope_id}
```

Upsert body:

```json
{
  "anchor_type": "project",
  "anchor_id": "prj_...",
  "pc_scope_id": "scp_...",
  "backend_kind": "powercontext",
  "capabilities_json": "{}"
}
```

## Enabling

Set `AGENTTEAMS_SERVICE_OPS_DSN` to the `ops` schema DSN. The migration
runner applies `ops/0030-pc-anchors.sql` and the anchor routes are mounted.
The anchor registry is platform metadata; it does not use the `mem` database.
Without it, anchors and the PC proxy are not available.

The service does not create PC scopes; the controller/root supplies an existing
`pc_scope_id`. Do not treat a client-supplied scope as authorization.

When the proxy is mounted, requests carrying `scope_id` are rejected unless
that scope is present in `pc_anchors` (400 missing, 403 unanchored). This is a
data guard, not actor authorization.

Setting `AGENTTEAMS_SERVICE_POWERCONTEXT_REQUIRE_ACTOR=true` additionally
requires `X-AT-Actor-Type` and `X-AT-Actor-ID`; the actor's anchor scope must
equal the request `scope_id` (401 missing, 403 mismatch). The controller must
forward those headers.
