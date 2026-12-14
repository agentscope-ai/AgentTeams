# agentteams-service (R1)

The AgentTeams data-plane service kernel plus the R1 `resources` slice
(workers create / list / get, transparent PUT/DELETE proxy, status
writeback). Independent Go module, binary and release channel inside the
AgentTeams repository.

The API surface and boot contract are documented in this directory; the
runbook is [docs/OPERATIONS.md](docs/OPERATIONS.md); project ACL authority
and the 1.2.8 legacy backfill are documented in
[docs/PROJECT-ACL.md](docs/PROJECT-ACL.md); the ATHP-MODEL model catalog
read face, seed and license attribution are documented in
[docs/MODEL-CATALOG.md](docs/MODEL-CATALOG.md). The unified migration
line and the module contract (D42/D81) are documented in
[docs/design/migration-and-module-contract.md](../docs/design/migration-and-module-contract.md).

## Layout

```
cmd/agentteams-service/     process entrypoint (boot order, exit codes, graceful shutdown)
cmd/taskforge/            task module binary (UDS-only listener, kernel-supervised)
internal/kernel/
  config/     flag > env > default; dual DSN; no credentials in code
  log/        log/slog JSON
  db/         five-schema pools (res/ops/work/cfg/mem); forward-only migration runner
              (per-schema bookkeeping + boot-time checksum verification, ops.upgrade_leases)
  module/     kernel module lifecycle (Init → Start, reverse Stop, worst-of health)
  httpapi/    /healthz, /readyz, kernel middleware, route mount, internal-token auth
  uds/        unix-socket health face (0600, stale-socket cleanup)
  identity/   CallerIdentity + token-review cache (60s) + auth middleware
  adapter/    service → controller internal client
  outbox/     ops.outbox enqueue + dispatcher (retry/backoff/dead-letter)
  audit/      ops.audit_events writer (same tx as the business row)
  idem/       ops.idempotency_keys (24h, byte-exact replay)
  httputil/   {code,message} envelope + spec-view ETag
internal/modules/resources/ R1 slice: types, store, spec_hash, handlers, views, authz, validate, proxy
internal/modules/knowledge/  Knowledge API: 6 frozen /api/v1/knowledge routes (read-only; fixture or ops-schema DB projection)
internal/modules/memory/  internal memory gateway (/internal/v1/mem), PowerContext content mapping, outbox/events cursor
internal/modules/modelcatalog/ ATHP-MODEL read face: embedded 197-template library + (provider, model) descriptors with read-time template resolution
internal/modules/task/      task module (TaskForge): /internal/v1 task API; owns the work schema (D81)
migrations/res                  forward-only DDL (0001 frozen; 0002+ R2 additions)
migrations/ops                  forward-only DDL (0001-0005, 0024-0029, 0030-0039; 0030-0038 platform memory/KG metadata per D127, 0039 model catalog)
migrations/work                 forward-only DDL (0001-0055; task module line, incl. folded workflow DDL)
migrations/cfg                  forward-only DDL (0001-0012; config models namespace)
operations/workers.json          operation manifest (CLI/Skill generator input)
deploy/higress/routes.yaml       five-route split (never public: /internal/v1)
test/integration                 real-DB tests (build tag integration)
test/e2e                         real binary + fake controller (build tag e2e)
```

## Configuration

Precedence: command-line flag > environment variable > default. There is no
YAML file. No DSN default and no sample credential exists in code.

| Env (`AGENTTEAMS_SERVICE_` prefix) | Default | Notes |
|---|---|---|
| `ENABLED` | `false` | G1 dual mode: false = boot nothing, exit 0 |
| `LISTEN_ADDR` | `:8080` | public HTTP face |
| `UDS` | empty | unix-socket health face, 0600 |
| `RES_DSN` / `OPS_DSN` | required when enabled | seekdb / OceanBase (MySQL-compatible protocol) |
| `SESS_ENABLED` / `SESS_DSN` | `false` / empty | optional session-plane `sess` schema; enabling requires `SESS_DSN` |
| `CONTROLLER_URL` | required when enabled | controller internal API root |
| `INTERNAL_TOKEN` | required when enabled | shared service↔controller bearer |
| `SERVICE_ID` | `agentteams-service` | upgrade-lease holder / audit correlation |
| `DEFAULT_WORKER_RUNTIME` | `openclaw` | mirrors the controller default |
| `DEFAULT_MODEL` | empty | no service-side default |
| `OUTBOX_INTERVAL` | `5s` | dispatcher poll |
| `LOG_LEVEL` | `info` | debug / info / warn / error |
| `SHUTDOWN_TIMEOUT` | `15s` | bounds HTTP drain + module stop |
| `POWERCONTEXT_ENABLED` | `true` | start the PowerContext module; PC is the default memory service (D8) |
| `POWERCONTEXT_PROXY_ENABLED` | `true` | mount the exact internal PC proxy; requires `POWERCONTEXT_ENABLED` |
| `POWERCONTEXT_REQUIRE_ACTOR` | `false` | require `X-AT-Actor-*` and anchor-scope match |
| `POWERCONTEXT_DIR` | `/opt/agentteams/powercontext` | adapter.py directory shipped in the image |
| `POWERCONTEXT_PYTHON` | `/usr/local/bin/python3` | absolute Python for the pinned PC runtime |
| `POWERCONTEXT_SOCKET` | `/run/agentteams/modules/powercontext/powercontext.sock` | PC UDS path |
| `MEMORY_GATEWAY_ENABLED` | `false` | mount the internal memory gateway under `/internal/v1/mem`; requires `OPS_DSN` and a non-empty `CLAIMS_SECRET` (boot validation fails otherwise). Content operations use the PowerContext module proxy when `POWERCONTEXT_ENABLED` and `POWERCONTEXT_PROXY_ENABLED` are set; without it they answer an honest 503. The `mem` schema is PowerContext's own database (D127); the service never opens a `MEM_DSN`. |

The PC database uses PowerContext's own env, not a service DSN:
`POWERCONTEXT_SERVER_DATABASE_KIND` (the image sets `oceanbase`; `sqlite` is
rejected when the service is enabled) and `POWERCONTEXT_SERVER_DATABASE_URL`
(`mysql+aoceanbase://.../mem?charset=utf8mb4`, same seekdb/OceanBase instance
as the service; D52/D127). `POWERCONTEXT_HOME` (image: `/data/powercontext`)
must be writable local disk/PVC for PC's cursor key and plugin state. See
`docs/POWERCONTEXT-MODULE.md` for the deployment matrix and the offline PC
`db-migrate` path.

> **Deployment prerequisite**: the store runs `workers` + `ops.outbox` +
> `ops.audit_events` in **one** transaction on the res pool (a `*sql.Tx` is
> bound to one connection). The ResDSN account therefore needs
> INSERT/SELECT on the `ops` schema as well.

## Build / run / test

```sh
make build
make test            # unit
make race            # -race
make test-integration   # needs AGENTTEAMS_TEST_{RES,OPS}_DSN
make test-e2e           # same DSNs; runs the binary against a fake controller
make image IMAGE=agentteams-service:dev   # multi-stage, non-root, static binary
```

Integration tests run against **standalone seekdb** and **OceanBase 4.4.2**
— the v1 deployment/acceptance engines (design 63) — with MySQL 8 kept as a
SQL-dialect pre-check only (not a deployment target). Without the DSNs the
tests skip, so `go test ./...` stays green on a bare machine.

## Idempotency-Key is scoped to the authenticated principal and bound to the
canonical create request; reusing a key with a different body returns 409
`idempotency_conflict` (migration 0024).

## R1 scope and known gaps

- Native: `POST /api/v1/workers`, `GET /api/v1/workers`,
  `GET /api/v1/workers/{name}`. Proxy: `PUT`/`DELETE` forward to
  the controller byte-for-byte; the service refreshes its row from the PUT
  response (write-through) and soft-deletes on 204/404.
- Status writeback: `POST /internal/v1/workers/status`
  (shared bearer + `X-AT-Timestamp` ±5 min + `X-AT-Request-Id`).
- Resource projection import: `POST /internal/v1/resources/import` accepts
  `{"humans":[...],"teams":[...]}` raw CR documents, upserts them through the
  same `ImportHumans`/`ImportTeams` path as `agentteams-import`, and reports
  per-kind created/updated/unchanged/errors. The controller's resource
  projector posts the full CR set on change (5s poll, content-hash skip; 4 MiB
  batch cap; shared internal bearer + timestamp + request id).
- `team`/`role`/`exposedPorts`: R1 returns `team=team_slug` (no writer yet),
  `role=""` and omits `exposedPorts` — the DB has no role or observed-port
  column.
- get-by-name refreshes observed state and soft-deletes on controller 404;
  spec freshness beyond that still depends on the controller
  writeback because the two spec-hash algorithms differ.
- The transparent PUT write-through emits a generation-only sync event, not
  a full-spec update, so fields the service cannot read back are never
  reverted.
- The controller's `/internal/v1` receiver + status pusher lands in a
  separate PR (branch `feat/agentteams-controller-internal-r1`). With both
  branches the cross-process e2e (controller test tag `service_e2e`) and
  the G1 dual-mode parity test run green on seekdb and OceanBase.
- The outbox dispatcher assumes a single service instance (no
  `SKIP LOCKED`, which seekdb 5.7 lacks); multi-instance claiming lands in
  R2.

Operations runbook (config, failure matrix, outbox statuses, runbook SQL):
[docs/OPERATIONS.md](docs/OPERATIONS.md).

## Request limits

- Request bodies are capped at 1 MiB (MaxBytesReader). Larger bodies get the
  normal 400 invalid_request envelope; a value that exceeds a column width
  (error 1406) is also 400, never a 500.
- TCP: 5s read-header, 30s read, 60s write, 120s idle, 64 KiB headers.
  The UDS health listener uses the same header/idle bounds.

## Security / toolchain

- Requires Go 1.26.11 (go.mod). That patch fixes GO-2026-6859, the net/http
  MaxBytesReader header race that this service's request cap uses.
- vuln scan (govulncheck) is clean; staticcheck is clean.
