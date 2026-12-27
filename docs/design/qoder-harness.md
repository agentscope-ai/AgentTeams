# Experimental Qoder Harness registration

The native adapter lives in [agentteams-group/agentteams-harness-qoder](https://github.com/agentteams-group/agentteams-harness-qoder). The candidate targets Leader and Worker roles through the Qoder Agent SDK. Manager support is not implemented.

Use `runtime: qoder-subscription` for Docker Workers and Leaders. The CLI registers the process as `qoder`. That name only identifies the running Harness for Matrix state, checkpoints and recovery. The Controller rejects it as a deployment target, including with an explicit image. Existing gateway configurations require a deliberate switch to subscription mode and individual login.

Build the adapter against this Core candidate and an `agt`/role-assets image from the same source. The independent repository supplies its Dockerfile, build entrypoint, native tests and opt-in real SDK probes. Pin the actual Core/Harness commits and built image digest before deploying. The local installer and default shared release matrix are not changed by this experimental registration.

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
