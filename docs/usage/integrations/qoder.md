# Qoder account subscriptions on Docker

This candidate supports a Worker signing in through the bundled Qoder CLI.
Every Worker has a separate local login. Workers using the same account
consume its shared quota. Model requests use the account default directly.
Select `qoder-subscription` for model access. The former `qoder` gateway
option has been removed. The CLI still reports `qoder` as its process
identity. If a Worker uses the legacy configuration, select the subscription
runtime and sign in for that Worker. A gateway API key cannot authorize it.
Other runtimes keep their existing gateway connections.

## Local deployment

Build the Controller, CLI, Dashboard and [Qoder Harness](https://github.com/agentteams-group/agentteams-harness-qoder)
from matching revisions. From the Harness checkout, run
`make build AT_CONTEXT=/absolute/path/to/AgentTeams CONTROLLER_IMAGE=your-controller:local IMAGE=agentteams/agentteams-harness-qoder:local`.
Set `AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE=agentteams/agentteams-harness-qoder:local`
on the Docker Controller and restart it. Use a trusted image pinned by digest
for a shared deployment. This path requires an unencrypted Matrix room.

1. In Dashboard choose Qoder account subscription when creating a Worker.
   Alternatively, ask Manager in a private conversation to create a
   `qoder-subscription` Worker. No gateway model or API key is necessary.
2. Wait for the Worker to start. Open its authorization card in Dashboard
   or the Manager conversation. On a phone, open the official qoder.com link
   directly. Confirm the intended account and return to the card.
3. If the link expires, request another link on that card. Only the latest
   attempt is valid. Keep links private. Never paste account tokens into chat.
4. Check the connected status and send a test task. Signing out stops
   the member process and removes the local CLI profile for that Worker.
   Other devices and the account subscription are unaffected.

The Controller associates the private Docker volume with the Worker UID.
Recreating a container for that UID can reuse the login. A new Worker
with the same name must authorize separately. Subscription file access
is scoped to the workspace and prepared task paths. Shell tools are disabled.
Assign command execution to a suitable teammate. Manager runtime, Kubernetes,
Matrix E2EE and public release certification remain outside this candidate.

## Native tool approvals

Choose **Automatically approve** in the Worker editor to set
`spec.approvalMode: allow`. Restart the Worker and check the projected
`desired.approvalMode`. The adapter evaluates this setting in the SDK
permission callback. An assigned MCP server's explicit policy takes
precedence. With no setting, the original task-directory rules apply.
An explicit `ask` requests approval when the SDK calls the host for a
tool decision. Neither option answers business questions, grants shell
access to account Workers, or expands permitted file paths.
