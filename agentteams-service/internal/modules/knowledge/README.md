# knowledge module — W4 Knowledge API (1412-02 §4.2)

**Status: contract + read-only face landed; projection backend not wired.**
The six routes are served by this module behind the Entry/api identity
middleware; the KB/KG indexer (PC artifacts/sources for human/team/project,
ReMe graph for agent → `knowledge_nodes/knowledge_edges`) is the remaining W4
gap. `UnwiredSource` makes that state explicit (503) instead of faking data.
## Routes (frozen, 1412-02 §4.2)

| Method | Path | Query | Notes |
|---|---|---|---|
| GET | `/api/v1/knowledge/scopes` | — | caller-visible anchors + capabilities |
| GET | `/api/v1/knowledge/{scope}/tree` | `group`, `cursor` | page cap 200, opaque cursor |
| GET | `/api/v1/knowledge/{scope}/graph` | `depth=2` (1..5), `kinds` | frozen node schema |
| GET | `/api/v1/knowledge/{scope}/content` | `path` (required) | node + body + `content_ref` |
| GET | `/api/v1/knowledge/{scope}/search` | `q` (required), `mode=keyword\|hybrid` | 50-hit cap; `degraded` flag |
| POST | `/api/v1/knowledge/{scope}/reindex` | — | synchronous, idempotent, L1 only |

`{scope}` = `<kind>:<owner>`, kind ∈ human|team|agent|project (single path
segment). Subproject scopes are deferred in v1 (SCOPE-MODEL §1).

Graph node schema (byte-frozen): `{id,kind,path,label,scope,virtual,resolved,
indexed,origin_agent}`; edges `{source,target,kind}`.
## Authorization (Entry/api identity → Policy in `authz.go`)

- **L1** (`admin`/`manager`): all scopes; the only role allowed `reindex`.
- **L2** (`human`, permissionLevel 2): own `human:` scope; `team:` in
  accessibleTeams; `project:` whose teams intersect accessibleTeams.
  Never another human's scope, never an agent scope.
- **L3** (worker-scoped human): explicitly assigned `agent:` scopes, read only.
- **team-leader**: own team, its projects, its team's agent scopes (ops read).
- **worker**: its own `agent:` scope only.
- Unauthorized scopes answer **404** (no existence leak). `team:*` projections
  never expose `human:*` nodes or edges touching them (all callers).
## Mapping to 1412-02 / differences

- Paths/params and graph schema: **identical** to §4.2 L201-212.
- Ownership moved **Controller → service module** (2026-11-18 decision; the
  1412-02 diagram still says Controller).
- `reindex` v1 is synchronous + `changed` flag; the async job/202 pattern of
  §4.4 is deferred with the indexer.
- `content_ref` is the flat v1 form of SCOPE-MODEL §6.5 (not yet the nested
  pc/mfgraph/external object); it is forwarded, never resolved here.
- Project ACL uses participating teams + scope `members`; `res.project_members`
  lookup is not wired (gap).
- TTL 60/300s, single-flight, stale flag, nightly rebuild (§5.5) await the
  indexer; `stale` is plumbed through from the source.
## Wiring / tests

- `cmd/agentteams-service/main.go` mounts the six routes under `authed`.
- Env: `AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE=<json>` (reference projection;
  see `testdata/fixture.json`) or `AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND=fixture`
  (empty reference catalog). Default = honest 503 until the indexer lands.
- `go test ./internal/modules/knowledge/ -count=1`: table-driven contract
  tests + e2e (real httpapi + identity middleware + httptest, in-memory
  fake PC/ReMe) — no MySQL/PC/container needed.
- PC integration gaps: indexer, PC artifact/source reader, ReMe agent graph
  ingest, project membership ACL, L1 audit rows, publication gating.
