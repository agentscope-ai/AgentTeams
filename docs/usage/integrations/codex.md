# Codex Harness members

## ChatGPT account subscription (development)

For Docker, use a subscription-capable build of the existing Codex Harness as
`AGENTTEAMS_CODEX_WORKER_IMAGE`. Choose `codex-chatgpt` for the account path
or `codex` for the existing Responses gateway. Do not supply a gateway model,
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

### Kubernetes Workers

Subscription login is off by default. Use a controller and Worker CRD with
subscription support. Set the following Helm values, replacing the image and
storage class with trusted values for your cluster.

```yaml
controller:
  env:
    AGENTTEAMS_K8S_CODEX_ACCOUNT_IMAGE: "registry.example.org/codex@sha256:<digest>"
    AGENTTEAMS_K8S_CODEX_ACCOUNT_STORAGE_CLASS: "private-encrypted-rwo"
    AGENTTEAMS_K8S_CODEX_ACCOUNT_SIZE: "20Gi"
```

Use a Codex Harness build with the root account supervisor and device login
helper. Keep the single Worker container, its entrypoint and its projected
service account token. Disable sidecar injection for these Pods. The controller
needs PVC get/create and pods/exec create permissions. Restrict Pod creation,
exec, PVC access and storage administration to trusted operators.

Create a Worker with `spec.runtime: codex`, `spec.subscription: chatgpt` and
`spec.model: ""`, then follow the private card flow above for each Worker.
Manager subscriptions and other providers are outside this Kubernetes path.
Each Worker UID owns one dynamically provisioned ReadWriteOnce claim mounted
at `/var/lib/codex-chatgpt`. Budget one disk per Worker. Use encrypted storage
with a Delete reclaim policy. A Pod restart retains login. Sign out before
switching runtime or deleting a Worker. Kubernetes garbage collection handles
the claim on Worker deletion. Backups and retained disks can still hold secrets.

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
