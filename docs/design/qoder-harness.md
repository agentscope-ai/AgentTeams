# Qoder subscription Harness

The native adapter lives in [agentteams-group/agentteams-harness-qoder](https://github.com/agentteams-group/agentteams-harness-qoder). The adapter supports Leader and Worker roles through the Qoder Agent SDK. Manager support is not implemented.

Use `runtime: qoder-subscription` for Docker Workers and Leaders. The CLI registers the process as `qoder`. That name only identifies the running Harness for Matrix state, checkpoints and recovery. The Controller rejects it as a deployment target, including with an explicit image. Existing gateway configurations require a deliberate switch to subscription mode and individual login.

Build the adapter against this Core candidate and an `agt`/role-assets image from the same source. The independent repository supplies its Dockerfile, build entrypoint, native tests and opt-in real SDK probes. Pin the actual Core/Harness commits and built image digest before deploying. Starting with v1.3.2 the shared release matrix includes Qoder and Google Antigravity on both native architectures. See the [Docker setup guide](../usage/integrations/subscription-harnesses.md).

Use unencrypted Matrix rooms for Qoder subscription Workers and Leaders.

## Qoder account subscription on Docker

Set `AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE` on the Controller to the Qoder Worker image built with the matching shared libraries. Choose `qoder-subscription` in Dashboard or request a Qoder subscription Worker in a private Manager chat. You do not need a gateway model connection for this Worker. Start the Worker, follow the authorization card to qoder.com on your phone and confirm. If the link expires, request another on the card. Only the latest pending attempt is valid.

The official CLI stores its profile in a private volume scoped to the Worker UID. Each Worker signs in separately and uses the account default model (`auto`) directly. Signing out stops the Worker and removes its local profile. Other devices and account billing are unaffected. Keep the profile volume when replacing the container. Never copy the profile into the image or a shared Task workspace.

Shell execution is disabled in subscription mode even when tool approvals are automatic. Assign builds, test commands and other shell-dependent work to a teammate with that capability. File tools can access the workspace and prepared Task paths. A switch to a gateway runtime requires an available gateway model.

Qoder model calls use the official account directly. A configured MCP tool can still use the AgentTeams gateway. Its credential does not select a model or authorize Qoder inference. Other Harnesses keep their own model routes.

Registration, native SDK tests and image smoke are not admission certification. Run the [Harness integration and acceptance guide](harness-integration-guide.md) against the same frozen candidate before claiming supported role combinations, full Task collaboration, restart recovery or bidirectional switching. Keep failed gateway probes and other incomplete evidence in the adapter's acceptance record.

## In-progress text files

The Qoder subscription Worker can save an in-progress text snapshot with a native tool checkpoint. Both participating images must carry the shared recovery library. A compatible receiving runtime verifies the Task scope and SHA-256 before restoring files into its own output directory. A different local file with the same name stops recovery. Snapshots stay in Task checkpoint storage and do not select attachments for delivery.

This covers at most 64 top-level, single-link UTF-8 files with md, txt, csv, tsv, html or rst extensions and a combined JSON size up to 512 KiB. The snapshot excludes hidden entries, symlinks, scratch space, native sessions and account directories. Nested projects, binary deliverables and larger sets still need an explicit durable handoff. A new snapshot series starts in Qoder subscription mode. Other runtimes continue that series when a snapshot is present. Validate both directions with the actual image pair before declaring support.

## Local acceptance record · 2026-12-27

The Docker ARM64 candidate used Qoder Harness `9e3c874` with the shared recovery changes through Core `decb6eb8a`. Its local Worker image ID was `sha256:1dd770eee448c03654b1ff28478f61fbf56591d6150e79308ff26b701fc8a408`. This was a local overlay build. The Manager used Codex via the gateway. The Qoder Leader and two Workers had independent subscription profiles, model `auto` and approval mode `allow`. Docker imposed no per-member CPU or memory limit.

| Case | Verified outcome |
| --- | --- |
| Independent category summaries | 10/10. Median 50.5 s, P95 72.4 s |
| Dependent ledger, settlement and unmatched refunds | 10/10. Median 78.4 s, P95 84.5 s |
| Codex Leader with Qoder execution | Simple 50.7 s. Complex 146.6 s with independent review. An earlier 87.7 s single-node delivery had correct amounts but did not demonstrate handoff |
| Qoder Leader with Codex execution | Simple 53.0 s. Complex 139.8 s with independent review |
| In-progress Worker recovery | Restart 185.3 s, forced interruption with container restart 145.1 s, Qoder → Codex → Qoder 197.0 s. Each delivered five linked Markdown files in the original private room |
| Conversation isolation | A team-room reply arrived in 7.2 s while a private question remained open. Stopping the question targeted the original run. Distinct identical messages produced separate replies and resending a transaction produced one event |

The 20 primary cases used independent Manager messages, autonomous planning, accepted nodes, trace checks and downloaded files verified by digest and by an independent CSV calculation. Timing covers source to final delivery. The test Collector gained the example native identity and type transforms after case 16. Earlier mixed recovery traces lack complete Codex visibility. The mixed runs used local Codex bridge patches, including a Leader delivery check. A previous round trip delivered only a report and failed acceptance.

The four website template runs used earlier builds. PPT and video exceeded 900 seconds. The video rerun reused existing generated material. Additional live workbench, failure injection and release-platform checks remain open. Keep publication disabled until admission is complete.

## Subscription-only follow-up

The local ARM64 overlay using adapter `5e679d3` passed 91 tests and rejected the former gateway configuration before login. A signed-in Leader held a private question open during a scheduled reminder. The Controller recorded a skip receipt, then a targeted stop reached the stopped state in the original conversation. The original three-hour schedule was restored. The 20 primary cases above predate this overlay.

## Subscription-only activity reporting candidate

The local ARM64 overlay used Core `e76b80462`, adapter `5e679d3` and Dashboard `caa2ce03`. The Worker image was `sha256:65099899130d080bfe7b64fb502809b858cbe7f811f55bb2b166673252706fb2`. These runs used the existing test Controller and a Codex Manager. Publication configuration and test fixture changes after this run do not alter the tested Worker image.

A Qoder Leader and two Qoder Workers with separate account volumes, automatic approval and the account default model completed 20 consecutive independent requests in the original Manager conversation. The checks linked request events to tasks, assignments, accepted submissions, delivery notifications, traces and downloaded artifacts. An independent calculation verified all 40 CSV outputs. There were 31 execution nodes and no timeouts. Token counts are unknown.

| Workload | Complete | Median | P95 | Above target |
|---|---:|---:|---:|---:|
| Category summary | 10/10 | 47.73 s | 54.98 s | 0 over 300 s |
| Dependent ledger and settlement | 10/10 | 85.15 s | 95.625 s | 0 over 900 s |

Recovery of a five-file task took 160.728 s after a normal restart and 140.085 s after forced interruption. A private message returned in 5.705 s while the task remained active. The same Worker also completed a Qoder to Codex to Qoder round trip in 184.951 s. The first and second checkpoints contained one and two files respectively. The verifier compared the bytes of all five incremental versions after restoration since recreated files get new modification times. Codex encountered an unpublished file and an unsupported read argument before continuing from the workspace.

Four website templates with one Qoder member each completed without manual intervention on their final attempts. PPT took 319 s after an earlier failed creation and a Codex Leader fix. Video took 409 s using existing media. Development took 386 s with code execution assigned to Codex and passed 18 tests through both entry points plus 101 independent inputs. Debate took 422 s. Three opposition speeches exceeded the requested limit and the moderator incorrectly reported compliance.

Web and macOS file activity parsers replayed the actual recovery events. Both accounted for all five files. A command-created file appeared through the submission receipt only. This does not establish live graphical workbench parity. Device login replacement, stale and current cancellation, and expiry after 304 s were verified in a separate disposable Worker.

### Mixed roles and delivery receipts

With a Codex Leader the simple and independently reviewed complex runs took 64.939 s and 111.884 s. With a Qoder Leader and Codex members they took 54.705 s and 153.722 s. All four delivered the expected CSV files and passed independent checks. Both switched members returned to their original account volumes and reported model readiness.

On the last run, the live Controller kept showing a queued review notification. The room had received it and the Leader had started work. The retry was archived as ignored after completion. The corrected resource view was tested against the original stored main task, three nodes and two delivery records. It returned the original receipt IDs as delivered. This was a read-side replay. The full mixed batch has not been repeated on that Controller change or the later Codex member renewal merge.

### Follow-up trials

A revised website debate template (local commit `9ade906`) completed a six-turn trial in 216 seconds. The first affirmative submission succeeded with notes. All six speeches fit the 100-character limit and the moderator reported both scores and a rationale. The template update command returned a nonzero status. We verified the installed files and restarted the three idle participants before starting the trial. The revised instructions do not guarantee compliance on every run.

Two more development tasks completed in 92.3 and 75 seconds. The first passed ten tests. Both conversion modules in the second passed their own assertions and five additional inputs each. The Dashboard component and a standalone macOS editor view consumed live file activity. After completion, selecting each member in the Dashboard component showed the correct source for identically named drafts. Neither member reported a Git branch. Full application navigation and switching between named Git branches remain unverified.

### Mixed runtime follow-up and workspace prompt migration

On a local ARM64 stack, the updated Controller read all three notifications of the earlier completed task as delivered with the original receipt IDs. A new mixed settlement task with a Qoder Leader and two updated Codex members completed in 250.163 seconds. All three nodes, the CSV oracle, trace relationships and delivery states passed. One rejected file argument and one failed calculation were corrected without human intervention.

The team reconciler now observes changes to the prompt source annotation even if the Worker generation stays the same. On the second member the image update completed in 16 seconds. After switching both members back to Qoder, each fetched its committed workspace prompt and retained its own login. Parallel file delivery completed in 67 seconds. The review notification was initially queued and subsequently confirmed delivered with the same ID. All four writes matched their running and terminal events. Two same-name drafts remained separate and both final files passed independent checks.

Both tests used local image layers. The return test opted into local development image validation on the isolated Docker Controller. When replacing a Worker that already uses a Controller-managed prompt, use an image carrying the workspace prompt capability and a valid [Harness version](agent-prompt-workspace.md). A plain local build without version metadata is intended for fresh Workers.
