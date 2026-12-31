# Unified Dashboard on Kubernetes

Model preflight is off by default. Set preflight.llm.enabled=true and supply credentials.llmApiKey to require it. Without a model, configure one in Dashboard before starting a conversation.

For a release with a matching Dashboard build, set the image version once.
The example below uses the managed Higress gateway and an existing private
values file containing the model credentials, model ID and storage settings.

```yaml
global:
  imageTag: v1.4.7
gateway:
  publicURL: https://agents.example.org
unifiedEntry:
  enabled: true
  externalURL: https://agents.example.org
dashboard:
  enabled: true
```

Expose the gateway Service (higress-gateway, port 80) through your TLS ingress.
Preserve the host and paths including /dashboard/, /api/ and /_matrix/.
The Dashboard is internal and uses the release's standard image built for
/dashboard. The gateway forwards the complete path. Do not configure a
second unifiedEntry.dashboardURL. For an independently deployed Dashboard,
set dashboard.enabled=false and set unifiedEntry.dashboardURL instead.
External gateway operators must configure their own routes.

Keep the same release name and namespace during upgrades. Helm reuses the
session Secret from the cluster. For offline rendering or GitOps, supply
dashboard.existingSecret with a stable DASHBOARD_SESSION_SECRET key containing
64 random hexadecimal characters. No controller administrator token or
Kubernetes service account token is required by the Dashboard.

To enable team files on MinIO or S3, set dashboard.storageSecret to a
Secret in the release namespace containing AGENTTEAMS_FS_ACCESS_KEY and
AGENTTEAMS_FS_SECRET_KEY. Use a dedicated account with bucket listing
restricted to the required prefixes and object read/write access under
teams/*/shared/ for team files. The chart supplies AGENTTEAMS_FS_ENDPOINT
and AGENTTEAMS_FS_BUCKET from storage settings. An independent Dashboard
needs all four variables on its server Deployment. Restart it after rotating
the Secret. With no Secret, file storage remains disabled (HTTP 503).
The Dashboard does not inherit MinIO root keys or OSS STS credentials.

## Native subscriptions on Kubernetes

Gateway models work without subscription storage. To enable native login for
a Worker, Team Leader or Manager, set the credential storage class on the
Controller, even if the Manager continues to use a gateway model. Matrix
and MinIO storage settings apply only to those services.

```yaml
controller:
  env:
    AGENTTEAMS_K8S_ACCOUNT_STORAGE_CLASS: "private-encrypted-rwo"
    AGENTTEAMS_K8S_ACCOUNT_SIZE: "1Gi"
```

Replace the example class with an existing encrypted ReadWriteOnce class
with a Delete reclaim policy. Adjust the size to the provider minimum.
Each subscribed member gets a separate claim and may incur disk charges.
Use a trusted Harness image that supports login. See the
[Codex guide](../../docs/usage/integrations/codex.md#kubernetes-subscriptions)
for per-member sign-in and isolation requirements.

Before upgrading, review the CRD changes in crds/ and
apply them separately with your cluster administrator. Helm does not update
existing CRDs during upgrades. Check explicit component tag overrides in
your values and images pinned on existing Manager and Worker resources.

## Offline Higress plugins

Choose one source for new Wasm plugins before registering providers. If the
gateway cannot download a configured plugin during a cold start, it may remain
in `INITIALIZING` with both HTTP and HTTPS unavailable.

### Bundled HTTP plugin server

Mirror the Higress `plugin-server` image along with the gateway images and
enable its Service in the release namespace.

```yaml
higress:
  global:
    enablePluginServer: true
  higress-core:
    pluginServer:
      hub: harbor.example.internal
```

The gateway resolves `higress-plugin-server` in its own namespace. If you
change the Service name or port, or use a separate static mirror, override
`higress.higress-console.pluginServer.urlPattern` with a reachable URL such as
`http://mirror.internal:8081/plugins/${name}/${version}/plugin.wasm`.
Check that the server contains the required plugin versions.

### OCI registry

Leave `higress.global.enablePluginServer` disabled for OCI downloads.
When using the bundled Higress chart, mirror the Wasm artifacts in addition to
the container images. Set the following values before registering providers.
Use a registry host with an optional port and no URL scheme. Console inserts
the separators, so omit leading and trailing slashes. Nested namespaces such
as `team/plugins` work. Check that the gateway can pull the same plugin names
and versions using its configured credentials.

```yaml
higress:
  higress-console:
    pluginServer:
      imageRegistry: harbor.example.internal
      imageNamespace: mirror-plugins
```

Higress Console 2.2.8 uses these settings for new plugins. For example, a new
AI provider can create `oci://harbor.example.internal/mirror-plugins/ai-proxy:2.0.5`.

If you set `HIGRESS_ADMIN_WASM_PLUGIN_IMAGE_REGISTRY` or
`HIGRESS_ADMIN_WASM_PLUGIN_IMAGE_NAMESPACE` under `higress.higress-console.podEnvs`,
those values override the corresponding plugin settings. Empty plugin settings
default to `higress.global.hub` and `higress.global.pluginNamespace` when provided.

### Existing installations

Verify the installed version in your cluster. Existing plugin URLs can persist
across Console restarts and additional provider registrations.

For an existing installation, inspect each WasmPlugin in the gateway namespace.
Back up the resources securely because they can contain provider credentials.
Update only `spec.url` in place, preserving plugin configuration, rules and
the installed version. Do not delete and recreate `ai-proxy.internal` to
change registries. Its configuration contains provider state. Verify that
the provider list, gateway listeners and a model request still work after
the change and again after restarting Console.

## Scheduling and file mounts for in-cluster agents

Set `agent.podTemplate` to configure newly created Manager and Worker Pods.
For example, a cluster with ARM-only agent images can select ARM nodes and
mount a pre-existing ConfigMap from the Pod namespace. Both roles use the
container name `worker`.

```yaml
agent:
  podTemplate:
    spec:
      nodeSelector:
        kubernetes.io/arch: arm64
      volumes:
        - name: settings
          configMap:
            name: agent-settings
      containers:
        - name: worker
          volumeMounts:
            - name: settings
              mountPath: /etc/agent-settings
              readOnly: true
```

In a values file, use the literal label key shown above. On the command line,
escape the dot so Helm keeps `kubernetes.io/arch` as a single key.

```bash
--set-string 'agent.podTemplate.spec.nodeSelector.kubernetes\.io/arch=arm64'
```

Helm renders the controller's existing `pod-template.yaml` ConfigMap entry.
Leave the value empty if you already manage that ConfigMap, including a
remote template, to avoid an ownership conflict. Existing Pods keep their
current spec. Remote agents use the separate `pod-template-remote.yaml` key.
Use Secret references for credentials because the template is stored in
a ConfigMap.

## Native clients without a web deployment

Upgrade Controller before the native clients. Set `dashboard.enabled=false`
and leave `unifiedEntry.dashboardURL` empty. Keep the Matrix and Controller
routes accessible. Clients use the Matrix token for `/api/v1/avatars`,
`/api/v1/collaboration-files` and `/api/v1/speech`. Team files use Controller
storage credentials and team permissions. No Dashboard cookie is required.

Paid voice input is off by default. To enable it, set `controller.speechSecret`
to the name of an existing Secret in this namespace containing the key
`AGENTTEAMS_SPEECH_DASHSCOPE_API_KEY`. For Docker, inject the same environment
variable into Controller. Restart Controller after rotating the key.
The endpoint sends up to 60 seconds of mono PCM audio to DashScope
(`dashscope.aliyuncs.com`, `qwen3-asr-flash`) only on a transcription request
from a signed-in administrator or level-2 user. Existing web speech settings
are separate. Local transcription does not need the key.
