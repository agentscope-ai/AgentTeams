# session module (`sess` schema)

**Status: service-side first slice.** This module owns the runtime-neutral
canonical transcript ledger in the `sess` schema. It is a library + storage
slice: controller ingress, runtime adapters, resume/handoff orchestration and
the public HTTP face are intentionally not part of it yet.

## Boundaries

- The ledger stores **model-visible events** only (system/developer, user,
  assistant, tool call/result, compaction, boundary, error, opaque, gap).
  Matrix remains the room-history authority; Task remains the execution
  authority; PowerContext remains the memory/handoff authority. The ledger
  keeps references (`matrix_event_id`, `task_id`, `handoff_id`,
  `pc_handoff_ref`) and never copies those authorities.
- One schema (`sess`) in the existing service DB instance, with its own DSN,
  connection pool and frozen migration line. No new DB instance and no
  cross-schema foreign keys. The live DB stays on local disk/PVC; object
  storage is for bytes/exports, not the live query store.
- Native per-runtime stores stay untouched for bare agents; adapters map
  native ↔ canonical rather than converting between native formats.

## Configuration

| env | default | meaning |
|---|---|---|
| `AGENTTEAMS_SERVICE_SESS_ENABLED` | `false` | Feature flag: opens the `sess` pool and applies `migrations/sess/` migrations. |
| `AGENTTEAMS_SERVICE_SESS_DSN` | empty | MySQL-protocol DSN for the `sess` schema. **Required when the flag is true**; boot fails during config validation if it is missing. Ignored while the flag is false. |

The service opens the same DB instance with a separate schema account; no
`DB_ENGINE` switch exists. MySQL 8, seekdb and OceanBase are the compatibility
targets.

## Schema (`migrations/sess/`)

| migration | table | first slice |
|---|---|---|
| `0001-sessions.sql` | `sessions` | active: start idempotency, fence, retention metadata |
| `0002-session-events.sql` | `session_events` | active: canonical events, seq, idempotency, payload hash |
| `0003-session-handoffs.sql` | `session_handoffs` | frozen baseline; handoff state machine lands with resume |
| `0004-session-gaps.sql` | `session_gaps` | active: explicit gaps/omissions |
| `0005-session-grants.sql` | `session_grants` | frozen baseline; grant policy is not open yet |
| `0006-session-blobs.sql` | `session_blobs` | frozen baseline; upload/refcount GC lands with bytes |
| `0007-session-outbox.sql` | `session_outbox` | active: ids/versions only, never transcript content |
| `0008-session-deletions.sql` | `session_deletions` | active: soft delete / hard purge ledger |

All timestamps are UTC `DATETIME(6)`; identity columns use `utf8mb4_bin`.
Migrations are forward-only, checksummed by the kernel runner, and keep no
cross-schema FKs.

## Service API

- `CreateSession` — idempotent on `(worker_identity, work_key)`; returns the
  existing session with `created=false` on retry. It assigns the opaque
  `session_id`, initial fence, content policy and `expires_at`.
- `AppendEvents` — validates the canonical v1 ingest subset (unknown schema
  versions, service-owned fields, tool/boundary/truncation rules, content-part
  shapes), re-checks the runtime/instance/process/generation fence, deduplicates
  by `(session_id, event_id)`, assigns monotonic `seq` inside the session row
  lock, writes events + counters + outbox in one transaction, and returns
  `{accepted, duplicates, last_seq}`. A repeated `event_id` with a different
  normalized payload is a conflict, never an overwrite.
- `EndSession` — active → ended; repeated end is idempotent. Appends to an
  ended session are rejected.
- `GetSession`, `ListEvents`, `ListGaps` — read metadata/events/gaps; events
  are always returned in ascending `seq` order. Soft-deleted sessions answer
  not-found.
- `RecordGap` — records explicit seq-range loss/omission metadata without
  fabricating events.
- `Export` — deterministic JSONL (one RFC 8785 JCS object per line, trailing
  LF) plus a canonical manifest (`event_count`, `events_sha256`, gap list,
  files, redaction policy, canonicalization, `generated_at`). The same DB state
  and filter produce byte-identical `events.jsonl`.
- `SoftDeleteSession` / `PurgeSession` — explicit retention actions. Soft
  delete hides the session and keeps content; hard purge removes events/gaps/
  grants/handoffs and leaves a session tombstone plus a deletion-ledger row.
  `ExpiredSessions` / `PurgeableSessions` are read-only candidate lists; no
  automatic destructive job is wired.

### Content and visibility policy

- `sessions.content_mode` defaults to `metadata_only` in the DDL (fail-closed).
  A non-E2EE session is created `plaintext` explicitly; an E2EE session is
  forced to `metadata_only` in this slice (plaintext opt-in is not implemented).
- Metadata-only events must carry `omissions`, may not carry plaintext content
  or `content_ref`, and (for E2EE) may not carry a plaintext hash. Their
  visibility defaults to `e2ee_metadata` and redaction state to
  `metadata_only`.
- `visibility` is a label, not an authorization decision. ACL columns and tags
  are present for the next slice; this slice does not enforce read/export ACLs.
- `session_outbox` payloads contain ids/versions only, never transcript text.

### Policy defaults (pending explicit confirmation)

These are implemented as named defaults in `defaults.go`, not presented as
approved decisions:

- Resume: tail plus explicit omissions.
- E2EE: metadata-only by default (no plaintext or plaintext hash).
- Visibility default: L1 plus task participants (labels only for now).
- Retention: 90 days hot + archive; soft-delete recovery window 30 days;
  destructive purge is explicit and off by default.
- Without a service DB: honest native-only degradation; no local duplicate
  authority.
- PC memory: no automatic transcript/summary import.
- Pi: deferred until its session registration is verified.
- Grants: reader-only (human/team); exporter is not opened.

## Not yet in this slice

- Controller ingestion/fence claims, runtime adapters, resume manifests and
  handoff state machine (the `session_handoffs` table is frozen baseline).
- Public/internal HTTP API and caller ACL enforcement.
- Archive/export job storage, blob upload/refcount GC, outbox dispatcher.
- Secrets/PII scanning pipeline beyond explicit redacted/omitted content parts.

## Tests

```sh
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go test ./...
```

Integration tests run when `AGENTTEAMS_TEST_SESS_DSN` is set (and the kernel
migration test also uses `AGENTTEAMS_TEST_RES_DSN` /
`AGENTTEAMS_TEST_OPS_DSN`):

```sh
go test ./internal/modules/sess ./internal/kernel/db -run Integration -count=1 -v
```

The suite has been run against temporary MySQL 8 and seekdb containers; the
OceanBase 4.4.2 acceptance engine remains an open environment row.
