# agentteams-service R1 operations runbook

Status: R1 (workers only). This is the operator view of the service; the API
contract and verification evidence are in the service README and tests.

## Configuration

Environment variables use the AGENTTEAMS_SERVICE prefix (flags win over env,
env wins over defaults).

| Variable | Required | Default | Meaning |
|---|---|---|---|
| AGENTTEAMS_SERVICE_RES_DSN | yes | - | res schema DSN. The pool opens every transaction here; ops tables are referenced schema-qualified, so this user must also have ops privileges. |
| AGENTTEAMS_SERVICE_OPS_DSN | yes | - | ops schema DSN (migrations/health use it). |
| AGENTTEAMS_SERVICE_SESS_ENABLED | no | false | Opt in to the session-plane `sess` pool and migrations; requires `AGENTTEAMS_SERVICE_SESS_DSN`. |
| AGENTTEAMS_SERVICE_SESS_DSN | when SESS_ENABLED=true | - | `sess` schema DSN (same DB instance, separate schema/pool/migration line). |
| AGENTTEAMS_SERVICE_LISTEN_ADDR | no | :8080 | TCP listen address (binds all interfaces; put the service behind a gateway in real deployments). |
| AGENTTEAMS_SERVICE_UDS | no | empty | Optional Unix-socket health face (0600). |
| AGENTTEAMS_SERVICE_CONTROLLER_URL | required when enabled | - | Controller internal API base URL (Validate rejects enabled-without-URL). |
| AGENTTEAMS_SERVICE_INTERNAL_TOKEN | required when enabled | - | Shared bearer for /internal/v1 (token review, provision, deprovision, execution). |
| AGENTTEAMS_SERVICE_OUTBOX_INTERVAL | no | 5s | Dispatcher poll interval. |
| AGENTTEAMS_SERVICE_DEFAULT_WORKER_RUNTIME | no | openclaw | Runtime applied when create omits it. |
| AGENTTEAMS_SERVICE_DEFAULT_MODEL | no | empty | Model applied when create omits it. |
| AGENTTEAMS_SERVICE_SHUTDOWN_TIMEOUT | no | 15s | Graceful shutdown budget. |
| AGENTTEAMS_SERVICE_LOG_LEVEL | no | info | debug/info/warn/error (JSON slog). |
| AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID | no | false | Transition gate only: accept an explicit non-ULID `project_uid` on project create while a legacy controller/importer still mints its own ids. Leave unset for new builds and all TeamHarness paths; a non-ULID uid with a known `work.project_aliases` alias is still accepted in its owner scope. |

## Startup and migrations

1. Open res and ops pools, ping both.
2. Acquire the kernel:upgrade lease in ops.upgrade_leases (one migrator across
   replicas), then apply embedded migrations forward-only per schema
   schema_migrations. A file usually holds one statement; several statements
   in one file are split and executed sequentially inside one transaction.
3. Start the outbox dispatcher only when CONTROLLER_URL and INTERNAL_TOKEN are
   both set; otherwise events accumulate for a later deployment.
4. Serve TCP (and optional UDS) health and API.

A crash between DDL and the migration record is safe: every file is
CREATE ... IF NOT EXISTS (or CREATE OR REPLACE VIEW), except the 0024
ALTER, which is covered by the runner's duplicate-name tolerance
(see migrate.go).

## Health

- GET /healthz: process alive. 200 even when the DB is down.
- GET /readyz: 200 {"status":"ok"} when all checks are ok; 200
  {"status":"degraded",...} when degraded; 503 when any check is down.
- UDS serves the same two routes only.

## Failure matrix (verified R1 drills)

| Condition | Observed behavior |
|---|---|
| seekdb/OceanBase stopped | healthz 200, readyz 503, list/create 500 internal; after restart all recover without restarting the service. |
| Controller token-review unreachable | create 502 upstream_unavailable, message identity_resolution_unavailable. |
| Controller token-review OK, provision 503 | create still 201; outbox row status failed with attempts=1 and next_attempt_at backoff; recovery publishes it. |
| Service SIGTERM | in-flight requests drain within the shutdown budget; exit code 0. |
| Restart with failed outbox rows | dispatcher resumes from next_attempt_at; rows publish after the controller recovers. |
| Retry exhaustion | after 5 failed attempts status=dead, attempts=5, last_error kept; no further attempts. |

Retry policy: base 5s, doubling per attempt, cap 5m, dead at 5 attempts
(kernel constants).

## Outbox statuses

- pending: never attempted or waiting for the first attempt.
- failed: an attempt failed; next_attempt_at is set (this is the retry queue).
- published: delivered (or deprovision 404, which is treated as done).
- dead: retries exhausted or the payload/event type is undeliverable.

Listing the backlog:

    SELECT status, COUNT(*) FROM ops.outbox GROUP BY status;
    SELECT id, worker_name, event_type, attempts, next_attempt_at, last_error
      FROM ops.outbox WHERE status = 'failed' ORDER BY next_attempt_at;

A forced replay is safe because delivery is idempotent on
(name, generation, event_type, incarnation): reset status to pending and
next_attempt_at to NULL, do not edit the payload.

## Idempotency

- Optional Idempotency-Key header, at most 128 characters, 24h TTL.
- A retry after the first response replays the stored status and body
  byte-for-byte, including across a service restart.
- Concurrent requests with the same key are not serialized: one wins, the rest
  see 409 until the first record exists; a later retry replays the winner.
- The record is written before the response; a failed record write is logged
  and the create still succeeds (fail-open for availability).

## Request limits

- Bodies: 1 MiB (MaxBytesReader); larger requests get 400 invalid_request.
- A value longer than its column (error 1406) is 400 invalid_request, never 500.
- TCP: 5s read-header, 30s read, 60s write, 120s idle, 64 KiB headers.

## Background task pipeline (scheduler / scanner / notify publisher)

The service can run a background pipeline that dispatches due planned
tasks and loop iterations, scans lease expiry and unblock conditions, and
drains `work.task_outbox` into notification deliveries. It is **OFF by
default**: with AGENTTEAMS_SERVICE_SCHEDULER_ENABLED unset or false the
service starts none of the three roles and `work.task_outbox` rows
accumulate as `pending` without being drained. That is deployment
semantics, not a defect — a stack that does not run background
scheduling simply does not consume its own outbox (rows stay queryable
and replayable once the pipeline is enabled).

| Variable | Default | Meaning |
|---|---|---|
| AGENTTEAMS_SERVICE_SCHEDULER_ENABLED | false | Master gate. When true the service starts the three single-writer roles below. |
| AGENTTEAMS_SERVICE_SCHEDULER_INTERVAL | 10s | Ticker period shared by all three roles. |
| AGENTTEAMS_SERVICE_SCHEDULER_GRACE | 10m | Cron/interval misfire grace window for the scheduler. |
| AGENTTEAMS_SERVICE_NOTIFY_DEFAULT_CHANNEL | (empty) | Fallback delivery channel (`webhook` or `log`) for events without a routing row. |
| AGENTTEAMS_SERVICE_NOTIFY_DEFAULT_TARGET | (empty) | Fallback delivery target for the default channel. |

Behaviour when enabled:

- The three roles share one lease store on `ops.runtime_leases`, one
  scope per role (`taskforge:scheduler`, `taskforge:scanner`,
  `taskforge:notify`), so a single instance holds each role even with
  several service replicas running.
- The publisher drains `work.task_outbox` each tick
  (pending → dispatched → `notification_deliveries` pending → sent).
  An event kind with no row in `ops.notification_routes` falls back to
  the seeded default route (`00000000000000000000000001`): channel
  `queue` when no default channel is configured (delivery rows are
  seeded but never delivered), or the configured channel/target when
  AGENTTEAMS_SERVICE_NOTIFY_DEFAULT_CHANNEL/TARGET are set.
- All three roles pause while a module activation holds the global
  upgrade lease (the same gate that makes HTTP writes return 503).
- Startup log line when up: "task scheduler/scanner started". Absence of
  the line = pipeline off.

Ops queries:

    SELECT scope, holder, expires_at FROM ops.runtime_leases;
    SELECT status, COUNT(*) FROM work.task_outbox GROUP BY status;

A production deployment that wants real external notifications also
needs real `ops.notification_routes` rows (one per event kind) plus a
reachable webhook target; enabling the pipeline alone only moves the
queue.

## Supervised task module (U5-2)

The task module (TaskForge) can run as a UDS-only child process spawned by
the kernel supervisor instead of the in-process handler. Default is OFF:
with AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED unset or false the service
behaves exactly as before (in-process task routes).

| Variable | Required | Default | Meaning |
|---|---|---|---|
| AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED | no | false | When true and a work DSN plus internal token are set, spawn taskforge as a supervised UDS process; /internal/v1 task routes proxy to it. |
| AGENTTEAMS_SERVICE_TASKFORGE_BIN | no | taskforge | Module binary, resolved via PATH. The service image ships /usr/local/bin/taskforge (Dockerfile), so the default resolves in-image; set an explicit path for bind-mounted overrides (e.g. /bin/taskforge). |
| AGENTTEAMS_SERVICE_MODULE_SOCKET_DIR | no | /run/agentteams/modules | Module socket directory; the socket is <dir>/taskforge.sock (0700). The image user app(10001) cannot create the default dir; container deployments must set a writable dir (e.g. /sock on a volume, or /tmp/agentteams-modules). |

The module process self-checks the work schema at start (read-only): the
work schema_migrations ledger must carry at least the embedded work
migration set (53 files, latest 0053, computed from the binary at runtime,
so a newer DB passes) and the core tables tasks, loops,
workflow_instances and attention_records must exist. On mismatch the
process logs "work schema self-check failed" and exits 1; the supervisor
restarts with backoff (MaxRestarts 3) and the /internal/v1 task routes
return 503 while the rest of the service keeps serving.

### Verification recipe (re-runnable)

1. Rebuild the service image; the Dockerfile builds both binaries:
       docker build -t agentteams/agentteams-service:u52 ./agentteams-service/
       docker run --rm agentteams/agentteams-service:u52 sh -c 'ls -l /usr/local/bin/taskforge /usr/local/bin/agentteams-service'
2. Bring up the stack with supervised ON. Use the deployment's staging generator:
       python3 <staging-generator>/gen-stg-run-args.py --bringup --phase 0 --tag u52
   (default --supervised 1; binds $STG_HOST/bins/taskforge as an override
   only when that file exists, otherwise uses the image-baked binary).
   Manual docker run: add
       -e AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED=1 \
       -e AGENTTEAMS_SERVICE_TASKFORGE_BIN=/usr/local/bin/taskforge \
       -e AGENTTEAMS_SERVICE_MODULE_SOCKET_DIR=/sock
   plus the work DSN and internal token, and a writable /sock (named volume
   or /tmp/agentteams-modules).
3. Confirm the module is up and the protocol answers through the service:
       TOKEN=$(docker exec stg-service printenv AGENTTEAMS_SERVICE_INTERNAL_TOKEN)
       curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:12895/internal/v1/projects \
           -H 'Content-Type: application/json' -d '{"name":"u52-probe"}'
       # expect 401 (token gate)
       curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:12895/internal/v1/projects \
           -H "X-Atf-Internal-Token: $TOKEN" -H 'X-Atf-Actor-Type: system' -H 'X-Atf-Actor: u52' \
           -H 'Content-Type: application/json' -d '{"project_uid":"u52-p1","project_key":"u52-p1","owner_scope":"team","name":"U52 probe"}'
       # expect 201
       curl -s "http://127.0.0.1:12895/internal/v1/tasks?project_uid=u52-p1" \
           -H "X-Atf-Internal-Token: $TOKEN" -H 'X-Atf-Actor-Type: system' -H 'X-Atf-Actor: u52'
       # expect 200 {"tasks":[...]}
   The service log shows "work schema self-check ok" from the module and
   supervisor lines for spawn/ready; the socket appears as
   <MODULE_SOCKET_DIR>/taskforge.sock.
4. Crash-restart drill: kill the module process inside the container
   (docker exec stg-service kill -9 $(docker exec stg-service pgrep -f taskforge));
   the supervisor restarts it within the backoff window (ReadyTimeout 1m,
   MaxRestarts 3); routes 503 while down and recover without a service
   restart. After 3 exhausted restarts the module routes stay 503 and a
   service restart is the recovery path.
5. Fallback drill (env OFF): recreate stg-service with
   AGENTTEAMS_SERVICE_TASKFORGE_SUPERVISED=0 (generator: --supervised 0);
   the same curl sequence is served by the in-process handler with the
   same token contract.
6. Self-check failure drill (optional): run the module standalone against
   a fresh, unmigrated work database; it must exit 1 with
   "work schema is not migrated ... expected 53 applied work migrations
   (latest 0053)". The read-only check never mutates the database and
   never runs kernel migrations.

The e2e test agentteams-service/test/e2e/taskforge_module_test.go
(make test-e2e; needs AGENTTEAMS_TEST_RES_DSN / AGENTTEAMS_TEST_OPS_DSN)
covers the same protocol against a real MySQL and is the CI re-run path.

## R1 known gaps

- team/role and exposedPorts are empty/omitted (no DB columns yet).
- The PUT/DELETE write-through is a transparent proxy; native write authority
  is R2.
- The dispatcher assumes one instance (no SKIP LOCKED lease); R2 may add it.
- Spec hashes from the controller and service are not comparable; execution
  refresh uses generation only.
