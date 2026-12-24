# PowerContext module boundary

PowerContext (PC) is an upstream Python service. AgentTeams does not vendor
its source tree. PC is the default memory service (D8); it is shipped in the
default `agentteams-service` image and enabled by default.

## Packaging

- pin an upstream release (currently PyPI `powercontext==1.6.3`);
- verify the top-level wheel sha256 against `modules/powercontext/powercontext.lock`
  and `manifest.json`;
- the service image installs the wheel into CPython 3.12
  (`powercontext[builtin,cli,server]`) and copies `adapter.py` plus the
  manifest/allowlist to `/opt/agentteams/powercontext`;
- the service starts only the pinned adapter/PC; it never uses a host-installed
  PC. Module update activation may still point `POWERCONTEXT_DIR` at a
  versioned bundle (`venv.tar.gz`, see `venv.go`);
- `Dockerfile` and `Dockerfile.powercontext` build the same runtime; the
  latter is kept for existing build targets.

The image is glibc (python:3.12-slim) because PC's `builtin` extra depends on
manylinux-only `sqlite-vec`. The 1.6.3 pin adds CPython plus PC's server
dependency set; the optional `seekdb` extra (pylibseekdb, ~52 MB wheel) is
**not** installed because the supported deployments use `kind=oceanbase`
against the shared seekdb/OceanBase instance. An operator who deliberately
wants PC's in-process embedded seekdb can rebuild with that extra.

## Runtime

- module id: `powercontext`;
- UDS only: default socket
  `/run/agentteams/modules/powercontext/powercontext.sock`;
- no public TCP port;
- kernel injects claims/auth and proxies only allowlisted routes;
- default config: `AGENTTEAMS_SERVICE_POWERCONTEXT_ENABLED=true` and
  `AGENTTEAMS_SERVICE_POWERCONTEXT_PROXY_ENABLED=true`, dir
  `/opt/agentteams/powercontext`, python `/usr/local/bin/python3`;
- failure is explicit: missing adapter/python fails module init; missing or
  `sqlite` PC database config fails boot validation; a non-ready PC keeps the
  module's `/health/ready` probe down instead of silently falling back to a
  local store.

## Database (D52 / D127)

The `mem` database belongs to PowerContext and is migrated only by PC's own
Alembic migrations. Platform-owned tables (anchor registry, outbox, derived
knowledge nodes/edges, storage refs) are in the service `ops` schema; the
service does **not** open or migrate `mem`. Use PC's own environment variables,
never a service DSN and never `POWERCONTEXT_DSN`:

| Deployment | PC env | Meaning |
|---|---|---|
| single-node/embedded installer | `POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase`, `POWERCONTEXT_SERVER_DATABASE_URL=mysql+aoceanbase://root@agentteams-seekdb:2881/mem?charset=utf8mb4` | PC connects to the same seekdb instance the service uses (D52), database `mem` |
| k8s/OceanBase | `POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase`, `POWERCONTEXT_SERVER_DATABASE_URL=mysql+aoceanbase://<user@tenant>:<pass>@<host>:2881/mem?charset=utf8mb4` | same OceanBase tenant, database `mem` |
| PC in-process embedded seekdb | `POWERCONTEXT_SERVER_DATABASE_KIND=seekdb` (+ path under `POWERCONTEXT_HOME`) | separate PC-local engine; **not** the D52 shared instance, so not the deployment default |

`POWERCONTEXT_SERVER_DATABASE_KIND=sqlite` is rejected by the service's boot
validation and is not a production profile. `POWERCONTEXT_HOME` must point at
writable local disk/PVC (the image uses `/data/powercontext`) for the cursor
signing key and plugin state.

For Kubernetes, the service Deployment (not yet part of the controller Helm
chart) must set the same PC env explicitly: `POWERCONTEXT_SERVER_DATABASE_KIND=oceanbase`,
`POWERCONTEXT_SERVER_DATABASE_URL` to the OceanBase tenant's `mem` database,
`POWERCONTEXT_HOME` on a PVC, and the image-provided adapter/python paths.
Run the PC `db-migrate` Job above before the service Deployment rolls; the
Job needs the same database URL and the shared evidence directory on one
fixed host (`--lock-coordination single-host`). The service's own migrations
never create or alter `mem`.

For a fresh database PC embedded seekdb initialises on startup; standalone
seekdb and OceanBase require the explicit offline path:

```bash
# OceanBase/standalone seekdb (kind=oceanbase) requires the maintenance
# evidence directory and single-host coordination flags on every step.
powercontext server db-migrate plan --backup skip \
  --evidence-dir /data/powercontext/migrations --lock-coordination single-host
powercontext server db-migrate apply --backup skip --yes --plan-id <plan_id> \
  --maintenance-confirmed --accept-no-backup \
  --evidence-dir /data/powercontext/migrations --lock-coordination single-host
powercontext server db-migrate verify \
  --evidence-dir /data/powercontext/migrations --lock-coordination single-host
```

Stop all PC writers first. Existing v1_6_0 managed databases must run
`db-migrate plan/apply/verify` to reach v1_6_3 before the 1.6.3 server starts;
a fresh first-enable database can be created directly at v1_6_3.

## Allowlist

- `/internal/v1/mem/scopes`
- `/internal/v1/mem/entries`
- `/internal/v1/mem/search`
- `/internal/v1/mem/artifacts`
- `/internal/v1/mem/context/prepare`
- `/internal/v1/mem/context/bootstrap`
- `/internal/v1/mem/work/handoffs`
- handoff continue/commit/acknowledge
- exact artifact reads

Do not proxy PC Dashboard, Code, source-management, or access routes.

## Scope model

Four anchors, one PC scope per anchor:

- `human:<human_uid>`
- `agent:<agent_uid>`
- `team:<team_uid>`
- `project:<project_uid>`

The kernel owns the anchor→scope registry and Context References; an agent
cannot self-report a scope. Writes land in the current scope; promotion to a
team/project scope is explicit and audited.

## Authority split

- TaskForge: task/workflow state;
- PC: memory, handoff, prepared context, work contract;
- ReMe: Markdown agent KB only;
- MFGraph: file versions/snapshots (not implemented here).

PC scope is a data partition, not an authorization token.
