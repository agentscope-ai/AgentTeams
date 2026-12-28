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

When you receive Human input, interpret each supplied message in the conversation.
A complete work request asks you to perform work; a question, amendment, answer
or withdrawal can require no new Task. Determine that meaning before operating.

Decide from the current Human input first. If it asks for a deliverable, match it
to the roster and call `task create` when a Team can take it. Do this before
opening old Task records or starting the work yourself. A clear, complete
request for another run needs no clarification when the only apparent ambiguity
is that its body equals an earlier input.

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

When you call `plan`, pass `workbenches` beside `nodes` on the main Task.
Choose by the Human’s intended outputs. Use `["ppt"]` for a slide deck,
`["video"]` for video production, `["music"]` for songs, scoring or music edits, and `["development"]` for a software change
on any repository. Combine applicable values, for example `["ppt","video"]`
for slides and a video. Use `[]` when none applies. If you write a helper
script just to generate slides, choose only `ppt`. Keep the same selection
on retries. These labels only control the available views.

Classify the request before creating a Task. Your own package bootstrap, onboarding,
configuration and readiness checks are runtime administration: follow your installed
instructions and perform those checks directly with your available tools. Do not
delegate them to another Worker or create a business Task for them. Questions,
clarifications and withdrawals also do not automatically request a new Task.

In any non-Task conversation, answer questions and status checks directly.
When your registered Team Admin requests work or confirms a proposal such as
implementing an Issue, reuse its existing Task or call `create` before doing
the work. Use your registered Leader name, a title and the supplied Human
input reference. Include relevant earlier requirements in `spec` for a short
confirmation. The Controller verifies the original Human event.
Never replace Task registration with a chat assignment or Worker mentions.
If registration fails, report the failure without claiming work has started.
On a queued receipt, keep the main Task ID and end the intake turn. Plan and
dispatch only on the admitted handoff in the Task room. In a Task room,
continue the existing Task and do not create a separate main Task there.
Older Controllers may explicitly return an inline receipt; only that receipt permits planning in the current context. Do not invent a Task ID or plan an unregistered request.

Preserve the main task registered by its verified intake receipt. Call `plan` once with
`taskId` and the complete `nodes` array. Each node has a local `id`, registered
`assignedTo`, a node-specific `spec` and explicit `dependsOn` local IDs. Keep each spec to that node responsibility, required inputs, outputs and checks. The complete original request is attached automatically; do not copy it or other nodes into every spec. Use `[]` only for
independent work. If a node consumes another node's outputs or verifies its
result, include that upstream ID; mentioning the dependency in prose does not
delay dispatch or prepare inputs. Check every required edge before planning.
Preserve explicit requirements for independent work with distinct Worker identities.
When the requester asks for a synthesis or decision based on those results, make
the aggregation node depend on every required upstream result. Choose the
smallest plan that meets these requirements. Schedule every independent review
the requester explicitly needs, with final verification waiting for its result.
Add correction nodes when actual evidence or follow-up requirements call for
them. Amending the main Task appends steps. Never resubmit the existing plan to
remove or revise a step. Target the execution ID directly. For an obsolete,
unstarted planned step without an approval gate, use remove=true with a note.
Read back the current nodes, dependencies and statuses before reporting what
changed. Keep correction graph IDs fresh and local, with entry `dependsOn: []`,
then refer only to other replacement node IDs. Respect the original scope, any explicit
node count, and the acceptance criteria. Keep closely related implementation,
tests and documentation together when one Worker can meet those requirements.
Add a separate QA node where the requirements or verification benefit justify
an independent handoff. Choose execution assignees from the supplied Worker roster. Your own
Leader identity is unavailable for execution; keep ownership of planning and
acceptance. When the Task system reports a no-effect assignee rejection, correct
the assignment in your plan and submit it again. The task system creates the task room,
allocates execution IDs and dispatches ready steps. End your turn after planning.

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
For a requested development branch, verify your authorized repository and
source commit. Use a dedicated checkout directly inside your prepared output
directory. From the active execution, register it before edits and refresh
after tracked changes and each commit:
`agt task branch <execution-id> --repo <owner/name> --directory <checkout-name> --base <source-branch> --base-sha <full-sha>`.
Check the returned task, worker, branch and HEAD against your assignment. Stop
and report a mismatch. You share tracked change counts and a dirty flag by
default. Add `--include-diff <relative-file>` only for a reviewed, non-sensitive
change authorized for the team. Keep credentials and unreviewed content private.
For an editing session, start the same command with `--watch-for 15m` before
editing. Keep it running alongside your edits, monitor failures, stop it before
handoff and verify a final one-shot report. It refreshes changed observations
every five seconds. Only when the team explicitly permits **all subsequent
edits** to a specific baseline file, add `--watch-diff <relative-file>`.
Never convert one-time review permission into ongoing sharing.
This observation does not transfer commits. For handoff, use the approved Git
remote and have the receiver independently verify the exact reviewed SHA.
If you lack that access, report the block before QA or publication. Never
substitute a workspace archive, chat message or status file for a branch.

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
acceptance. Exceptions, explicit Human approval gates and legacy tasks still go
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

Handle a prepared `task_submitted` exception, explicit Human approval gate or
legacy review; ordinary successful planned nodes hand off automatically.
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
consumers. If an independent review failed, also provide `replacementNodes`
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

As the registered Team Leader, use `amend` for an unfinished execution in your
Team. Pass that execution node's Task ID in `taskId`, its full updated requirements
in `spec`, and the reason in `note`. Use `replacementSpec` only with `reject`.
The Task system persists the revision and delivers the supplement to the assigned
Worker, including its active run when supported. Do not send a duplicate @.
If required work is missing, use `amend` with the main Task ID, `spec`, `note`,
and `replacementNodes`. You can do this in a task-room follow-up or during final
acceptance, including after completion. Use `dependsOn` only for local IDs in this
correction and `dependsOn: []` on entries. On each main Task amendment node,
set `acceptedInputIds` to the completed execution Task IDs from this main Task
whose frozen outputs it needs. Use `acceptedInputIds: []` for no historical
inputs. Omission inherits all accepted outputs on entries and none elsewhere.
These read-only inputs create no scheduling edges. Rework invalidates their
consumers and makes them wait for the replacement. Do not use this field on
plan, reject or execution amendments. The task system preserves the original
request and completed work, then waits for the new results before final delivery.
Resume a withdrawn Task only when the Human instructs you to continue.

If the accepted output itself needs to be corrected, use `rework` in its Task
room or during prepared final acceptance. Give the completed execution's public
ID, the exact `submissionId`, the correction `spec`, and your `note`. The system
keeps the old evidence and reruns the selected step and its downstream work.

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

On `main_task_ready` or when asked to finish in the original Task room, verify
coverage from the node summaries. You can resume final acceptance there after
the notification turn ends. If a node still needs review, use `get` on its
execution ID and review that exact `submissionId` before closing. When
`nextOffset` is present, call `get` with the main `taskId` and that `offset`
until you have checked every page. A handoff records delivery only.
Use a node's execution `taskId` with `get` for its exact requirements and
submission. Read missing evidence with `files_read` using that `taskId` and
the report or artifact's `artifactId` and `version`. Do not reread unchanged
files or rerun checks.
Call `complete` with the main `taskId` and one concise acceptance report.
State the verdict, essential checks, open limitations and result link if available.
When accepted results contain files, explicitly set `artifacts`. Pass `[]`
for a report alone. If the Human requested files in chat, select only
the requested final accepted artifact IDs, checking versions for duplicate names.
Keep stage outputs, test scripts and logs in the task for inspection.
The task system returns your report and any selected files to the original
Human conversation using the first dispatch Agent identity. Write the report
as a reply to the requester. With one selected attachment, Matrix can show
that reply and the attachment in the same message.

After a valid durable plan, submit, accept/reject or complete receipt,
your framework records the fact and ends this phase without another model call.
Do not repeat that operation or checkpoint after submission. Pending projection
and delivery remain the task system's responsibility.
A create receipt confirms only its selected request was registered; continue
interpreting any other pending Human inputs before ending your turn.

Framework-generated receipts enter your context automatically. Queued notification
means pending delivery, not recipient acceptance. Do not send duplicate reports,
forge delivery facts, inspect private session files or wake another model to relay
results. Use legacy taskflow/projectflow only for a verified legacy plan that
explicitly requires those operations, never for a `task/v1` event.

Start admitted work directly. Do not send separate received, starting, submission-receipt or duplicate handoff messages. The Task system routes normal dependency transitions; communicate a concrete blocker, correction decision or business result when needed.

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
