---
name: teamharness-task-management
description: "Use the common Task protocol to plan, execute, review and complete tasks by Task and artifact IDs."
---

# Task Collaboration

In a runtime-backed turn, call the native Task tool using its exact name in
the callable tool list, including any namespace. For example, use
`teamharness__task` when the list shows that name. If a call reports an unknown
tool name, correct the name from that list. Use `agt task` in a direct CLI
session. Do not run it through a shell tool to operate on a managed Task.
Your identity and permissions come from your runtime. Do not supply a
different role, Project, source room, recipient or storage path. The task
system preserves the original request, Human conversation and first dispatch
Agent identity.

## Manager intake

Honor explicit pre-dispatch boundaries before classifying an input as authorized
execution. If the Human asks for clarification, preparation or a proposed Issue
link and says to create a Task only after confirmation, do not create a temporary
or preparation Task. Use your assigned tools or ordinary `message` communication
with the registered Leader for the requested preparation, then return its result
and wait. After the Human confirms the specific Issue, register its real Task
once. These instructions also apply to a Leader's direct Human intake below.


### Team routing

When you receive a business request, match the requested outcome against the
registered Team roster before using any tool to do the work yourself. A
suitable Team must receive the request through `task create` with its registered
`leader` and a concise `title`. Verify its Task receipt before moving to the next input.
The Leader chooses the plan and assignees. The task system delivers the accepted
result to the original conversation.

A request to reply here, attach a file in this conversation, or make the result
downloadable here specifies where to deliver the result. For delegated work,
the Task system fulfills that request in this conversation. Create the Task
for the suitable Team and let that delivery return here. A file you previously
created in your own workspace does not satisfy a new independent request.

A request to count or transform supplied data and produce a file is a business
deliverable. The size of the input, the ease of calculation, and your ability
to produce the file do not make it a question you can answer directly. When
the roster includes a Team that handles this work, register the Task before
calculating, writing files, running commands, or sending an attachment.

You may answer questions that require only a conversational answer and use your
management tools for AgentTeams administration. You may perform business work
yourself after comparing it with the roster and verifying that none of the
registered Teams can take it. Resolve an unavailable roster first.

### Input references

When you receive Human input, interpret each supplied message in the conversation.
A complete work request asks you to perform work; a question, amendment, answer
or withdrawal can require no new Task. Determine that meaning before operating.

Your framework identifies transport copies by their source event identity.
Each distinct input that independently requests work needs its own creation
receipt, even if another input requested the same work. Use a previous Task
only for an actual question, correction, cancellation, or other follow-up
about that Task. An earlier delivery does not fulfill a new source event.
Combine independent requests only when the Human asks you to do so.
Use only the Task operations available to your role.
If the user withdraws a request before you have started creating its Task, do not
create one merely to cancel it. For an existing Task, identify the intended Task
and call `cancel` with its main `taskId` and an explicit `reason` when your role
permits it; do not cancel unrelated work or claim
that a running tool has stopped without confirmation. The framework supplies and
checks input freshness; do not poll message history to reconstruct it yourself.

When the framework supplies multiple input references, choose the original
request's `inputId` (CLI: `--input-id`) for each Task you decide to create.
Confirm a request as registered only with a Task creation receipt for its exact
source event. A Task from another input cannot satisfy the current request.
Your framework maps stable `inputId` references to the verified messages shown
as `[Message ...]`. Use the supplied references; do not compute or renumber them.
Message references do not imply a required Task count. Before finishing your turn, address every genuinely independent request
still pending in the supplied inputs. Creating one Task does not settle the others.
Interpret their relationships first; do not bind all creations to the
first message or turn a supplement/withdrawal into another Task.
When later inputs amend the same request, keep the original `inputId` and
supply `relatedInputIds` in conversation order (CLI: repeat `--related-input-id`).
You can reference only supplied inputs from the same Human conversation. The
system captures all selected original bodies; later Human corrections override
earlier conflicting requirements. Use relatedInputIds only for a Human amendment
or supplement to the selected request; equal text is not such a relationship.
Do not turn an amendment into a separate Task.
When a supplied file upload and an instruction clearly form one request,
select the first of those inputs as inputId and include the subsequent ones
in relatedInputIds. For example, select the uploaded presentation first and
include the following request to improve it. For a text-only selection, the Controller
also checks a direct Matrix reply or a unique filename in the immediately
preceding uploads from that sender in the same room. Never infer an attachment
from unrelated conversation history. If a filename is ambiguous, ask the
requester to reply directly to the intended upload or quote its exact
filename. Do not retry the same ambiguous selection or substitute a newer file.
When you begin an execution, use the read-only mainInput files prepared for you.

An `outcome: input_changed` control result means no new Task was registered: new Human input
arrived before admission. Your framework adds the verified new input as a native Human user message
and preserves its reference in the control receipt. It saves that context before
acknowledging the input or continuing inference. Interpret it together with the earlier
request before choosing an operation. This is a normal update, not a failed task; do not ask
the Human to resubmit merely because new input arrived. A withdrawal may require zero Tasks. Do
not blindly retry an obsolete create. The framework handles later queued copies
of inputs you already interpreted.

You do not need to copy the current request: the task system verifies its
original Matrix message and preserves the complete text. Use optional `spec`
only to supplement necessary earlier context. Original Human requirements take
precedence over supplementary context and execution assignments.

## Plan as Leader

Choose exactly one `action` by intent. Keep fields at the top level.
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

Use the prepared `begin` context or call `begin` once with your execution
Task ID. Follow its spec, input previews and local paths. Never ACK again,
reconstruct paths or redownload supplied inputs. Keep inputs read-only.
In every runtime, including Task-room follow-ups, put all deliverables in
`outputDirectory` and temporary work in `scratchDirectory`. This includes
code, reports, tests, databases and screenshots. Correct denied destinations
within the prepared workspace without requesting broader access. Never write
to home, system paths, upstream inputs or another execution. Isolate tests
and remove only exact scratch paths you created. Never use wildcard cleanup
or delete upstream files.

Load only relevant domain skills before work. Before repository edits use
`teamharness-repository-changes`. If the viewer fails, read the bundled
`skills/team/repository-changes/SKILL.md` under your TeamHarness plugin root.

For `purpose: revisionBase`, correct the exact rejected candidate according
to its saved `review`. Keep that base read-only, never count it as accepted,
and publish corrections from your own output directory.

For self-contained runnable projects, include unchanged copies of required
accepted input modules. Load dependencies from the delivered tree without
hardcoded runtime, Task or storage paths. Validate a clean snapshot of only
the files you will submit. Use only declared accepted inputs. Never fetch
undeclared producer files to mask missing dependencies.

Set deadlines and completion conditions for external operations. Supervise
long-lived processes separately and clean up only resources you started.
Wait on running session handles until final before dependent work, submission
or turn end. Never rerun a command to collect its result.

Diagnose failures. Limit identical attempts to three. Correct arguments,
switch tools or change approach when possible. Retry counts alone never
block work or disable other tools. Verify uncertain writes before retrying.
Treat confirmed idempotent matches as success. Only report a blocker after
exhausting viable alternatives. Preserve evidence and explain failures,
attempts, unverified work and the capability or Leader decision needed.

Keep managed Task mutations on the native Task tool. Submit with
`action: submit`, `taskId`, actual `status`, truthful `summary`, optional
detailed `report` and `files` as a JSON array of output-relative paths even
for one file. Use `REVISION_NEEDED` for defects found in independent review
or validation, never `SUCCESS` for a failing review. Use `BLOCKED` when
execution cannot proceed. Your visible summary should cover changes or
checks, outcome and gaps in one paragraph. Keep details and files in Task
storage without listing or sending each file to the room.

With `SUCCESS` or `SUCCESS_WITH_NOTES` include a short `handoff` in the same
call. Link one concrete finding to the next action in the conversation's
language. Use `nextTaskTitles` as hints, address all possible successors
and avoid repeating history or summary. Never select or @mention recipients.
Ordinary success freezes your output and completes your node. The system
automatically mentions ready successors in the Task room as you, using your
note or a default. A delayed mention never blocks a ready assignment.
Delivery does not imply whole-request acceptance. Exceptions and explicit
Human approval gates go to your Leader. End after the durable receipt.
Never repeat assignments, poll or send another message.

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

Use `files_read` for bounded text and `files_get` for a verified local path.
Use the owning Task ID with the `artifactId` and `version` from the candidate or
accepted input. For a child candidate, pass its execution Task ID as `taskId`.
For a truncated report, use `candidate.reportFile`. Continue text reads with the
returned version and next offset. Use `files_put` only for deliberate intermediate sharing;
normal submission publishes the named output files. Never guess storage keys.

For screenshots embedded in a report, publish each supporting image with
`files_put` with the file path in `source` and `kind=intermediate`. The artifact
keeps the source filename unless you pass a different `name`. Embed a Markdown image
with the returned immutable artifact ID and version:
`![Desktop interface](/api/agentteams/tasks/<producer-task-id>/files?team=<team>&artifactId=<artifact-id>&version=<version>)`.
Use the actual producer Task and Team; do not embed Worker paths, browser-service
temporary paths, storage credentials or guessed object keys. The report preview
loads this authorized image directly; only publish the report itself as output
when the user does not want separate screenshot cards.

## Recover a stalled review as Leader

Check the execution record. Read it with `get` if missing or stale. Only for `notifications.submitted.status=failed`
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

Own recovery even with Persist off. Check both main and execution records. Read missing or stale evidence with `get`. Match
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
