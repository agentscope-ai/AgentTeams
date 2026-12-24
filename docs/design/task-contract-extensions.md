# Task API Contract Extensions

Behavior-verified contract surfaces of the task module that predate this
document. Each section records the implemented contract (endpoints, enums,
error codes, semantics) as probed on the LIVE embedded stack and confirmed by
code inspection. Where a semantics observation is a candidate contract gap,
it is marked under "Open semantics".

## 1. Attention

```
POST /tasks/{id}/attention
POST /api/v1/tasks/{id}/attention/resolve
GET  /tasks/{id}/attention
```

- Request body: {kind, ...}. `kind` is a closed enum:
  `approval | decision | escalation | other`; any other value =
  400 `attention_kind_invalid`.
- Idempotency boundary: a same-kind request **before** the attention is
  resolved reuses the existing record (no new row, reused=true). The **first**
  same-kind request after a resolve creates a new record (attempt+1).
- Resolve body: {kind?, resolution, comment?, evidence?, resolved_via?}.
- `resolved_via` is a closed enum that differs by call path:
  - task-level: `dashboard | im_command | api` (default `dashboard`)
  - loop path: `tool | dashboard | im_reply | im_command | api` (default `tool`)
  - invalid value = 400 `invalid_request`
- Attention records do not touch the task row (task version unchanged).
- Idempotency-Key semantics (all task write endpoints): the
  `h.idempotent(...)` wrapper is **header-driven, not body-digest-driven**.
  No key = passthrough (every call executes for real and the version
  increments); same key = replay returns the first response.
- `POST /tasks/{id}/renew` (lease renewal): body {holder_type (default
  "worker"), holder_id (required), ttl_seconds (default DefaultClaimTTL,
  bounded by Min/MaxClaimTTL)}. Error-code overload: both
  "task not in_progress" and "holder mismatch" map to the same
  409 `lease_held`; clients cannot distinguish the two cases.

Open semantics: the dual resolved_via enums and the renew error-code
overloading are implementation decisions, not design-doc choices.

## 2. Review gate (A5)

```
PUT  /tasks/{id}/review-gate          (configure: reviewer list + max_review_rounds)
POST /tasks/{id}/review-gate/start
POST /tasks/{id}/review-gate/votes
POST /tasks/{id}/review-gate/decide
GET  /tasks/{id}/review-gate
```

- State machine: `none -> in_review -> approved | rejected | escalated`.
- First-cast-settles: the round settles on the first decisive cast; a
  `reject` vote does **not** consume the round budget; exhausting the
  configured budget escalates the gate to admin decision.
- Voting rights (dual gate): `vote` = gate reviewer list OR global admin;
  `decide` = admin-only **and** escalated-only.
- Escalation is recoverable: an escalated gate still accepts PUT
  reconfiguration (reviewer list + budget). After reconfiguration,
  `start` opens a new round. Only `in_review` blocks PUT.
- Actor mapping: an admin REST token surfaces as actor_type=`system`.

Error codes: 409 `review_settled` (vote after settlement), 409 `conflict`
("only an escalated gate may be decided"), 400 "verdict must be
approve|reject", 409 `review_not_configured` (start on unconfigured task),
403 `review_voter_required` (vote without rights).

## 3. Project ACL

```
PUT /projects/{uid}/acl    (authorization = AuthorizeAdmin)
GET /projects/{uid}/acl
```

- Body `ACLUpdate`{owner_team_id?, members[{principal_uid, role}],
  teams[{team_uid, access_mode, workspace_scope?}]}; **whole-replacement**
  semantics inside one atomic transaction; every PUT increments
  `acl_version` and writes `project_acl_audit` before/after snapshot rows.
- `role` closed enum: `owner | admin | reviewer | member | viewer`;
  `access_mode`: `rw | ro`; invalid value = 400 `invalid_acl`.
- An owner-team member acts as project Admin for that project (synthesized
  project-level admin, distinct from global admin).
- Unlike `PUT /projects/{uid}/meta` (If-Match mandatory), the ACL PUT has
  **no** If-Match/CAS: concurrent PUTs resolve to silent last-write-wins
  (audit rows allow after-the-fact attribution but no prevention). A no-op
  PUT still increments `acl_version` (version = write-op count, not
  content version).

Open semantics: CAS absence is an adjudication item.

## 4. Task checklist and reopen (B13-1)

```
POST /tasks/{id}/checklist
POST /tasks/{id}/reopen
```

- Checklist: task-write authorization + **optional** If-Match (0 = unchecked).
  Caps: 50 items/task, 500 chars/item (UTF-8 rune count). Denormalized
  counters: tasks.checklist_json / checklist_done / checklist_total.
  Errors: 400 `checklist_item_empty`, 400 `checklist_too_many_items`,
  400 `checklist_item_too_long`, 409 `conflict_version`. An empty list is
  legal (clears items).
- Accept gate (P2 checklist A+): a task with checklist items requires all
  items done for accept; otherwise 409 `checklist_incomplete` and the task
  state is unchanged.
- Reopen: `POST /tasks/{id}/reopen` reopens a **terminal** task
  (completed/cancelled/revision) as a new attempt from a checkpoint.
  An approved "reopen" approval (reviewer/lead) is mandatory. If-Match CAS
  applies. Body {checkpoint_id?, approval_id?, reason?}; empty
  checkpoint_id = latest checkpoint.
- Store gate order: lockTask (FOR UPDATE) -> checkpoint lookup
  (missing = checkpoint_not_found) -> terminal check
  (409 "task: {task_id} is not terminal ({status}); reopen is only for
  completed/cancelled/revision tasks") -> approval evaluation (missing or
  pending approval = 409 `approval_required`) -> applyRestorePlan
  (pins checkpoint + new attempt + task revision).

## 5. Legacy imports

```
POST /imports/legacy          (global admin only, IsAdmin -- not project admin)
GET  /imports
GET  /imports/{id}            (validates existence: 404 not_found)
GET  /imports/{id}/conflicts  (lenient: unknown id = 200 {"conflicts":[]})
POST /imports/{id}/rollback   (global admin only)
```

- Body {source (default "legacy-meta"), scope (default "global"), path,
  sha256 (absent = contentHash(meta)), dir_name, **project_uid required**,
  dry_run, meta}.
- `dry_run=true` runs pure validation (ValidateLegacyProject) with **zero**
  DB writes.
- Idempotent rerun: same source + path (NULL-safe comparison) +
  content_sha256 + status=completed reuses the existing batch
  (Reused=true).

## 6. Legacy reviews (pass|fail) and progress

```
POST/GET /tasks/{id}/reviews
POST     /tasks/{id}/progress
```

- Legacy review face: `SetReview` with verdict = `pass | fail` (closed
  enum, lowercased). submitted-only (a non-submitted task = 409 "invalid
  transition (status X)"); self-review forbidden (reviewer == submitter =
  ErrSelfReview). reviewer = "type:id". Emits task.reviewed event + audit.
- The legacy face coexists with the review gate (section 2): two review
  semantics and two verdict enums (pass|fail vs approve|reject) on the same
  task resource.
- protocolAcceptGate (W2): with ProtocolEnforce enabled, accept requires an
  existing review with verdict=pass (ErrReviewMissing / ErrReviewNotPassed).
- Progress: `POST /tasks/{id}/progress` is an **append-only** task event
  (kind = "task.progress"). Body {status?, notes?} with notes <= 4000 chars;
  the task status must be assigned|in_progress (otherwise
  400 "invalid progress report (status X)").

## 7. Approvals decide canonical path

The only live decide surface in the embedded topology is the colon form:

```
POST /api/v1/approvals/{id}:decide
```

- The gateway validates the `:decide` suffix; its absence returns 404 with a
  guiding message ("use /api/v1/approvals/{id}:decide").
- The slash form (`/approvals/{id}/decide`) is declared by the service but
  never registered in the gateway route table = dead route in the embedded
  topology (same dead-route family as the project rooms PUT).
- Decision body validation precedes any side effect, so probes against
  unresolvable bodies are safe.

## Sources

Behavior probes: TRACKING-ROUNDS-20261129.md supplements 29-36 (R215 window,
LIVE regtest battery) and supplement 65 (R222 window re-verification).
Code anchors: agentteams-service/internal/modules/task/ (attention.go,
review_gate.go, handler.go, checkpoints.go, protocol.go, projects.go) and
agentteams-controller/internal/taskforge/gateway.go.
