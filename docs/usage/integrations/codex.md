# Codex Harness members

## ChatGPT account subscription (development)

Docker and Kubernetes use the same Codex Harness image for both login modes.
Set `runtime: codex` and `subscription: chatgpt` to sign in with ChatGPT.
Leave `subscription` unset to use the Responses gateway. Do not supply a gateway model,
provider, API key or personal login file for the account path.

1. Choose ChatGPT subscription when creating a Worker. No model connection
   is required. Once the login service starts, select the pending authorization
   on the Worker card. In a private Manager conversation, ask to create a
   ChatGPT Worker and open the card returned in that same conversation.
   Model connections also lists existing members for status checks and logout.
2. Enable device login in ChatGPT security settings or workspace permissions.
   Open the [OpenAI device page](https://auth.openai.com/codex/device) from the
   private card and enter the displayed code there. Check status in Dashboard.
   Never paste the code in chat. A private Manager request can issue the same card.
3. Leave both settings empty for Codex defaults. You can choose a model and
   reasoning effort during creation or editing. Before login these are suggestions
   from CLI 0.180.0. Check the signed-in member's catalog for actual availability.
   Selecting another subscription clears the previous connection's settings.
4. Sign out before removing the member or switching accounts. Replacing a
   container preserves its UID-scoped account volume. A new resource with the
   same name cannot reuse it. Finish active turns before switching or signing out.

The device flow requires [Codex authentication](https://developers.openai.com/codex/auth/).
The CLI owns login and refresh in a private volume. No generic API endpoint
is provided. Signed-out members cannot fall back to gateway inference.

### Kubernetes subscriptions

Account login is off by default. Upgrade the controller and **both** Worker and
Manager CRDs before opting in. Use a trusted Codex release with the login helper.
Helm uses the usual `worker.defaultImage.codex` settings for both roles. Set the following Helm values for a new Codex Manager.
Omit the `manager` block for Worker-only use. Existing Managers are never
overwritten by chart initialization. Use the member settings to switch an
existing Manager after checking active work.

```yaml
controller:
  env:
    AGENTTEAMS_K8S_ACCOUNT_STORAGE_CLASS: "private-encrypted-rwo"
    AGENTTEAMS_K8S_ACCOUNT_SIZE: "1Gi"
manager:
  runtime: codex
  subscription: chatgpt
```

For a Worker, set `spec.runtime` and `spec.subscription` together with
`spec.model: ""`. Leave the image unset to select the operator's image.
Sign in separately through the private card for each member.

Switching a Codex Manager or Worker between the gateway and ChatGPT starts a
fresh native thread on the next ordinary room message. Matrix history and
task checkpoints remain available. Changing models within the same connection
keeps an eligible room thread. If a previous action was interrupted, check its
result before submitting it again.

| Runtime | Subscription | Roles | Controller image variable |
| --- | --- | --- | --- |
| codex | chatgpt | Manager, Worker | AGENTTEAMS_CODEX_WORKER_IMAGE |
| antigravity | google-ai | Manager, Worker | AGENTTEAMS_ANTIGRAVITY_IMAGE |
| qwenpaw | chatgpt | Worker | AGENTTEAMS_QWENPAW_CHATGPT_IMAGE |
| deepseek-harness | chatgpt | Worker | AGENTTEAMS_DEEPSEEK_CHATGPT_IMAGE |
| qoder | qoder | Worker | AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE |

QwenPaw and DeepSeek Harness use the existing [browser login wrappers](../../../shared/chatgpt/README.md) from Docker.
Browser callback profiles
(QwenPaw and DeepSeek Harness) require a local Dashboard port, for example
through a loopback-only port forward. Follow the Qoder device link or the
Antigravity private card for those services. A generic gateway image without
the account supervisor and CLI helper cannot perform login.

Each member UID and profile owns a separate ReadWriteOnce PVC. Pod replacement
preserves it. A new member with the same name gets a different claim.
The default request is 1 GiB. Use the minimum supported by your storage class
if larger. Provisioners may round up and bill one disk per claim. The earlier
`AGENTTEAMS_K8S_CODEX_ACCOUNT_STORAGE_CLASS` and `AGENTTEAMS_K8S_CODEX_ACCOUNT_SIZE`
remain fallback settings. Existing claims are never resized by this change.
Use encrypted storage with a Delete reclaim policy. Log out before switching
profiles or deleting the member. Kubernetes garbage collection handles claims
after member deletion. Retained disks and backups may still contain secrets.

Keep the account supervisor entrypoint and projected token. HTTP, TCP and
gRPC probes, unprivileged sidecars and init containers are supported. Do not
share the account or token volume, host namespaces, host paths or processes.
Exec probes and lifecycle hooks on the account container are blocked.
Admission webhooks must preserve these restrictions. Restrict Pod creation,
exec and volume administration to trusted operators. The controller needs
PVC get/create and pods/exec create permissions.

To test without real credentials, run these commands from `agentteams-controller`.
They use a fixture CLI and a deterministic task. The second command creates
and removes its own local kind cluster and requires kind and kubectl.

```sh
internal/backend/testdata/account/run.sh docker
internal/backend/testdata/account/run.sh kind
```

### Account settings

In a private administrator conversation, ask the Manager to list models and
thinking levels for a named member, choose GPT-6.3 Astra if available, or reset
one or both choices to the account defaults. The equivalent commands for an
authorized Manager are

```sh
agt gateway native-models chatgpt-worker dev
agt update worker --name dev --native-model=gpt-6.3-astra --native-effort=high
agt update worker --name dev --native-model= --native-effort=
```

Use the Worker commands for a Leader. For a Manager use `chatgpt-manager`
and `agt update manager`. Omit a flag to keep its value during an edit.

## Gateway setup

Codex is an opt-in runtime, packaged independently in [agentteams-harness-codex](https://github.com/agentteams-group/agentteams-harness-codex). Updated images support Manager, Team Leader and Worker roles. A Manager uses the shared Manager prompts, resource-management and diagnosis skills without requiring Team membership, and applies the Controller-owned Matrix sender policy.

The published v1.2.7 Codex image supports Worker/Leader only. To use a Codex Manager, select an updated image explicitly until a release containing Manager support is published:

```sh
agt create manager --name default --model <responses-model> --runtime codex --image <updated-codex-harness-image>
```

With Helm, set `manager.runtime=codex` and an updated `manager.image.repository` / `manager.image.tag`. The same image serves every role; no dedicated Codex Manager image is required.

Runtime selection is supported at launch. Seamless cross-Harness hot switching is tracked separately in [#1631](https://github.com/agentscope-ai/AgentTeams/issues/1631); a runtime round trip can replay messages from an older Harness-specific Matrix cursor.

Select `runtime: codex`; you do not need to provide an image. The v1.2.7 installer and Helm chart select `higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-codex:v1.2.7`, part of the six-Harness release. A bare Controller without an image override still falls back to `v0.1.0`; set `AGENTTEAMS_CODEX_WORKER_IMAGE` explicitly when deploying it outside the installer or chart. You can optionally override it with `spec.image` or `AGENTTEAMS_CODEX_WORKER_IMAGE`. The Controller projects the existing member `runtime.yaml` contract and manages Matrix, storage and container lifecycle.

```yaml
apiVersion: agentteams.io/v1beta1
kind: Worker
metadata:
  name: codex-dev
spec:
  runtime: codex
  model: gpt-5.3-codex
```

Helm includes the same default image. To override it, set `worker.defaultImage.codex.repository` and its independent `tag`; it does not follow `global.imageTag`. For local installation, you can optionally set `AGENTTEAMS_CODEX_WORKER_VERSION` or `AGENTTEAMS_INSTALL_CODEX_WORKER_IMAGE`.

The model route must implement the Responses API. A successful Chat Completions request does not verify Codex compatibility. Matrix is the adapter's user interface; it supports progress, file results, cancellation and steering. See the adapter repository for supported controls, sandbox configuration, current limitations and actual acceptance evidence. In particular, Matrix E2EE, AgentSpec packages, DingTalk transport and legacy SSE MCP are not supported by this PoC.
