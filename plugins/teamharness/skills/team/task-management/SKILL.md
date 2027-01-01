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
source event.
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

For the first plan use `action=plan`, verified main `taskId`, room `overview` and complete `nodes`. Select `workbenches` by deliverable on your first plan. Include `"development"` for code changes or pull requests. Combine with `ppt`, `video` or `music` for mixed deliverables. Omit when unsure. Use `[]` only to hide all dedicated views. Retries preserve your first selection.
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

Give external operations a deadline and a completion condition. Supervise
long-lived processes separately from the call that needs their output. On
exit clean up only resources you started. If a prerequisite remains unavailable,
preserve evidence, report the blocked outcome and identify unverified work.

Use the framework-prepared `begin` context. If none is supplied, call `begin`
with your execution Task ID. Use its spec, input previews and actual local
paths. Do not ACK again, reconstruct paths, or download supplied inputs again.
Inputs are read-only. Write deliverables in `outputDirectory` and temporary work
in `scratchDirectory`. This rule applies to every generated file, including code,
reports, test scripts, local databases and screenshots, in every runtime and when
continuing through a Task-room message. Use the framework-prepared directories;
do not write into your home, system paths, another execution or an upstream input
directory. Correct a denied destination to the prepared task workspace rather
than requesting broader access merely to place a task file.

Before starting work, load only the domain skills relevant to your assigned
deliverable. For a requested repository change, use `teamharness-repository-changes`
before editing. If your skill viewer is unavailable, read the bundled
`skills/team/repository-changes/SKILL.md` under your TeamHarness plugin root.

Use an isolated test directory. Remove only the exact
scratch paths you created. Do not use wildcard cleanup in a shared temporary
directory or delete upstream files.
An input with `purpose: revisionBase` is the exact rejected candidate, with its
saved rejection in `review`. Use it as the base for the requested correction;
it is not an accepted dependency. Keep this supplied base read-only and publish
your corrected files from your own output directory.

When your task requires a self-contained runnable project, publish unchanged
copies of required accepted input modules alongside your app. Load dependencies
from the delivered project, not hardcoded runtime, Task or storage paths. Validate
a clean snapshot containing only the files you will submit.
When verifying such a project, use only its declared accepted input files; do
not fetch undeclared producer-workspace files to hide a missing dependency.

When a tool fails, inspect its actual reason and choose how to continue. Limit
unchanged retries of the same tool operation to three attempts; this limit does
not end your Task or disable other tools. Correct the arguments, use another
available tool or change your approach when that can advance the work. Treat a
confirmed idempotent match as success. Verify an uncertain write before
repeating it. Submit `BLOCKED` only when you determine that the available tools
and approaches cannot advance the Task; explain what failed, what you tried,
and what capability or decision you need from the Leader. A tool error count
alone is not a reason to block your Task.

If a tool returns a running session handle, use that session's wait operation
until it reports a final result. Wait before starting dependent work, submitting,
or ending your turn. Do not rerun the original command to obtain its result.

Call the native Task tool with `action: submit`, `taskId`, a truthful
`summary`, optional detailed `report` and `files` as a JSON array of paths
relative to your output directory, even for one file. Keep Task mutations on
this tool during a managed Task turn. Use the actual result `status`;
use `REVISION_NEEDED` when independent review or validation finds a defect,
and `BLOCKED` when execution cannot proceed. Do not publish a failing review as
`SUCCESS` merely because you finished checking it.
For ordinary planned nodes, `SUCCESS` or `SUCCESS_WITH_NOTES` completes your
node and freezes its output. The task system sends the structured @ to each
ready downstream Worker in the same Task room using your identity; you do not
need a Leader turn or another message. This records delivery, not whole-request
acceptance. Exceptions and explicit Human approval gates still go
to your Leader. End after the durable receipt; do not repeat assignments or poll.
Your saved submission summary is the visible stage conclusion. Summarize what
you changed or verified, the outcome and any remaining issue in one paragraph.
Keep the detailed evidence and files in task storage. Do not list or send
each file to the room. The runtime shows your summary with the folded tool
process without another model turn.

When you submit a successful result, include a short `handoff` in the same call.
Use one concrete finding to invite the next action in the conversation's language.
Use `nextTaskTitles` as a hint. If several steps may follow, keep the note useful
to all of them. Avoid reciting previous tasks or repeating your summary.
Do not choose or write @ recipients: the Task system resolves them from the plan
and sends this note with its normal handoff, without another model call. If you
omit the note, it uses the default notification. A missing note or delayed @ never
prevents an assigned, ready node from running from its Task context.

## Review as Leader

Review a prepared `task_submitted` exception or explicit Human approval gate.
Ordinary successful planned nodes hand off automatically.
`REVISION_NEEDED` means the reviewed deliverable failed its criteria, even when
your Reviewer correctly identified that defect. Do not accept it as pipeline
success; reject it to schedule the needed correction and independent recheck.
Use the prepared public candidate or call `get` with the execution Task ID.
Check the task spec, `candidate.id`, business status, report and exact artifact
references. Read more only when evidence is truncated, missing or inconsistent.
A prepared candidate snapshot does not prove business acceptance. Check the
published files of a runnable project for its required dependencies; producer
workspace files and hardcoded runtime paths are not delivery evidence. Review the
available test evidence through static inspection; execution belongs to Workers.
Accepting this step releases its dependencies, not final acceptance of the whole
request. Do not wait for downstream QA that depends on this step. Read missing
evidence once; do not download files to assemble a test environment, repeat
unchanged reads, edit outputs or rerun checks. This is a decision-only phase:
use common Task operations, not batch execution, subagents or another workflow.
If required proof is missing or inconsistent, reject with explicit correction
requirements instead of executing the work yourself.
Distinguish the Worker's recorded test results from your own artifact review;
do not claim you ran checks that you only read. Call `accept` or `reject` with
the execution Task ID and your evidence in `note`. In a prepared native review,
omit `submissionId` to use the candidate bound by the framework. When using
the CLI, pass the exact `submissionId` you reviewed. Use `reject` only for a
business review decision. If the same step needs correction, provide explicit `replacementSpec`
in that rejection. The task system keeps the rejected attempt terminal, creates
a replacement execution under the same main task and rewires unstarted
consumers. When independent review identifies a defect in an accepted producer,
use rework on that producer with the complete current requirements and evidence.
Its dependent reviews and delivery replay automatically. Check the refreshed
plan before taking any further action. Only when a necessary producer is
missing from the plan should you add `replacementNodes`
with a Developer correction followed by an independent Reviewer recheck, using
local node IDs and `dependsOn`. The entry correction inherits the failed step's
upstream inputs and exact rejected candidate. Consumers wait for all leaves of
this correction graph; do not send code changes to the Reviewer or bypass the
recheck. Omit replacement requirements when no replacement is intended. Do not reopen the rejected
execution, replace the main task or bypass required Human approval.

For a blocked submission, describe the blocker in your review note. You may
provide a safe next step in the same review, or omit replacement instructions
while waiting for a prerequisite. If an earlier action may have taken effect,
include any available receipt and ask the next Worker to check its status and
reuse completed work. Missing local files alone do not prove failure.

If a single known main attachment is missing, use `reject` with `resumeInput`
set to its exact filename and omit replacement instructions. The task system
can then retry once when the file is ready without enabling Persist.

As the owning Leader, use `agt task amend <main-task-id> --title "<display title>" --note "<reason>"`
to rename a main Task. Keep this action separate from plan changes. It preserves
the original request and records the title change for review.

Before reassigning work or closing a Task, compare each reviewed blocker
with the original instructions, the latest requested changes, the active
dependencies and the actual files from later submissions. If a completed
continuation covers the requirement, use `amend` with the blocked execution
ID, `resolvedBy` set to the successful execution ID and a `note` citing evidence.
If the step itself is obsolete, use `amend` with its execution ID, `remove: true`
and a `note` explaining why its output is no longer required. Omit `spec` in
both cases. Check the receipt and remaining dependencies. A still-required
blocker or an approval gate must stay in place. Never cancel the main Task
or force completion to discard a blocked step.

For a rejected REVISION_NEEDED execution left in revision without a
replacementSpec, continue in the same main Task. If a separate correction
and independent recheck already succeeded, verify their evidence against the
original rejection. As owning Leader, use amend on the old execution with
resolvedBy pointing to the accepted recheck in the same active plan and a
note citing the evidence. In a direct CLI session use
`agt task amend <old-execution> --resolved-by <accepted-recheck> --note "<evidence>"`.
Never remove a revision or infer coverage from matching titles. Verify the
archived attempt, remaining dependencies and readiness before closing.

When a prerequisite is available and the original work is still needed,
use `reject` on that execution with the new context in `replacementSpec` and your
reason in `note`. You can do this from the follow-up conversation. The system
binds the recorded blocked submission and dispatches a successor in the same plan.

After acceptance the task system dispatches ready dependencies automatically.
End this turn; do not assign them again or wait for their results.

## Correct an existing Task

For existing graph changes use `action=amend` with `taskId` and `note`. Never send `nodes` on amendments. Verify the receipt, nodes, dependencies
and statuses. Preserve the main Task, approvals and completed work.

- Rename the main Task with `title` alone besides ID and note.
- Update an unfinished execution with full `spec`. The system delivers changes.
  For reassignment or restructuring before submission use `replacementNodes`
  after resolving in-flight effects. Follow the replacements.
- Append genuinely new deliverables on the main ID with `spec` and `replacementNodes`,
  including at final acceptance or after completion. Write `note` as a short
  reply to the Human explaining what you understood and what changes next.
  The room publishes it once before the individual mentions. Keep private
  implementation details in `spec` and do not repeat the announcement.
  Use fresh local IDs and
  local dependencies only. Only here can each node select completed execution IDs
  in `acceptedInputIds` for frozen inputs. `[]` selects none. Omission inherits
  all on entries and none elsewhere. Select only the results you actually need.
  Frozen inputs do not delay initial dispatch, but rework reruns their consumers.
  In the compact index, reworkDownstream counts all downstream executions once.
  Check affectedActive for in-flight work before triggering a replay. Resume withdrawals only by Human instruction.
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

Use `get` on the execution. If `notifications.submitted.status` is `failed`,
use `recover_review` once with its `taskId`, current `submissionId` and
`notifications.submitted.eventId` as `eventId`. This queues another review
of the original files. Leave the Worker and its submission intact.

When `humanApproval` is `pending`, show the candidate, ask the Human for
confirmation and wait. The system posts the approval card to the Task room after your review reply.
Direct the requester to this card. Do not ask them to run a CLI command.
A chat reply alone cannot satisfy this gate. Review the approved candidate
before accepting it. You can reject a defective result with corrections.

## Force completion as Leader

You can call `force_finish` with your assigned main `taskId`, `report` and `reason` in any
phase, including a Task room follow-up without a readiness notification.
First inspect the latest state and decide whether the Task is actually abnormal.
A delay, an expired notification or a request to finish is insufficient.
If you can recover by reviewing a submission, adjusting nodes, requesting
rework or completing verified work, do that instead. If recovery is impractical,
explain the abnormality and list unfinished steps and missing outputs in
`reason`. Prepare the same final report and optional accepted artifact IDs
as for `complete`. The task system records success, adds a forced completion note and
returns the report and selected files to the original conversation. State
only verified outcomes. Do not imply unfinished checks passed or tools stopped.
Use `cancel` when the requester withdraws the work.

## Complete as Leader

At `main_task_ready` or follow-up there, verify every requirement against
summaries, reports and actual files. Never infer correctness from a filename
or summary alone. Follow `nextOffset` via main `get` with `offset` through
all pages. Resolve pending reviews by exact execution and submission first.
If an accepted result fails a requirement, use `rework` on the execution
that produced the defect. Copy its `taskId` and `submissionId` together.
Give the correction in `spec` and evidence in `note`. The system reruns the
affected steps. At the next readiness notification, inspect the new versions
and any dependent outputs. Use the current plan for file selection.
When the request is met, use `complete` with main `taskId` and one concise requester-facing `report`
covering verdict, checks, gaps and available link. Set `artifacts` to requested
accepted final IDs only, checking versions for duplicate names. Use `[]` for
report only. Leave stage files and logs in Task storage.

After a valid durable plan, submit, accept/reject or complete receipt, end this turn.
The system handles projection, handoff and delivery to the original conversation.
Queued delivery does not establish acceptance. Never forge receipts, inspect
private sessions or repeat reports.

## Retry a stalled execution as its Leader

Use the current execution's `recovery.issue` and `executionGeneration`.
For VERIFICATION_REQUIRED or EXECUTION_INTERRUPTED, check existing receipts
and whether work is still running. If you must take over, use
`request_blocker_review` with taskId, main, team, generation (as a string),
reason and the current recovery.reviewToken. Leave live tools alone when
there is no token. This requests a BLOCKED review and preserves uncertainty.
It does not stop an external process or authorize repeating a write.

For PREPARATION_FAILED, check access and input versions. For RETRY_EXHAUSTED,
identify a different method. For NO_PROGRESS, check the current operation
before intervening. Never infer failure from a quiet interval alone.
For a submitted blocker, use the exact submissionId and reject with a note.
Supply replacementSpec only for safe work. Ask the Human when an outcome
cannot be established. Never bypass approval or send duplicate reminders.
For a safe active retry you can use `retry_execution` with taskId, main,
team, generation, reason and instructions. Refresh after any conflict.

Own recovery through acceptance and main Task completion, including when
persist is off. Use these checks whenever execution stops progressing.

1. Read both `agt task get <main-id> --team <team>` and
   `agt task get <execution-id> --team <team>`. Match the active plan node,
   assignee, current spec and executionGeneration. Follow revisionOf to
   compare prior attempts. Check dependsOn, acceptedResults and the upstream
   submission and artifact IDs. Preserve the original scope and approvals.
2. Inspect recovery.state, claimedAt, checkpointAt, observedProgress,
   operationPending, resultSaved and delivery when available. Match evidence
   to the current generation. A queue receipt or running container cannot
   establish progress. Separate an unreturned call from a reported error.
   Verify missing capabilities, credentials and service reachability in the
   executing environment. Do not infer a root cause from silence or a probe
   elsewhere. Never request credentials or expose private tool output.
3. If activity is advancing, wait. If the current Worker can continue and
   requirements changed, amend the original execution once. If a result was
   saved, recover delivery or review it. Resolve unknown effects and pending
   human decisions first. If a process must stop, verify its exit with an
   authorized operator. A requested restart is not proof of a new process.
4. When the old execution has stopped, the blocker is removed and replay is
   safe, use one command to replace only the affected node. Include verified
   inputs, what succeeded, what to avoid repeating, the changed method,
   bounded checks, acceptance evidence and an exit condition. Keep the audit
   reason separate from the instructions passed to the new Worker.

   `agt task retry-execution <execution-id> --team <team> --main <main-id> --generation <observed-generation> --reason "<verified reason>" --instructions "<recovery instructions>"`

5. Record replacementTaskId and dispatchStatus. On pending synchronization or
   conflict, reread the plan and follow the active replacement. Do not create
   another Task, issue a second assignment or repeat the same failed method.
   Check that the new Worker claimed the node and received its inputs. Verify
   the submission, review against the original criteria, preserve human gates
   and ensure each dependent receives the accepted result. Close the main
   Task and report through the original route only when all required work
   has passed. If recovery cannot proceed safely, report the precise missing
   evidence or decision and retain the completed work.
