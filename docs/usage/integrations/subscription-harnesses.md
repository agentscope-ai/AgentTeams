# Google AI and Qoder subscriptions on Docker

[中文](subscription-harnesses.zh-CN.md) · [Google sign-in and model selection](antigravity.md) · [Qoder validation and limitations](../../design/qoder-harness.md)

Choose the subscription and runtime when creating a Worker. Each member signs in separately and uses the quota of the account it signs in with. Signing in to several Workers with one account does not create additional quota. Neither runtime needs a Higress model connection. Other Workers can continue using the gateway.

| Subscription | Runtime | Roles | Sign-in |
|---|---|---|---|
| Google AI (`google-ai`) | `antigravity` | Manager, Leader, Worker | Sign in through the official CLI flow and paste the one-time code into the secure card |
| Qoder (`qoder`) | `qoder` | Leader, Worker | Open the official Qoder link and approve the device |

## Docker installation and upgrades

Once the v1.3.2 images are published, the matching installer selects both images at the Core version for new installations and upgrades. Custom images remain pinned. Use a Docker instance with Matrix end-to-end encryption disabled.

## Build before publication

Use a compatible Dashboard and Docker Controller with unencrypted Matrix rooms. Build from source for local testing before publication. Use matching source revisions from Core's [Harness workflow](../../../.github/workflows/publish-harnesses.yml). With the two Harness repositories checked out next to Core, run these commands from Core.

```sh
git submodule update --init deepseek-harness
make build-agentteams-controller LOCAL_CONTROLLER=agentteams/controller:local
docker build --build-context at=. -t agentteams/antigravity:local ../agentteams-harness-antigravity
docker build --build-context at=. --build-arg CONTROLLER_IMAGE=agentteams/controller:local -t agentteams/qoder:local ../agentteams-harness-qoder
```

On the matching Docker Controller set `AGENTTEAMS_ANTIGRAVITY_IMAGE=agentteams/antigravity:local` and `AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE=agentteams/qoder:local`. Set only the variable you need if using one Harness. The build commands do not update a running installation.

## Connect from a phone

1. Create a Worker in Dashboard or ask the Manager in a private chat. Choose the subscription runtime without entering an API key.
2. Wait for the Worker to start. Open its authorization card. For Google you can also open **Model Connections**. Complete the provider step from your phone. Keep codes out of chat and group rooms.
3. If a link expires, request a new one. After connection send a short message to check that the model is available.

Qoder uses its account default model. The old `qoder` gateway option is unavailable. Automatic tool approval does not enable shell execution for Qoder subscriptions. Assign build and test commands to a capable teammate. Business decisions can still require a human reply.

Use the commands above for new test Workers. Switching a Worker with a migrated workspace prompt requires a compatible versioned image. See [prompt migration requirements](../../design/agent-prompt-workspace.md).
