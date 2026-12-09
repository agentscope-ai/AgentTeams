# Task batch concurrency model (#1820)

This document describes how concurrent task creation and team dispatch
behave in the embedded stack, and the caller conventions that make batch
execution safe. It is the as-built reference for issue #1820 ("concurrent
task creation can drop task ids and team dispatch is serialized").

## Task creation is idempotent and atomic under concurrency

The public task-create route (POST /api/v1/tasks, ProjectHandler.CreateTask
in agentteams-controller/internal/server/task_create.go) registers a main
task through a deterministic, content-addressed identity chain:

1. The task id is derived from the request identity
   (sourceMainTaskID = sha256 of actor, team, leader, and the original
   Matrix source event id). Two creates from the same conversation event
   always produce the same task id; two creates from different events
   never collide.
2. The main-task record is written create-if-absent through the
   TaskStateBackend seam (registerHandoffTasks in
   main_task_lifecycle.go). A concurrent writer that produces the same
   handoff fields converges on the existing record; a different payload
   for the same task id is a 409, never a silent overwrite.
3. Queue admission (CoordinationHandler.enqueue in
   coordination_admission.go) stores the pending delivery with
   PutObjectIfAbsent. If a concurrent admission wins the create race, the
   loser re-reads the stored event: an identical payload converges to an
   accepted, reused admission; a different payload fails closed with a
   409.
4. An optional Idempotency-Key header replays the first successful
   response byte-for-byte (or by resource reference) for up to 24h, so a
   retried create never registers a second task.

The observable contract for callers is therefore: every concurrent
create either returns the task id (201/200 + task.resource) or returns a
typed error (409 conflict, 400 validation, 503 storage unavailable). A
call that fails after registration returns the 503 "task registered;
retry the unchanged creation request to obtain its receipt", which is a
retryable typed error, not a silent id-less success.

Regression coverage: agentteams-controller/internal/server/coordination_admission_race_test.go
(concurrent identical admissions converge to one queue object; the
precondition-failed window converges on an identical winner and conflicts
on a different payload) and task_create_idempotency_test.go (digest
stability and key validation).

## Dispatch concurrency policy

The coordination queue is processed in parallel, not serialized. The
runner (CoordinationHandler.drain in coordination_outbox.go) lists
control/coordination/pending/ and dispatches deliveries concurrently
bounded by a semaphore of 12; each delivery gets its own goroutine and
its own Matrix room. There is no platform-wide "one team task at a time"
gate.

What makes a batch of N team tasks appear to progress one at a time is
the agent layer, not the queue: a Team Leader is a single LLM agent that
handles one conversation turn at a time in its handoff room. While the
Leader is planning task 1, tasks 2 and 3 sit in their rooms (or in the
pending queue behind a Matrix-sync readiness gate) until the Leader's
next turn picks them up. This is an agent-runtime property, not a
platform policy; the platform exposes the queue depth and per-delivery
state through the coordination objects, and it does not serialize
dispatch across teams.

Callers that need parallel progress should use distinct Teams (one
registered Leader each); creates across different teams dispatch
independently.

## Run-id convention for batch execution

The platform does not scope tasks by a run id. Task identity is bound to
the original conversation event, so two runs that send distinct Matrix
messages always register distinct tasks, and reusing a run-id prefix does
not make a new run bind to a previous run's task or lead. The run-id
pollution reported in #1820 ("an old task stays assigned to the
same-named lead") is a caller-side lifecycle problem: the first run's
task remains assigned until the caller cancels or completes it, and the
shared lead then carries both tasks.

Caller convention for unattended batches:

1. Give every run a unique prefix (run id) in titles and specs so
   tasks are correlatable without guessing.
2. Cancel or complete the previous run's tasks before starting the next
   run, or accept that the lead's queue carries both.
3. Treat a 409 from task-create as "this exact request was already
   admitted" (idempotent replay semantics), and a 503 receipt error as
   "retry the unchanged request".

## Evidence trail

- Issue #1820 (2026-12-08) with Millforge E8 batch-run observations.
- fix(controller): converge identical concurrent coordination
  admissions (5c2e9dcaa, 2026-12-08).
- feat(controller): replay task-create responses for an Idempotency-Key
  (b30339693, 2026-12-08).
- feat(controller): gate task dispatch on harness Matrix-sync readiness
  (6c091ac65, 2026-12-08; closes the #1819 readiness gap that made
  staggered batch creates hang).
- test(controller): cover concurrent task-create admission convergence
  (9d812012a, 2026-12-09).
