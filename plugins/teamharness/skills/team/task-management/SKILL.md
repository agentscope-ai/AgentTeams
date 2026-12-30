---
name: teamharness-task-management
description: "Use Task and artifact IDs to register, plan, execute, review and complete work."
---

# Task Collaboration

Call the listed native Task tool by exact name including namespace. Check the
list on unknown-name errors. Use `agt task` only in a direct CLI session,
never via a shell tool for managed work. Your runtime binds identity,
permissions, original request, conversation and first dispatch Agent.
Never override role, Project, source room, recipient or storage path.

## Manager intake

Honor preparation and confirmation boundaries. For clarification or a proposed
Issue link, use your assigned tools or ordinary communication with the registered
Leader as appropriate. Return evidence and wait. Register the actual work
once confirmed. Never create a temporary Task to bypass confirmation.

### Team routing

For business work, match the requested outcome against the registered Team roster.
Use `task create` with the suitable `leader` and concise `title` before calculating,
writing, running commands or sending attachments, even for tiny data transforms.
A request to reply or attach here specifies delivery. The Leader chooses the plan and assignees.
The system delivers accepted results here. You may answer questions directly and use
management tools for AgentTeams administration. Perform business work yourself
only after verifying none of the registered Teams can take it. Resolve an unavailable roster first.

### Input references

Each distinct input that independently requests work needs its own creation
receipt for that source event, even for identical requests. The framework handles
transport copies and freshness. Never poll history. Match each title and verify
each receipt before proceeding. Combine only by Human request.
Creating one Task does not settle the others. Handle all pending inputs before
ending intake. Questions, answers, amendments and withdrawals may need no new Task.

- With multiple inputs use the original verified `inputId` (`--input-id`).
  Never invent or renumber references. Include same-conversation supplements
  in order in `relatedInputIds` (repeat `--related-input-id`). Equal text alone
  does not link inputs. Later corrections prevail. Use `spec` only to add
  necessary context. The complete Human request takes precedence.
- For one request spanning an upload and instructions, bind the first input
  and relate the rest. A direct Matrix reply or unique filename can select
  that sender's immediately preceding upload in the same room. For ambiguity,
  ask for a direct reply or exact filename. Never guess or retry unchanged.
- `outcome: input_changed` registered nothing. Interpret the verified new
  message with earlier inputs before acting. Never retry blindly or ask for
  resubmission. Do nothing for a withdrawn unstarted request. For explicit
  withdrawal of registered work use authorized `cancel` on that main `taskId`
  with `reason`. Never claim unverified process termination.

## Plan as Leader

Choose exactly one `action` by intent. Keep fields at the top level.
- New work: `create` on authorized intake.
- Inspection: `get` for state.
- Structure: `plan` with nodes for the first graph. Use `amend` to change an existing graph.
- Review: `accept` verified submissions, `reject` defective pending ones, `rework` defective accepted results.
- Recovery: `recover_review` only for failed notification, `request_blocker_review` for uncertain effects with a token, `retry_execution` only after verified exit and safe replay.
- Closure: `complete` after verification, `cancel` explicit withdrawals, `force_finish` only for diagnosed unrecoverable conditions. Preserve approvals.
- Monitoring: `persist` to start or stop authorized follow-up.
- Artifacts: `files_list` for inventory, `files_read` for text, `files_get` for a local copy.

For every `assignedTo` copy a Worker name verbatim from the current roster.
Never invent Worker names, use placeholders or assign yourself. Copy all public
IDs from verified context. Only local node IDs are yours to choose.

- `plan` takes the admitted main `taskId`, `overview` and `nodes`.
- `amend` takes an execution `taskId`, full revised `spec` and `note` for a step edit.
- `reject` takes execution `taskId`, pending `submissionId`, `note` and
  `replacementSpec` for a correction.
- `persist` with `mode=off` takes main `taskId` and current `generation`.

Your own package bootstrap, onboarding, configuration and readiness checks are runtime administration.
Use installed instructions and tools. Do not delegate them to another Worker or create a business Task for them.
Answer questions and status checks directly. Outside Task rooms, reuse the
relevant Task or register your Team Admin's work before acting. Use `create`
with your registered Leader name, title, original input and prior requirements
for short confirmations. Report failures honestly. On queued receipt retain
the main ID and end intake after all requests. Plan only at admitted handoff
in the Task room unless an older Controller explicitly admits inline planning.
Within a Task room continue that Task. Never substitute chat assignments.

For the first plan use `action=plan`, verified main `taskId`, room `overview` and complete `nodes`.
Each needs a local `id`, roster Worker `assignedTo` (never yourself), concise
`spec` covering inputs, outputs and checks, and explicit `dependsOn` local IDs.
Reserve `[]` for independent nodes. Declare all producer edges including QA.
Use distinct Worker identities for required independent work. Make synthesis
depend on every required upstream result. Minimize nodes within requested scope
and count. For Human approval set `requireHumanApproval: true` on the producer.
The system creates the room, allocates IDs and dispatches ready work.
Correct confirmed no-effect errors including assignees. After uncertainty
`get` the main Task. Retry planning only if still planned without plan ID or
nodes. Reuse saved plans. Check dispatch separately and end your turn.

## Execute as Worker

Use prepared `begin` or call it once with your execution ID. Follow its spec,
previews and directories even on room follow-up. Never ACK again, reconstruct
paths or redownload supplied inputs. Keep inputs read-only. For `purpose: revisionBase`
correct the rejected candidate using `review` without treating it as accepted.
Place every deliverable in `outputDirectory` and tests, databases and temporary
files in `scratchDirectory`. Correct denied destinations without widening access.
Clean up only resources you started and exact scratch paths you created.

Load relevant domain skills. Before repository edits use `teamharness-repository-changes`
or its bundled `skills/team/repository-changes/SKILL.md` if the viewer is unavailable.
For standalone runnable projects include unchanged copies of required accepted
modules. Load them from the delivered tree. Validate a clean snapshot of submitted
files. Never hide missing dependencies with workspace files or runtime paths.

Read actual upstream files before using their values. Evaluate and check requested calculations. Submit computed results, never just copied inputs or unevaluated expressions.

Set deadlines and completion conditions for external operations. Supervise
long-lived processes separately. Wait on running session handles until final
before dependent work, submission or turn end. Never restart to collect results.
Diagnose failures. Limit unchanged attempts to three, then correct arguments,
switch tools or change method. Verify uncertain effects first. Reuse confirmed
idempotent matches. Exhaust safe alternatives before reporting a blocker.

Call the native Task tool with `action: submit`, `taskId`, truthful `status`,
one-paragraph `summary` of changes, checks and gaps, optional detailed `report`
and `files` as a JSON array of output-relative paths. Use `[]` for text alone.
Use `REVISION_NEEDED` for failed validation and `BLOCKED` for inability to proceed.
State attempts, evidence, unverified work and missing capability or decision.
For `SUCCESS` or `SUCCESS_WITH_NOTES` include a short `handoff` in the conversation
language linking one finding to the next action. Use `nextTaskTitles` as hints.
Never name recipients. The system freezes ordinary successful results, sends
the transition or default automatically and routes exceptions and approval gates
to your Leader. A delayed mention need not block a ready assignment.
End after the durable receipt. Never poll, resend files or repeat notifications.

## Review as Leader

On `task_submitted` exceptions or gates use the prepared candidate or `get`
its execution. Check spec, `candidate.id`, status, report and exact artifacts.
Inspect missing evidence once, including packaged dependencies for runnable
projects. Distinguish recorded tests from your inspection. Never edit, execute
or rerun tests. Review the step without waiting for dependent QA.
Use execution `taskId`, exact `submissionId` and evidence in `note`. Omit the
ID of the submission only in native review bound to that candidate.
`accept` verified work. The system releases dependencies. End your turn.

Use `reject` for defects, missing proof or `REVISION_NEEDED`, including defects
correctly found by QA. A rejected execution stays terminal. For correction
supply `replacementSpec`. For failed independent review also give
`replacementNodes` for Developer correction then independent Reviewer recheck.
Use fresh local IDs, entry `dependsOn: []` and only local dependency edges.
Entries inherit upstream inputs and the rejected candidate. Consumers wait for
all leaves. Never bypass recheck or reopen a rejected execution.

For `BLOCKED` cite the blocker. Omit replacement while waiting. If only one
main attachment is missing set `resumeInput` to its exact filename instead
of replacements for one automatic retry, even without Persist. When safe to
resume, `reject` the recorded blocker with updated `replacementSpec`, including
on follow-up. Pass receipts to verify and reuse prior effects.

## Correct an existing Task

For existing graph changes use `action=amend` with `taskId` and `note`. Never send `nodes` on amendments. Verify the receipt, nodes, dependencies
and statuses. Preserve the main Task, approvals and completed work.

- Rename the main Task with `title` alone besides ID and note.
- Update an unfinished execution with full `spec`. The system delivers changes.
  For reassignment or restructuring before submission use `replacementNodes`
  after resolving in-flight effects. Follow the replacements.
- Append missing work on the main ID with `spec` and `replacementNodes`,
  including at final acceptance or after completion. Use fresh local IDs and
  local dependencies only. Only here can each node select completed execution IDs
  in `acceptedInputIds` for frozen inputs. `[]` selects none. Omission inherits
  all on entries and none elsewhere. These inputs add no edges. Rework makes
  consumers wait for replacements. Resume withdrawals only by Human instruction.
- Before reassigning or closing, compare blockers with current requirements,
  dependencies and actual outputs. With documented coverage, amend the reviewed
  blocker with `resolvedBy` pointing to its completed continuation. For unresolved
  `revision` verify the correction and cite the accepted independent recheck
  in that active plan. Never infer coverage from titles or timing. Use `remove: true`
  only for obsolete ungated unstarted steps or obsolete reviewed blockers.
  Omit `spec` for resolution and removal. Never remove revisions, required work
  or approvals. Keep unclear blockers pending.

For defective accepted work use `rework` in the Task room or final acceptance
with execution ID, exact `submissionId`, correction `spec` and `note`.
This preserves evidence and reruns affected steps.

## Read artifacts

Use `files_read` for bounded text or `files_get` for a verified local path.
Supply producer `taskId`, `artifactId` and `version`. Use `candidate.reportFile`
for truncated reports. Continue at the returned offset and version.
If authorized, use `files_put` only for intermediate sharing. For report images
pass `source` and `kind=intermediate`, optionally `name`. Embed returned references
as `![Screenshot](/api/agentteams/tasks/<producer-task-id>/files?team=<team>&artifactId=<artifact-id>&version=<version>)`.
Publish only the report unless separate images are requested. Never expose
private paths, credentials or guessed keys.

## Recover a stalled review as Leader

Use `get` on the execution. Only for `notifications.submitted.status=failed`
call `recover_review` once with `taskId`, current `submissionId` and submitted
`eventId`. Preserve the submission. For pending `humanApproval` show the candidate
and await the system card. Chat or CLI cannot replace approval. Review the
approved candidate before acceptance. Defects can still be rejected.

## Force completion as Leader

Only for diagnosed abnormal states with impractical recovery use `force_finish`
on your main ID in any phase. Inspect current state first. Delay, expired notice,
one failure or a finish request alone never suffice. Prefer review, amendment,
rework or normal completion. Include evidence, unfinished steps and missing
outputs in `reason` plus normal report and verified artifacts. This records
success with a forced completion note. Never imply unverified success or exit.

## Complete as Leader

At `main_task_ready` or follow-up there, verify every requirement against
summaries, reports and actual files. Inspect delivered content against the
requested output. Never infer correctness from a filename or summary alone. Follow `nextOffset` via main `get` with `offset` through
all pages. Resolve pending reviews by exact execution and submission first.
Use `complete` with main `taskId` and one concise requester-facing `report`
covering verdict, checks, gaps and available link. Set `artifacts` to requested
accepted final IDs only, checking versions for duplicate names. Use `[]` for
report only. Leave stage files and logs in Task storage.

After a valid durable plan, submit, accept/reject or complete receipt, end this turn.
The system handles projection, handoff and delivery to the original conversation.
Queued delivery does not establish acceptance. Never forge receipts, inspect
private sessions or repeat reports.

## Retry a stalled execution as its Leader

Own recovery even with Persist off. Use `get` on main and execution. Match
active node, assignee, spec, `revisionOf`, dependencies, accepted inputs,
submission and artifact IDs. Match claims, checkpoints, progress, pending
operations, saved results and delivery to `executionGeneration`. Silence, queue
receipts and container state alone cannot establish failure. Wait for progress,
recover saved results, verify uncertain effects and respect Human decisions.

Check `recovery.issue` in the executing environment. Verify access, inputs
and reachability for PREPARATION_FAILED, change method for RETRY_EXHAUSTED,
check current activity for NO_PROGRESS. For VERIFICATION_REQUIRED or
EXECUTION_INTERRUPTED needing intervention, use `request_blocker_review` with
current `recovery.reviewToken` as `reviewToken`. Without a token leave live
tools alone. This requests BLOCKED review without stopping processes or
authorizing replay.

Both recovery operations above and below require execution `taskId`, `main`,
`team`, string `generation` and evidence in `reason`. Only after verified exit,
resolved cause and safe replay use `retry_execution` once. Give `instructions`
with verified inputs, prior effects to preserve, changed method, bounded checks,
acceptance and exit conditions. Record `replacementTaskId` and `dispatchStatus`.
On conflict or pending sync refresh the plan. Follow the active successor through
claim, input delivery, review, approvals, dependencies and completion. Never
duplicate dispatch. Report unresolved evidence or decisions without exposing secrets.
