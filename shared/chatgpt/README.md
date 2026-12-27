# ChatGPT sign-in for self-hosted Docker Workers

Use a matching Controller, Manager CLI and Dashboard. Build each subscription
image from its own trusted Linux Worker image with Python 3.11 and venv.
Run these commands at the Core repository root with the two base image
variables set to versioned QwenPaw and DeepSeek Harness references.

```sh
docker build -f shared/chatgpt/Dockerfile --build-arg WORKER_IMAGE="$QWENPAW_BASE" -t local/qwenpaw-chatgpt:v1 .
docker build -f shared/chatgpt/Dockerfile --build-arg WORKER_IMAGE="$DEEPSEEK_BASE" -t local/deepseek-harness-chatgpt:v1 .
```

Set these environment variables on the Docker Controller.

| Variable | Example image | Worker runtime |
| --- | --- | --- |
| AGENTTEAMS_QWENPAW_CHATGPT_IMAGE | local/qwenpaw-chatgpt:v1 | qwenpaw-chatgpt |
| AGENTTEAMS_DEEPSEEK_CHATGPT_IMAGE | local/deepseek-harness-chatgpt:v1 | deepseek-harness-chatgpt |

Use immutable image references. If an existing Worker was pinned to an older
image digest, update its image to the new configured reference before waking it.
Use the default private container PID namespace and the image entrypoint as
PID 1. Each Worker needs outbound HTTPS to auth.openai.com and api.openai.com.

1. Open the Dashboard at http://127.0.0.1 on the local port serving the app.
   The optional /dashboard base path is supported. For a remote self-hosted
   instance use a trusted local port forward. A remote origin or LAN IP alone
   cannot receive the loopback redirect.
2. Select the subscription runtime when creating the Worker. Skip gateway
   model bindings. In the Agent list or detail view open the pending grant.
   Alternatively ask the Manager in an administrator DM to create the Worker
   with the same runtime. Only the recipient may start sign-in from the card.
3. Open the OpenAI page, select the account and confirm the subscription grant.
   Keep the card open in the same browser until it reports success. The
   callback removes its query and passes the result to the waiting card.
   Exclude callback query strings from HTTP access logs. Never paste a callback
   or token into chat.
4. Check the account's model list and send a private message to the Worker.
   The process uses the Responses API through its own loopback adapter.
   OpenAI credentials live in a separate volume bound to the Worker UID.
   The Worker process has no read access to that volume.
5. Sign out before deleting a Worker. This pauses the runtime and revokes
   its refresh token. If revocation cannot be confirmed, keep the volume
   and retry sign-out. Cancel a pending sign-in to invalidate its state.

Codex uses its existing device flow. Google uses the official CLI. The
browser flow here requires the local Dashboard and does not enable a native
phone callback or a hosted service integration.
