# Task coordination and delivery

A main task owns the goal, acceptance criteria, execution graph, task room and
original reply route. Each Worker assignment is an execution task. Its
`main_task_id` and `parent_task_id` describe containment. The `depends_on`
edges describe ordering within the plan. Use `task_kind` to distinguish
`main`, `execution` and read-only `history` records.

## From request to delivery

1. A Manager or Leader uses `create` for an authorized request. The Leader
   uses `plan` to assign execution nodes and `amend` to adjust unfinished work.
   The Controller dispatches ready nodes and tracks each assignment separately.
2. The assigned Worker uses `begin` to prepare inputs and `submit` to report
   the outcome. The submission binds the report and file versions to the
   execution. A retry after an uncertain write starts by reading current state.
3. The Controller can advance eligible successful work automatically. When
   review is required, the Leader uses the current `submissionId` for `accept`
   or `reject`. Required human approvals still apply. Conditional writes
   preserve concurrent decisions on other nodes.
4. If accepted work proves incorrect, the Leader uses `rework` with the
   accepted submission identity, revised specification and reason. Recheck
   the replacement execution and affected dependents. Keep unrelated work
   and verify the current artifact versions before reporting success.
5. The Leader checks the original goal even when every step has finished.
   Add missing work with `amend` or use `complete` with the final report and
   selected artifacts. Check the delivery receipt for the original conversation.

The `persist` action follows an authorized goal on the same task. A requested
`deadline` or `maxTokens` budget can pause new work. Disabling monitoring
leaves the task intact. Use `cancel` to cancel the task.

See [Task inspection](../usage/task-api.md) for the read APIs and upgrade
behavior, and [the CLI protocol](teamharness/task-cli-protocol.md) for command
parameters and replacement semantics.

For execution stalls, follow the [shared Harness recovery contract](harness-integration-guide.md#managed-task-recovery-context).
An owning Leader may send the observed `reviewToken` to the existing
`retry-execution` endpoint with the main task ID, generation and reason.
This mode creates a BLOCKED submission for review and forbids replacement
instructions. A stale token requires a fresh read. Omit the token only for
an independently verified safe replacement.

## Coordination receipts

Task records hold authoritative business state. The Controller
resolves the registered recipient and delivers scoped control notifications through
the existing Matrix ingress. Matrix also carries progress,
artifacts, approval cards and final reports; progress projections do not start
another Agent turn.

Task notifications use the existing Matrix ingress of QwenPaw, OpenClaw, Hermes,
DeepSeek Harness, OpenHuman and Codex. Other Harnesses do not gain a new HTTP
notification server or a QwenPaw console API. The shared receipt validator reads
canonical input and current task identity before native admission; progress
projections do not start peer turns. Updated Harness images are required.
QwenPaw retains its fixed ACK/review prefetch hooks; these are not requirements
on other Harnesses. New deliveries, including Manager handoff, use Matrix.
Existing HTTP outbox receipts retain their recovery path, without adding
notification HTTP endpoints to any Harness.
Enable this path only for a team whose participating runtimes support it:

```text
TEAMHARNESS_COORDINATION_URL=http://<controller>:8090/api/v1/coordination
```

The runtime forwards this variable to the builtin TeamHarness MCP child process.
`POST /api/v1/coordination/events` uses the caller's existing scoped credential.
Its `202` response means durable queue admission, not task acceptance or delivery
to the Human. `GET /api/v1/coordination/events/{id}` exposes a receipt to the
originating Agent, the actual receiving Worker/Leader, and administrators. It includes the final Matrix event ID only
once the original user conversation has actually received the report.

## Event flow

- `handoff`: Manager to a registered team Leader. The original requester and
  source conversation are preserved independently of the coordinator route.
- `task_assigned`: Leader to the assignee in the current task record. The
  delegation identity must match. A prepared assignment waits for its committed
  assigned state before execution.
- `task_submitted`: Worker to its registered Leader, fenced by the current
  submission identity. Submission alone never releases dependent tasks.
- `main_task_ready` asks the Leader to verify the whole goal after the current
  plan is accepted. A revised plan can require another review round.
- `main_task_completed` carries the completed result back to the saved
  requester route. The Controller verifies the completion and Leader identity.

## Delivery semantics

For a saved Task plan, the Controller checks each ready Worker's room membership
before admitting that assignment. If a Worker cannot join, independent branches
continue. Consumers still need the exact completed prerequisites. An assignment
receipt of `queued` confirms durable admission only. `pending` means the
Controller will retry. Keep the same plan and inspect the per-node receipts.

The room overview and review messages are progress updates. The Controller tries
to display them promptly and retries missing updates with stable Matrix transaction
IDs. A delayed update may appear after a dispatch. A saved handoff, submission,
or acceptance can advance without a chat reply checkpoint. Control notifications
still require their authenticated recipient and task identity.

A Leader may inspect a node after a write with an unknown outcome. Reading its
state preserves the operation ledger. Retrying a mutation still requires proof
that the retry is safe. Required human approvals and cancellation checks apply
throughout recovery.

The outbox is separate from task state and uses strict object-store conditional
writes and leases. Restart resumes the saved delivery receipt. Repeated
admission with the same identity reuses the receipt; changing its payload is
rejected. Paused plans wait, while cancelled or superseded execution identities
do not start another run.

Paused deliveries do not expire by elapsed queue time. Native executions use
the runtime's configured execution budget; the transport does not replace it
with a shorter model timeout. HTTP request timeouts still bound each individual
admission or receipt lookup.

For pre-upgrade HTTP outbox entries only, the native console task API does not provide a durable idempotent admission
lookup. If admission outcome is unknown, the Controller records failure for
operator recovery rather than replaying a potentially side-effecting run. A
missing native execution receipt is also a visible terminal delivery failure;
it is not retried forever or treated as proof of business completion. This
transport does not claim exactly-once execution of external tools.

Failed deliveries are projected with an idempotent receipt ID into the task
room (or the source room for a handoff). Projection retries never replay the
Agent execution. The receipt API exposes both failure and final-user event IDs.

## Recovering a stalled submission review

Run `agt task get <execution-id>` on the submitted step. Use its
`submissionId` and `notifications.submitted.eventId`. Add `--team <team>`
if the same execution ID exists in several teams.

When `notifications.submitted.status` is `failed`, the owning Leader can use
the common Task tool action `recover_review` with `taskId`, `submissionId`
and `eventId`, or run the equivalent command.

```sh
agt task recover-review <execution-id> --submission <submission-id> --event <failed-event-id>
```

Recovery queues one fresh review for the same candidate. Repeating the same
request reuses the receipt. The previous failed delivery remains available for
inspection. The Worker keeps its original submission and files. In-flight
notifications, stale candidates and closed steps cannot be recovered this way.

For `humanApproval: pending`, the Leader should show the candidate and ask
for confirmation. After the review reply is delivered, the Controller posts a
card in the task room for the registered requester. The node stores the card request ID and Matrix
event ID. Clients submit the choice directly to the authenticated Controller.

```http
POST /api/v1/tasks/{execution-id}/review-decision
Content-Type: application/json

{"submissionId":"<current submission>","requestId":"<card request_id>","eventId":"<card event_id>","decision":"approved"}
```

Use `approved` or `rejected`. The Controller checks the requester, active task,
submission and card binding. It commits the decision to the node's matching
`attention` record together with one Leader notification. A repeated decision
is idempotent while under review. A conflicting decision or stale card returns
409. Only Leader acceptance releases dependent work. Matrix displays the card
and subsequent status. The Controller never polls room history for a decision.
Clients without `reply_format: task_review` need an update to act on cards.
The shared runtime reserves the `task-review-v1:` prefix so the
decision cannot resolve a tool prompt.

An authorized human or administrator can also approve the exact submission
from the CLI after inspection.

```sh
agt task approve <execution-id> --submission <submission-id>
```

Approval requests an independent Leader review. Only acceptance releases
dependent work. The Leader can reject defective results with corrections
while waiting. Chat text and notification receipts grant no approval.

When a change in scope makes a submitted proposal obsolete, the owning
Leader can use `amend` with the execution ID, `remove: true` and a `note`
explaining the change. This archives the submission without accepting its
artifacts. A pending approval becomes superseded. A recorded rejection stays
rejected. Replan any dependent work first. Keep at least one active step.
If a proposal is still required, revise it and obtain fresh approval.

For work that has yet to be submitted, use `amend` with `replacementNodes`
to restructure an unfinished assignment. Resolve uncertain external effects
before replacing work.

### Retry a running execution

A platform Admin, owning Team Admin or current team Leader can retry one stalled execution. Read
the current child metadata and confirm that repeating the work is safe.
A retry fences late submissions. It cannot interrupt an external process
or undo a tool action. Resolve uncertain operations and saved results first.

```http
POST /api/v1/tasks/{execution-id}/retry-execution?team=alpha
Content-Type: application/json

{"mainTaskId":"main","generation":1,"reason":"test run stalled"}
```

Use the observed `execution.generation` of an active `in_progress` child.
The Controller records the reason on the retired attempt, keeps the worker,
spec and approval policy, and repoints waiting consumers to a new execution
ID. Accepted inputs and unrelated branches stay intact.

Both `200` (ready) and `202` (pending plan synchronization) include
`replacementTaskId` and `dispatchStatus`. Neither confirms that a worker
has started. If the response is lost, replay the same request as the same
actor. On `409`, refresh the plan and child before deciding whether
to retry. Use `retry-handoff` for a failed delivery.

## Matrix coordination

Registered managed Harnesses use Controller-originated Matrix mentions for handoff, assignment, submission acceptance and whole-plan closure. The legacy transport setting does not override a managed Harness's Matrix ingress. Old HTTP outbox entries retain their existing recovery semantics. The Controller relays the saved final report to the original Human conversation as the registered Manager after rechecking completed state, without a Manager execution request or another model call. For steps requiring review, the Leader checks the submitted result and any independent QA evidence before accepting.

The Controller sends assignments as the registered Leader and acceptance notices as the actual submitting Worker, with the recipient in `m.mentions`, a fixed description, and a structured coordination packet. Closure is a self-addressed Leader notice. The packet retains the existing bounded spec, original requester route and per-delegation session. The Worker checks the current task fence and its own authenticated dispatch receipt; it does not need permission to list the team roster. Ordinary room history is not prepended to this control request.

Matrix send retries use the same transaction ID. A Worker is marked started only after the task's real ACK changes its authoritative state, not merely after Matrix accepts the message. The outbox continues monitoring task submission and approval resolutions until execution ends. Delivery transport is stored with the outbox entry; changing the local transport setting does not rewrite admitted entries. A cancelled or superseded assignment is ignored.

Workers and Leaders use isolated control sessions and validate their own durable Controller receipt before inference. A self-addressed Leader closure notification also requires that receipt and accepted leaf state. Submission messages remain pending until the authoritative task records an acceptance decision; closure remains pending until the main Task actually completes.

The Worker uses the normal Matrix streaming output path for visible tool calls, execution progress and results. Detailed model reasoning is suppressed for these structured control turns. Responses and edits carry `org.agentteams.progress_only` so visible feedback cannot reopen another Agent execution alongside the authoritative task callback.

Real-model latency evidence remains QwenPaw-only. Other Matrix adapters have ingress/contract regressions; no six-Harness real-model latency SLA is claimed.

## Task-room Human membership

After creating or reusing a task room, the shared `roomflow` calls the
Controller to accept existing invitations for registered team Humans. The
Controller verifies the authenticated Leader's canonical team, the room's
`room.meta` task kind/team/Leader, and current invited membership. Only the
configured team admin, Human members and Humans with access to that team are
eligible; no caller-supplied user list or Human token is accepted. Ordinary
invites outside that scope remain unchanged. Joining uses the existing identity
protocol without registering users, resetting passwords or changing room access.
The operation is idempotent. Older Controllers retain the invite workflow and
return a compatibility marker rather than preventing room creation.

## Prepared protocol context and combined report submission

For opted-in QwenPaw control turns, the runtime supplies the registered team
roster at Human intake and executes the fixed ACK or submission-check operation
before model inference. These operations use the normal scoped tools and
state fences; they do not decide task acceptance. Preparation tool spans remain
part of the measured total. Missing or failed preparation falls back to the
normal tool protocol.

Worker `submit` takes a summary and can include a report and files. A
`REVISION_NEEDED` outcome flags an issue for review. Check the current
submission and its evidence before deciding how to proceed. Leader
`complete` takes a report and can include artifact references. Submission,
acceptance and delivery each have their own receipts.

Latency is not an acceptance gate that can replace delivery quality. Independent
QA retains implementation review, required acceptance cases and relevant
boundary/failure checks; batching calls must not remove necessary work.
Parallel analysis/implementation is appropriate only for a fixed original
contract. A material ambiguity or contradictory result must be resolved before
acceptance and downstream completion, rather than hidden to meet a timing target.

## Managed Matrix adapters

The Controller authenticates the actor, recipient, Team and main-task scope.
`GET /api/v1/coordination/events/{id}` returns the canonical control packet only
to its existing authorized readers. Each Matrix adapter keeps native room/event
deduplication and checks the receipt before allowing a self-addressed closure.
The common Python validator is shipped through the existing shared library
build context, including for Node and Rust Harnesses. Each native bridge retains
its own execution/session lifecycle; no second runtime scheduler is introduced.
Main-task sessions use the canonical team-scoped receipt identity or its actual
Matrix notification event/thread, so equal Task IDs in different teams cannot
share execution/review/closure context. Opaque receipt session strings are never
used as Matrix transport event IDs.

OpenHuman binds the shared server through its existing native MCP stdio client.
Its Task workspace is inside the native sandbox, and the orchestrator exposes
`mcp_list_tools`/`mcp_call_tool` with role-filtered skills. This is required for
ACK/submission/acceptance; receiving a Matrix event alone is insufficient.

Main Task creation by arbitrary Workers is not enabled by changing task kind.
The current automatic planning tool remains a Leader operation; creator access
and coordinating-plan write authority are separate admission concerns.
