# knowledge module

**Status: contract + projection backend (indexer) landed.**
The six frozen routes are served behind the Entry/api identity middleware.
Two source implementations exist: the reference in-memory source (fixture
JSON, used by acceptance harnesses) and the production DB projection
(`db_source.go` + `indexer.go`) that reads `knowledge_nodes`/
`knowledge_edges` from the ops schema and rebuilds them from ReMe object
storage (agent scopes) and the PowerContext proxy (human/team/project
scopes). When neither is configured the routes answer the honest
503 "not wired" instead of faking data.

## Routes (frozen)

| Method | Path | Query | Notes |
|---|---|---|---|
| GET | `/api/v1/knowledge/scopes` | — | caller-visible anchors + capabilities |
| GET | `/api/v1/knowledge/{scope}/tree` | `group`, `cursor` | page cap 200, opaque cursor |
| GET | `/api/v1/knowledge/{scope}/graph` | `depth=2` (1..5), `kinds` | frozen node schema |
| GET | `/api/v1/knowledge/{scope}/content` | `path` (required)` | node + body + `content_ref` |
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

## Source selection (deployment seam in `cmd/agentteams-service`)

`knowledgeSourceFromEnv` picks, in priority order:

1. `AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE=<path>` — reference projection JSON
   (`testdata/fixture.json`); load failure falls back to not-wired.
2. `AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND=fixture` — empty reference catalog.
3. ops pool available (`AGENTTEAMS_SERVICE_OPS_DSN`) — **the production
   path**: `DBSource` over `knowledge_nodes`/`knowledge_edges` plus the
   `Indexer` for `reindex`. Seams:
   - ReMe object storage (agent scopes):
     `AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT`,
     `AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ACCESS_KEY`,
     `AGENTTEAMS_SERVICE_KNOWLEDGE_S3_SECRET_KEY`,
     `AGENTTEAMS_SERVICE_KNOWLEDGE_S3_BUCKET` (default `agentteams-storage`),
     `AGENTTEAMS_SERVICE_KNOWLEDGE_S3_REGION` (default `us-east-1`),
     `AGENTTEAMS_SERVICE_KNOWLEDGE_STORAGE_PREFIX` (default `""`).
     Missing/unusable storage leaves agent scopes honestly empty; only
     `reindex` reports `ErrBackendNotWired` (503).
   - PowerContext probe (human/team/project scopes): enabled automatically
     when the in-process PowerContext proxy is mounted
     (`PowerContextProxyEnabled=true`) with an internal bearer token; it
     talks to the service's own `/internal/v1/mem` artifact routes.
4. otherwise — `UnwiredSource`: the six routes answer 503
   `upstream_unavailable "knowledge backend not wired"`, byte-for-byte the
   earlier behavior.

## Projection indexer (`indexer.go`)

### Agent scopes (ReMe object storage)

`Reindex("agent:<w>")` issues a single `ListObjects` over
`<storage_prefix>agents/<w>/` and selects the knowledge projection files:

- **Selection rule**: any `*.md` object whose path-segment sequence contains
  a directory named `memory` or `digest` (path depth capped at 16 segments).
  The rule deliberately matches both the spec layout
  `agents/<w>/{memory,digest}/**` and the live QwenPaw agent-home mirror
  `agents/<w>/.qwenpaw/workspaces/default/memory/**` +
  `.../digest/{procedure,wiki,personal}/*` (verified against the live d41
  RustFS bucket, where the spec layout holds zero files).
- **Exclusions** (non-knowledge state that shares the agent prefix): paths
  containing `.qwenpaw.secret`, `.mc.bin`, `plugins/`, `governance/`, or
  ending in `.db`, `.db-shm`, `.db-wal`.
- **Kind mapping**: an object under a `digest` segment → `digest`; under
  `memory`, a date-named file (`YYYY-MM-DD.md`) or a file inside a date
  directory → `daily`; anything else under `memory` → `memory`.
- **Path semantics**: node `path`/`node_id` are scope-root-relative (i.e.
  relative to `agents/<w>/`). This diverges from the fixture source, whose
  paths are storage-root-relative — the divergence is documented, not a
  bug, and keeps node ids stable across layout aliases.
- Node `meta` JSON carries `uri`, `sha256`, `size_bytes`,
  `last_modified`, `snippet`, `node_scope`, `group`, `origin_agent` —
  everything the read path needs to restore
  `ContentRef`/`Group`/`OriginAgent`/`NodeScope` from the row alone.
- Node bodies are NOT stored in the DB; `content` fetches the live object
  from S3 at `<prefix>agents/<w>/<path>` (500 when the node exists but the
  body is gone — honest).

### Agent graph authority (ReMe `graph_snapshot`)

The KB tree/content/search stay S3-Markdown-backed, but the agent **graph**
is ingested from ReMe's native `graph_snapshot` when a graph client is
configured. This is the single agent-graph authority; the old S3
`[[wikilink]]`/`sources[]` extraction is only the fallback.

- **Endpoints** (both return the version-1 snapshot shape; the direct
  QwenPaw response and the ReMe `Response` envelope `{answer, success,
  metadata}` are both parsed):
  - QwenPaw embedded remelight:
    `GET /api/agents/{agentID}/memory/graph` (worker console, default agent
    id `default`, no auth in the embedded worker context);
  - ReMe HTTP service: `POST /graph_snapshot` (body `{}`).
- **Configuration** (all env vars, empty = feature off = old S3 fallback):
  `AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_URL_TEMPLATE` (required to enable;
  must contain `{owner}`, may contain `{agent_id}`; e.g.
  `http://worker-{owner}:8088/api/agents/{agent_id}/memory/graph`),
  `..._REME_GRAPH_METHOD` (`GET` default, `POST` for ReMe HTTP),
  `..._REME_GRAPH_AGENT_ID` (default `default`),
  `..._REME_GRAPH_BEARER_TOKEN` (optional),
  `..._REME_GRAPH_TIMEOUT` (default 5s). The URL template must include
  `{owner}` so one static endpoint cannot silently serve every agent.
- **Mapping**:
  - snapshot file paths are matched to existing S3 nodes (exact path or
    shortest suffix, so QwenPaw's `.qwenpaw/workspaces/default/` mirror maps
    to `memory/...`/`digest/...` snapshot paths);
  - virtual category nodes (`virtual:wiki|personal|procedure`) are stored as
    `knowledge_nodes` with `kind=digest`, `group=digest`, `virtual=true`,
    `indexed=false`; they are graph-only (`tree`/`search` omit them and
    `content` refuses them);
  - edges from virtual category roots use `kind=contains`; other snapshot
    edges use `kind=wikilink`; `target_anchor` is dropped (the frozen AT edge
    schema has no anchor field and duplicate source/target/kind edges
    collapse);
  - file nodes omitted by the snapshot stay in the S3 tree/content/search
    projection but carry `meta.graph_exclude=true` and never appear in
    `/graph` (graph_snapshot is digest-rooted and intentionally omits daily
    notes with no digest link);
  - snapshot file nodes with no S3 match are still graph nodes
    (`resolved=false`) so a mirror lag does not silently break parity.
- **Provenance**: node meta records `graph_source` =
  `reme-graph-snapshot` or `s3-wikilink`; `graph_exclude`, `virtual`,
  `unresolved` and `not_indexed` survive the DB round-trip. The public graph
  schema is unchanged.
- **Refresh**: no per-request ReMe call; the graph is refreshed by the
  existing projection freshness (60s active / 300s idle TTL, dirty,
  single-flight, nightly rebuild) and the 2-minute agent indexer.
- **Failure**: transport/HTTP/parse failure logs a warning and uses the
  existing S3 wikilink extraction; it never deletes an agent scope.
  QwenPaw with a non-remelight memory backend answers 400 and therefore uses
  the fallback.

### human/team/project scopes (PowerContext)

- A scope is indexable only when a `pc_anchors` row registers it.
- Seven PC families are probed per scope: `profile`, `handoff`, `experience`,
  `skill`, `prompt`, `atomic-memory`, `topic-memory` (page loop, 100-page
  cap per family). A page error aborts the projection with an error before
  the rebuild transaction, so a transient probe failure never deletes the
  previously indexed rows or fabricates a zero-node family.
- Node id = `<family>/<artifact_id>`; `content_ref.kind = "pc"` with
  scope/family/artifact/revision. JSON-object artifacts are served
  compacted as `application/json`; JSON-string artifacts as `text/plain`.
- `artifacts[]` cross-references become `EdgeReference` edges only when the
  target artifact exists in the same scope; PC `sources[]` are deliberately
  not projected (see gaps).
- `Updated_at` uses the artifact `published_at` when present, else the
  reindex time; `versionOf` pins `updated_at` to zero before hashing so a
  rebuild stamp never makes `changed` lie.

### Team-scope invariant

Applied at BUILD time (`applyTeamInvariant` before hashing/writing) and
again at READ time (`filterTeamInvariant` on rows): `team:*` projections
drop `human:*`-scoped nodes and any edge touching them, for every caller.
The node scope is persisted in `meta.node_scope` so the read path can
filter without re-reading authoritative state.

### Reindex semantics

Synchronous delete-then-insert inside one transaction; `changed` compares
the sha256 over the sorted node+edge set (version fingerprint). Unchanged
content → `changed=false`, no writes beyond the transaction.

### Search scoring

Keyword mode scores label ×2 + path ×1 + meta-snippet ×0.5 over the
scope's projected rows (team invariant applied), capped at 50 hits;
`mode=hybrid` returns the same keyword results with `degraded=true` until
embedding support lands.

## Design mapping and differences

- Paths/params and graph schema follow the frozen Knowledge API design.
- Ownership moved **Controller → service module** (2026-11-18 decision; the
  original design diagram still says Controller).
- `reindex` v1 is synchronous + `changed` flag; the async job/202 pattern of
  §4.4 is deferred.
- `content_ref` is the flat v1 form of SCOPE-MODEL §6.5.
- Project ACL uses participating teams + scope `members`;
  `res.project_members` lookup is not wired (gap).
- TTL 60/300s, single-flight, nightly rebuild (§5.5) are not in v1;
  `stale` is plumbed through from the source (always false in v1).

## Wiring / tests

- `cmd/agentteams-service/main.go` mounts the six routes under `authed`
  (public face) and under `knowledgeIdentity` on the internal mux
  (`/internal/v1/knowledge/*` for the controller gateway).
- `go test ./internal/modules/knowledge/ -count=1`:
  - contract tests (`source_test.go`, `types_test.go`) against the reference
    source;
  - S3 client request-shape tests (`s3_test.go`, stdlib SigV4, no AWS SDK);
  - PC probe wire tests (`pc_probe_test.go`);
  - indexer unit tests on sqlmock (`indexer_test.go`) covering agent
    projection, selection rule, PC projection, team invariant, versioning;
  - DBSource unit tests on sqlmock (`db_source_test.go`) covering scopes
    UNION, scope existence semantics, pagination, graph depth/kinds, team
    invariant on reads, content fetch paths, search scoring, reindex
    delegation;
  - full-HTTP e2e over the real httpapi + identity middleware + sqlmock
    (`e2e_db_test.go`): scopes listing, worker own-scope tree, no-leak
    404s, team human-row exclusion, registered-but-empty scopes,
    L1-only reindex (403 for worker).
  - external fixture e2e (`e2e_test.go`) keeps the frozen-API byte checks
    against the reference projection.
- `go-sqlmock` is a test-only dependency already present in the base
  `go.mod`; this branch adds no runtime dependency.

## Known gaps (v1)

- PC artifact `sources[]` references are not projected into
  `knowledge_edges`; cross-scope source references stay inside PowerContext.
- The live RustFS bucket has **zero** files in the spec layout
  `agents/<w>/{memory,digest}/**`; all live content sits in the QwenPaw
  agent-home mirror layout, which the directory-segment selection rule
  covers (layout-alias question: resolved by design).
- Team-scope membership (which agents' content belongs to a `team:`
  projection) is not derivable from the ops schema alone; team content
  arrives via the PC probe per scope.
- `res.project_members` ACL lookup is not wired (documented approximation).
- Nightly rebuild / TTL cache of §5.5 awaits a scheduler; reindex is
  manual (L1) in v1.
