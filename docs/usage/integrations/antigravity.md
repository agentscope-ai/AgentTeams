# Google Antigravity on Docker (experimental)

Use the official Antigravity CLI with an eligible Google account. The runtime
uses the account's default model and quota. There is no model API key, gateway
model mapping or automatic fallback. Each member has an independent sign-in.

## Deployment

1. Build the [Antigravity Harness](https://github.com/agentteams-group/agentteams-harness-antigravity)
   against the same Core revision. Configure `AGENTTEAMS_ANTIGRAVITY_IMAGE`
   on the Docker Controller to point to the trusted image. Pin a digest for
   deployment. Use a Dashboard revision that supports native sign-in.
   For first installation, use the [Docker installer settings](https://github.com/agentteams-group/agentteams-group.github.io/blob/1d48ada/docs/antigravity-docker.md)
   with the matching embedded and Dashboard images. Set
   `AGENTTEAMS_MANAGER_RUNTIME=antigravity` and disable Matrix E2EE.
2. Create a Manager or Worker with runtime `antigravity` and omit model fields.
   For example, run `agt create worker --name reviewer --runtime antigravity`.
   You can assign an existing Worker as Leader when creating a team.
3. As an administrator, open **Model Connections** and select the member under
   **Google Antigravity**. Request the Google link, complete sign-in and enter
   the one-time code only in the secure card. The Dashboard can start this
   flow before a Manager is signed in. For an existing Manager you may also
   request a card in its private chat. No public callback port is required.
4. If Google asks for additional verification, use the link on the submitting
   card and complete the check on Google's site. Return to Model Connections
   and request a new sign-in. Do not forward the challenge or post codes in
   chat. The verification link is not available from the chat receipt.
5. Check the account status, then send a short message. Sign-in status alone
   does not establish model availability. For location errors, check the
   [official FAQ](https://antigravity.google/docs/faq/) and your signed-in
   [Terms country version](https://policies.google.com/terms).

If the CLI reports expired authentication or exhausted quota, the runtime
pauses further calls, including after a restart. Wait for quota to reset
if needed, then reconnect the member in Model Connections.

## Isolation and lifecycle

The Controller binds a ten-minute card to a Matrix administrator, member UID
and generation. Docker exec delivers the decrypted single-use code via stdin.
The trusted Docker host and Controller have administrative access. Never
share the Docker socket, private volume or a host directory containing it
with a member. The model's tool identity cannot traverse the CLI home.

Submitting a replacement code or requesting sign-out pauses the member
before the CLI changes accounts. If the CLI fails, the pause survives a
restart. A paused status does not confirm removal of credentials. Retry
sign-out before retiring the member, or complete sign-in to resume work.

Switching a Worker to Antigravity clears its gateway model selections.
If the member has no existing login for this runtime, authorize it in
Model Connections. A Leader uses the same authorization as its Worker
resource. Changing the role never copies credentials to a different UID.

Container replacement on the same host reuses the UID-scoped volume.
A new member with the same name gets a fresh volume. Sign out before deleting
a member and handle detached volumes according to your retention policy.
Authorization files must never be copied between Harnesses. Other providers
require their own compatible login implementation.

The integration is under development. The installer, interactive approvals,
file delivery, live collaboration and account lifecycle need end-to-end
verification. Do not select this runtime on Kubernetes or sandbox backends.
