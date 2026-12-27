# Experimental Qoder Harness registration

The native adapter lives in [agentteams-group/agentteams-harness-qoder](https://github.com/agentteams-group/agentteams-harness-qoder). The candidate targets Leader and Worker roles through the Qoder Agent SDK. Manager support is not implemented.

Core recognizes `runtime: qoder`, projects the standard member configuration, routes public Task notifications, and retains the existing execution and Matrix recovery contracts. For gateway mode, Docker, Kubernetes and Sandbox creation require an explicit `spec.image`; there is no fallback to another Harness's image or an unpublished default tag. Qoder reads projected model configuration at turn boundaries instead of using the QwenPaw console hot-apply endpoints.

Build the adapter against this Core candidate and an `agt`/role-assets image from the same source. The independent repository supplies its Dockerfile, build entrypoint, native tests and opt-in real SDK probes. Pin the actual Core/Harness commits and built image digest before deploying. The local installer and default shared release matrix are not changed by this experimental registration.

Both modes require unencrypted Matrix rooms.

## Qoder account subscription on Docker

Set `AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE` on the Controller to the Qoder Worker image built with the matching shared libraries. Choose `qoder-subscription` in Dashboard or request a Qoder subscription Worker in a private Manager chat. You do not need a gateway model connection for this Worker. Start the Worker, follow the authorization card to qoder.com on your phone and confirm. If the link expires, request another on the card. Only the latest pending attempt is valid.

The official CLI stores its profile in a private volume scoped to the Worker UID. Each Worker signs in separately and uses the account default model (`auto`) directly. Signing out stops the Worker and removes its local profile. Other devices and account billing are unaffected. Keep the profile volume when replacing the container. Never copy the profile into the image or a shared Task workspace.

Shell execution is disabled in subscription mode even when tool approvals are automatic. Assign builds, test commands and other shell-dependent work to a teammate with that capability. File tools can access the workspace and prepared Task paths. A switch to a gateway runtime requires an available gateway model.

## Gateway mode

For `qoder` the model route is Qoder → Higress → the configured upstream model using the standard OpenAI Chat Completions protocol. It automatically maps the projected gateway URL, model and consumer key into the pinned CLI's native direct-provider settings. Model-policy callbacks return the direct model identifier for every purpose. No catalog provider selection, manual BYOK configuration, inline server-side custom-model payload or Qoder-service fallback is used. Ordinary Model Studio Qwen models and their credentials remain behind Higress.

Qoder authentication and model-gateway authentication are separate. The pinned SDK still performs Qoder account and custom-endpoint permission checks. The tested account did not expose the selected direct model as enabled, and the latest real SDK probe failed before any request reached the localhost gateway fixture. The runtime rejects that unavailable model before submitting input. This registration does not establish successful Higress inference; see the adapter's acceptance record for exact probes and the remaining SDK/account compatibility gate.

Registration, native SDK tests and image smoke are not admission certification. Run the [Harness integration and acceptance guide](harness-integration-guide.md) against the same frozen candidate before claiming supported role combinations, full Task collaboration, restart recovery or bidirectional switching. Keep failed gateway probes and other incomplete evidence in the adapter's acceptance record.

## In-progress text files

The Qoder subscription Worker can save an in-progress text snapshot with a native tool checkpoint. Both participating images must carry the shared recovery library. A compatible receiving runtime verifies the Task scope and SHA-256 before restoring files into its own output directory. A different local file with the same name stops recovery. Snapshots stay in Task checkpoint storage and do not select attachments for delivery.

This covers at most 64 top-level, single-link UTF-8 files with md, txt, csv, tsv, html or rst extensions and a combined JSON size up to 512 KiB. The snapshot excludes hidden entries, symlinks, scratch space, native sessions and account directories. Nested projects, binary deliverables and larger sets still need an explicit durable handoff. A new snapshot series starts in Qoder subscription mode. Other runtimes continue that series when a snapshot is present. Validate both directions with the actual image pair before declaring support.
