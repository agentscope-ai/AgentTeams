# Kubernetes Deployment Guide

[Worker tools, caches and projects](../worker-storage.md)

English | [中文](../../zh-cn/usage/deployment/kubernetes.md)

This guide explains how to create and maintain an AgentTeams instance on Kubernetes with the official Helm chart. It covers cluster preparation, model services, Manager and Worker runtimes, images, persistence, access, upgrades, and uninstall options.

For a first evaluation, start with the local path in [Quickstart](../../quickstart.md). Kubernetes is better suited to shared teams, long-running environments, and production deployments.

## 1. What the deployment creates

The default profile deploys a self-contained AgentTeams instance:

| Component | Default form | Purpose |
|---|---|---|
| Higress | Helm subchart | Model and API gateway; also routes Web and Matrix traffic |
| Tuwunel | StatefulSet + PVC | Matrix homeserver |
| MinIO | StatefulSet + PVC | Agent configuration, workspaces, and shared file storage |
| Dashboard | Deployment | Default web client behind Higress |
| AgentTeams Controller | Deployment | Manages Manager, Worker, Team, and Human CRs |
| Manager | Pod created from a `Manager` CR | Receives user goals and orchestrates Workers |
| Worker | Pod created on demand | Executes focused tasks; no Worker is pre-created during installation |

Kubernetes mode does not bundle these components into one container. Infrastructure, the Manager, and every Worker are separate workloads, and the Controller manages their lifecycle through CRDs.

## 2. Prerequisites

Before installing, confirm that you have:

- Kubernetes 1.24 or later.
- Helm 3.7 or later.
- A `kubectl` context that points to the target cluster, with permission to create Namespaces, CRDs, ClusterRoles, StatefulSets, Deployments, Jobs, and Secrets.
- Cluster nodes that can pull the selected images and reach the model service.
- A default StorageClass, or a prepared StorageClass name, when using the default Tuwunel and MinIO deployments.
- For inference, a model API key and model name, plus a Base URL when using a custom OpenAI-compatible service.

Check the environment first:

```bash
kubectl version
kubectl cluster-info
kubectl get storageclass
helm version
```

For an initial evaluation, allocate at least 4 CPU cores, 8 GiB of memory, and 20 GiB of dynamically provisioned storage. Actual requirements depend on the number of Workers, their runtimes, and their tasks. Parallel Workers, browser automation, and build workloads generally require more resources.

### First install on Alibaba Cloud ACS

Enable cluster DNS (for example, managed CoreDNS) and verify that a Pod can resolve `kubernetes.default.svc.cluster.local`. With only VPC DNS, Pods may start while the Controller cannot reach MinIO or Matrix. If you enable DNS after deployment, check existing Pods' `/etc/resolv.conf` and roll out affected workloads as needed.

If there is no default StorageClass, check `kubectl get sc alicloud-disk-topology-alltype`. If available, add `-f helm/agentteams/values-aliyun.yaml` before your own values file in the source install command below. This example requests 20 GiB for Matrix and 40 GiB for MinIO, sets explicit Higress container resources and keeps the gateway on ClusterIP. Adjust for your workload. Do not apply this example over existing StatefulSet volume templates.

## 3. Choose a deployment profile

### 3.1 Infrastructure combinations

The current chart supports these combinations:

| Capability | Recommended default | Optional combination |
|---|---|---|
| Matrix | `tuwunel` + `managed` | `tuwunel` + `existing` |
| Gateway | `higress` + `managed` | `ai-gateway` + `existing` |
| Storage | `minio` + `managed` | `oss` + `existing`; `s3` + `existing` (external S3/RustFS); `s3` + `engine=rustfs` (chart-managed RustFS) |

Use the fully managed defaults for a first deployment. External AI Gateway or OSS requires an additional `credentialProvider` sidecar that issues scoped temporary credentials. It is not a general external-service mode that works by supplying only an endpoint.

The chart fails during Helm rendering for these combinations:

- A `matrix.provider` other than `tuwunel`, or a `matrix.mode` other than `managed` or `existing`.
- `gateway.provider=higress` with a mode other than `managed`.
- `gateway.provider=ai-gateway` with a mode other than `existing`.
- `storage.provider=minio` with a mode other than `managed`.
- `storage.provider=oss` with a mode other than `existing`.
- `storage.provider=s3` with a mode other than `existing` while `storage.engine=external` (the default).
- `storage.engine=rustfs` combined with `storage.mode=existing`.
- `storage.engine=rustfs` with `storage.s3.endpoint` set (a chart-managed RustFS uses the in-cluster endpoint).
- AI Gateway or OSS without an enabled and configured `credentialProvider`.

#### Use an existing Tuwunel homeserver

For a fresh AgentTeams release, use a Tuwunel homeserver dedicated to this AgentTeams deployment. Enable token-gated registration on the homeserver and use its existing Matrix administrator account. Add these settings to your values file:

```yaml
matrix:
  provider: tuwunel
  mode: existing
  internalURL: https://matrix-api.example.com
  serverName: matrix.example.com
  appservice:
    enabled: false
credentials:
  adminUser: "<existing Matrix administrator localpart>"
  adminPassword: "<existing Matrix administrator password>"
  registrationToken: "<Tuwunel registration token>"
```

`internalURL` is an HTTP(S) origin reachable from the Controller, Workers, and chart-managed Higress. `serverName` is the homeserver's configured Matrix identity (the suffix of its user IDs), which can differ from the URL hostname. The chart skips the Tuwunel StatefulSet and Service. The Controller uses registration-token and password authentication to provision accounts.

### 3.2 Access method

Choose `gateway.publicURL` before installation:

| Scenario | Example | Notes |
|---|---|---|
| Temporary local access | `http://localhost:18080` | Used with `kubectl port-forward`; unavailable after the command stops |
| Shared intranet | `https://agentteams.example.internal` | Expose through an internal Ingress or LoadBalancer |
| Internet access | `https://agentteams.example.com` | Requires a trusted TLS certificate and access controls |

This value is written into Dashboard and Matrix-related configuration. It must exactly match the origin users open. Plan the hostname and HTTPS configuration before installing a shared production instance, because changing the address later can disrupt client connectivity.

### 3.3 Manager runtime

The current source chart and Manager CRD support `openclaw`, `qwenpaw`, `hermes`, `deepseek-harness`, and `openhuman`. The chart defaults to QwenPaw; the local installer recommends QwenPaw and offers OpenClaw as the alternative. `copaw` is a legacy Manager alias for QwenPaw. Codex is a Worker runtime and is not accepted by the Manager CRD.

Manager, Leader, and Worker roles reuse the selected Harness image. Leave `manager.image.repository` empty to select it from `worker.defaultImage`; only set it when using a custom image:

```yaml
manager:
  runtime: qwenpaw
```

For example, QwenPaw resolves to `agentteams-harness-qwenpaw`, and OpenClaw to `agentteams-harness-openclaw`. An explicit image override must match the selected runtime. Core v1.2.7 no longer publishes dedicated Manager images.

### 3.4 Default Worker runtime

`worker.defaultRuntime` selects the default for new Workers; individual `Worker.spec.runtime` values override it.

| Runtime | Default image value | Notes |
|---|---|---|
| `openclaw` | `worker.defaultImage.openclaw` | Legacy compatibility image, pinned to v1.2.8 |
| `qwenpaw` | `worker.defaultImage.qwenpaw` | Local installer default |
| `hermes` | `worker.defaultImage.hermes` | Python Harness |
| `deepseek-harness` | `worker.defaultImage.deepseekHarness` | Experimental headless Harness; Matrix E2EE is rejected at startup |
| `openhuman` | `worker.defaultImage.openhuman` | Rust Harness with native Matrix |
| `codex` | `worker.defaultImage.codex` | Independently maintained Codex Harness |
| `copaw` | `worker.defaultImage.copaw` | Legacy deployments only; explicitly pin both the old repository and tag |

All seven values are accepted by the current Worker CRD. The six current Harness images are published with the Core `v1.2.7` tag. DeepSeek and Codex have explicit chart tags; override their `tag` values separately when selecting a different image set. CoPaw has no new release image and no default repository.

## 4. Configure the model service

The Helm chart uses `credentials.*` for the default model service:

| Value | Default | Meaning | Example |
|---|---|---|---|
| `credentials.llmApiKey` | None | Optional unless preflight is enabled | `sk-...` |
| `credentials.llmProvider` | `openai-compat` | Model service type used by the gateway | `openai-compat`, `qwen` |
| `credentials.defaultModel` | `gpt-5.4` | Model used by the Manager and Workers without an explicit model | `gpt-5.4`, `qwen3.5-plus` |
| `credentials.llmBaseUrl` | Empty | Base URL for an OpenAI-compatible API; leave empty for official OpenAI or a provider default | `https://api.deepseek.com/v1` |

Set `llmBaseUrl` to the API root, not a specific `/chat/completions` endpoint. The model name must be an identifier accepted by that service.

### Official OpenAI API

```yaml
credentials:
  llmApiKey: "<your-openai-api-key>"
  llmProvider: openai-compat
  defaultModel: gpt-5.4
  llmBaseUrl: ""
```

### Custom OpenAI-compatible service

```yaml
credentials:
  llmApiKey: "<your-provider-api-key>"
  llmProvider: openai-compat
  defaultModel: your-model-name
  llmBaseUrl: https://your-provider.example.com/v1
```

Model connection descriptions are optional display metadata. Controller keeps
them in a single ConfigMap, `agentteams-model-connection-metadata`, using
`descriptions.json` to map connection IDs to descriptions. Dashboard and the
Manager share it. Preserve this ConfigMap when migrating installations if you
want to retain the descriptions. It must not contain credentials.

Internal model connectivity tests can be approved dynamically in Dashboard under
**Models → Internal allowlist**. Only administrators can change
the policy. Controller saves it in the namespace's `agentteams-model-probe-policy`
ConfigMap; saves and removals apply to subsequent probes without a restart.
Controller reads the current API-server value rather than a lagging informer
cache. Preserve this ConfigMap when migrating the installation.

Until the first save, `MODEL_PROBE_ALLOW_HOSTS` and
`MODEL_PROBE_ALLOW_PRIVATE_NETWORK` provide legacy defaults. Once saved, the
persistent policy overrides both, including an empty host list and disabled
private-network access. The existing broad-private mode remains available in
the advanced setting; normal host entries contain no scheme, port, path,
wildcard or CIDR. This setting governs the Controller's model connection test,
not chart preflight jobs or Worker runtime health checks.

When a model test is blocked, Dashboard can ask the administrator to approve
the actual rejected host, save it to the latest policy and retry the same model.
The rejection includes `code: model_probe_host_not_allowed` and `host` from the
Controller-resolved endpoint, including saved providers. Browser endpoint
parameters cannot replace this host when stored credentials are selected.

For automation, administrators can `GET` and `PUT`
`/api/v1/gateway/model-probe-policy`. A PUT replaces the policy with
`{"allowedHosts":["172.16.50.89"],"allowPrivateNetwork":false,"revision":"<GET revision>"}`.
Use the empty revision returned before the first save. A concurrent edit returns
409 and requires reloading; unavailable or invalid configuration returns 503
and does not fall back to broader environment permissions.

### Qwen

```yaml
credentials:
  llmApiKey: "<your-qwen-api-key>"
  llmProvider: qwen
  defaultModel: qwen3.5-plus
```

Model preflight is off by default. Configure a model later in Dashboard or opt into a strict check before installation and upgrades.

```yaml
preflight:
  llm:
    enabled: true
    strict: true
    timeoutSeconds: 30
    retries: 2
    activeDeadlineSeconds: 120
```

- `enabled`: whether to run the probe.
- `strict`: whether a failed probe blocks the installation or upgrade.
- `timeoutSeconds`: timeout for each request.
- `retries`: retries for network errors, rate limits, and server errors.
- `activeDeadlineSeconds`: maximum runtime for the complete probe Job.

Keep strict probing enabled in production. Temporarily set `strict: false` or disable the probe only when the cluster cannot yet reach the model service and network setup will be completed after installation.

## 5. Write a values file

A values file is easier to review, reuse, and upgrade than a long list of `--set` arguments. This example uses managed infrastructure, a QwenPaw Manager, and QwenPaw Workers:

```yaml
# agentteams-values.yaml
credentials:
  llmApiKey: "<replace-with-your-api-key>"
  llmProvider: openai-compat
  defaultModel: gpt-5.4
  llmBaseUrl: ""
  adminUser: admin
  adminPassword: "<replace-with-a-strong-password>"

gateway:
  provider: higress
  mode: managed
  publicURL: http://localhost:18080
  higress:
    enabled: true

matrix:
  provider: tuwunel
  mode: managed
  tuwunel:
    persistence:
      enabled: true
      size: 10Gi
      storageClassName: ""

storage:
  provider: minio
  mode: managed
  bucket: agentteams-storage
  minio:
    persistence:
      enabled: true
      size: 10Gi
      storageClassName: ""
    auth:
      rootUser: minioadmin
      rootPassword: "<replace-with-a-strong-password>"

manager:
  enabled: true
  runtime: qwenpaw
  image:
    repository: higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/agentteams-harness-qwenpaw
  resources:
    requests:
      cpu: 500m
      memory: 1Gi
    limits:
      cpu: "2"
      memory: 4Gi

worker:
  defaultRuntime: codex
  resources:
    requests:
      cpu: 100m
      memory: 256Mi
    limits:
      cpu: "2"
      memory: 2Gi
```

Restrict a file containing secrets to the current user:

```bash
chmod 600 agentteams-values.yaml
```

Do not commit real secrets to Git. Production environments can use a Secret management tool to generate or inject values. When preflight is enabled, `credentials.llmApiKey` must be available when Helm renders the release.

When `credentials.adminPassword` is empty, the chart generates a password and reuses the existing Secret value on later upgrades. Explicitly managing a strong password is preferable in production.

### Choosing an object storage backend

The default is the embedded MinIO. The three complete presets below cover the supported backends; replace the `<...>` placeholders with your own values before rendering.

Preset 1 — default embedded MinIO (the current default):

```yaml
storage:
  provider: minio
  mode: managed
  bucket: agentteams-storage
  minio:
    persistence:
      enabled: true
      size: 10Gi
      storageClassName: ""
    auth:
      rootUser: minioadmin
      rootPassword: "<replace-with-a-strong-password>"
```

Preset 2 — chart-managed RustFS (single node, image pinned with the release):

```yaml
storage:
  provider: s3
  engine: rustfs
  mode: managed
  bucket: agentteams-storage
  # Must stay empty for the managed engine; the controller points at the
  # in-cluster http://<release>-rustfs:9000 automatically.
  s3:
    endpoint: ""
  rustfs:
    image:
      # Image source: the default is the upstream multi-arch image
      # (docker.io/rustfs/rustfs), directly pullable. Deployments in
      # China can override repository with
      # higress-registry.cn-hangzhou.cr.aliyuncs.com/higress/rustfs —
      # that mirror is only pullable after `make mirror-images` has run
      # for this release (the entry exists in hack/mirror-images.sh).
      tag: "1.0.4"
    resources: {}
    service:
      apiPort: 9000
    persistence:
      # size sets the PVC capacity; an empty storageClassName uses the
      # cluster's default StorageClass. The PVC is preserved across
      # `helm upgrade` / `helm rollback`.
      enabled: true
      size: 10Gi
      storageClassName: ""
    # PVC permissions: RustFS runs non-root (uid/gid 10001). The chart
    # sets podSecurityContext.fsGroup (default 10001) so kubelet makes
    # the PVC group-writable; override
    # storage.rustfs.podSecurityContext.fsGroup when your StorageClass
    # or backend needs a different group.
    auth:
      rootUser: rustfsadmin
      rootPassword: "<replace-with-a-strong-password>"
      # Optional: reference an existing Secret with RUSTFS_ACCESS_KEY /
      # RUSTFS_SECRET_KEY instead of the inline values:
      # existingSecret: my-rustfs-creds
```

Preset 3 — an existing external S3/RustFS you operate:

```yaml
storage:
  provider: s3
  engine: external
  mode: existing
  bucket: agentteams-storage
  s3:
    endpoint: "http://<your-s3-endpoint>:9000"   # reachable from the controller pod
    # Preferred: reference an existing Secret:
    existingSecret: my-rustfs-creds
    accessKeySecretKey: accesskey
    secretKeySecretKey: secretkey
    # Alternative (dev only): inline credentials; the chart renders the secret:
    # accessKey: "<your-access-key>"
    # secretKey: "<your-secret-key>"
```

For preset 3 the chart configures no PVC: persistence, backup, and retention of the external service are operated by whoever runs the backend. Minimum checklist before pointing AgentTeams at it — the bucket exists and the credentials can manage users and policies (the controller creates per-worker IAM through the MinIO-compatible admin API); bucket versioning / lifecycle rules are configured; cross-replica read consistency is understood; a credential rotation plan exists.

Two boundaries to keep in mind:

- **Local (embedded) installs are fixed to the built-in MinIO.** This PR is chart (Helm) only. The local installer today has no RustFS or external-S3 selection; local external S3 is tracked in #1464 (open), and the local RustFS selection flow is a proposed follow-up PR (see [Local installer boundary](../../design/storage-external-s3-backend.md#local-installer-boundary) in the design doc). This PR does not make local installs able to select RustFS.
- **Switching an existing backend is not a data migration.** The presets choose what a fresh installation deploys — see [Fresh installs vs. switching an existing backend](#fresh-installs-vs-switching-an-existing-backend) below.

#### Fresh installs vs. switching an existing backend

The presets above define what a **fresh** installation deploys. Changing `storage.provider` (or `storage.engine`) on a running installation is **not a data migration**: the objects stay on the old backend, the new backend starts empty, and reads/writes are interrupted for the switch window. If you need to switch, freeze the installation first and bulk-copy while it is frozen (if you cannot hold the freeze for the whole copy, the final catch-up below is mandatory):

1. Freeze writes: stop **all** writers — scale the Workers down (maintenance window) **and** stop the manager's file sync (it mirrors `/root/manager-workspace/` to `<prefix>manager/`); record the freeze start time.
2. Bulk-copy every bucket to the new backend (`mc mirror`, one per bucket) and record a baseline per bucket (object count + total size).
3. Replay IAM on the new backend: recreate the per-worker users and policies (the runbook linked below has the exact `mc admin` commands).
4. Cutover: change the values (`storage.provider` / `storage.engine`, endpoint, credentials) and run `helm upgrade`.
5. Verify: the controller log shows the new provider, one Worker round-trips a file through the new backend, and the per-bucket counts/sizes match the baseline.
6. Keep the old backend (stopped, data retained) as the rollback window before decommissioning it.

If you cannot hold the freeze for the entire bulk copy, you may run an initial copy before the freeze — but you **must** then re-run the copy after writes stop and before cutover as a **final catch-up**, and reconcile it against the frozen source: objects created or updated between the first copy and the freeze are preserved only by that final catch-up.

The full operational guide, including reconciliation and rollback after writes have begun on the target, is [Migrating an embedded MinIO deployment to an external backend](../../design/storage-external-s3-backend.md#migrating-an-embedded-minio-deployment-to-an-external-backend) in the storage backend design doc.

## 6. Install AgentTeams

### 6.1 Use the official Helm repository

```bash
helm repo add agentteams https://agentteams.cloud/helm-charts
helm repo update agentteams
helm show values agentteams/agentteams
```

Install or idempotently update the instance:

```bash
helm upgrade --install agentteams agentteams/agentteams \
  --namespace agentteams-system \
  --create-namespace \
  --values agentteams-values.yaml \
  --render-subchart-notes \
  --wait \
  --timeout 15m
```

`agentteams` is the Helm release name and `agentteams-system` is the Namespace. You can change them, but all later commands must use the same names.

### 6.2 Install the current chart from source

To test an unpublished chart from this repository, run these commands from the project root:

```bash
helm dependency build helm/agentteams
helm upgrade --install agentteams ./helm/agentteams \
  --namespace agentteams-system \
  --create-namespace \
  --values agentteams-values.yaml \
  --set global.imageTag=latest \
  --render-subchart-notes \
  --wait \
  --timeout 15m
```

By default, the chart converts `appVersion` into an image tag with a `v` prefix; the repository's current `appVersion: 1.1.1` resolves to `v1.1.1`. Because that value may differ from the latest AgentTeams release, use an explicit `global.imageTag=latest` as shown above when validating the current source tree. In production, set a verified fixed tag that matches the intended deployment version instead of relying on the chart's implicit default or a mutable tag.

Inspect the resolved images before installing:

```bash
helm template agentteams ./helm/agentteams \
  --namespace agentteams-system \
  --values agentteams-values.yaml \
  --set global.imageTag=latest \
  | grep 'image:' | sort -u
```

## 7. Verify the installation

Do not treat a successful `helm install` return value as the complete acceptance test. Verify the model preflight, infrastructure, Manager, Worker, and Matrix message path in order.

### 7.1 Verify Helm, Pods, and storage

```bash
helm status agentteams -n agentteams-system
kubectl get pods -n agentteams-system
kubectl get pvc -n agentteams-system
kubectl wait --for=condition=Ready pod --all \
  -n agentteams-system \
  --timeout=15m
```

Expect the Helm status to be `deployed`, all infrastructure Pods to be `Running` and Ready, and the Tuwunel and MinIO PVCs to be `Bound`. Workers are created on demand, so having no Worker Pod immediately after installation is expected.

### 7.2 Verify the model preflight

The optional LLM preflight is a Helm pre-install/pre-upgrade hook. In strict mode, Helm proceeds with the main installation only when the API key, Base URL, provider, and model name are usable.

A successful hook Job is deleted automatically, so it may no longer appear in `kubectl get job` after installation. Add `--debug` to the Helm command when you need diagnostic output, and observe the hook while it runs:

```bash
kubectl get job,pod -n agentteams-system \
  -l app.kubernetes.io/component=llm-preflight
```

If installation remains at the preflight stage, use another terminal to find the actual Job or Pod name and read its logs:

```bash
kubectl get job,pod -n agentteams-system
kubectl logs -n agentteams-system job/agentteams-llm-preflight
```

The Job name also changes when the release name is not `agentteams`.

### 7.3 Verify the Manager

The default Manager is created by the Controller, not by a static Helm Deployment. Inspect the CR and its Pod:

```bash
kubectl get managers.agentteams.io -n agentteams-system
kubectl describe manager default -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=manager
```

If initialization is slow, inspect the Controller logs:

```bash
kubectl logs -n agentteams-system deployment/agentteams-controller --tail=200
```

The Controller Deployment name usually changes when the release name is not `agentteams`. Run `kubectl get deployment -n agentteams-system` first to find the actual name.

The Manager CR `PHASE` should be `Running`. Once the Manager Pod is Ready, also log in to Dashboard and send the Manager a short message. Confirm that it can call the model and return content; Pod readiness alone does not prove that inference works.

### 7.4 Create a Worker and close the message loop

Log in to Dashboard and ask the Manager to create an acceptance-test Worker:

```text
Create a Worker named e2e-worker with the default model and the openclaw runtime. Report its state briefly when it is ready.
```

Confirm that the CR and Pod are ready:

```bash
kubectl get workers.agentteams.io -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=standalone
```

Then ask the Manager to assign a minimal task:

```text
In e2e-worker's Worker Room, @mention it and ask it to reply only with K8S_E2E_OK. Report back after you receive the result.
```

Worker group rooms enable `requireMention` by default. The Matrix event must contain `m.mentions` for the Worker's complete Matrix ID. A manually typed `@e2e-worker` without the full Matrix domain, or a client that does not generate mention metadata, is ignored. Assigning the task through the Manager, or selecting the Worker from the member list when mentioning it in Element, avoids sending an ordinary text message by mistake.

To confirm from logs whether the message entered the model path, run:

```bash
kubectl logs -n agentteams-system \
  -l agentteams.io/role=standalone \
  --tail=200 \
  | grep -E 'resolveAgentRoute|embedded run start|model='
```

`embedded run start` together with the expected model name confirms that the Matrix → Worker → model path started. A complete acceptance test still requires the Worker to post its result in the room and the Manager to receive and report it.

## 8. Access Dashboard

Managed Higress serves Dashboard at `/dashboard/` by default. Before upgrading an Element Web installation, verify the new endpoint, migrate users and retire the old `element-web` root route. Confirm migration with `elementWeb.enabled=false`. For the historical preview image set `dashboard.image.tag=v1.3.2-preview-unified`.

### 8.1 Temporary port-forward

When `gateway.publicURL` is `http://localhost:18080`, run:

```bash
kubectl port-forward -n agentteams-system svc/higress-gateway 18080:80
```

Open `http://localhost:18080/dashboard/`. The default username comes from `credentials.adminUser` and is `admin`.

If you did not set an administrator password during installation, read the generated value:

```bash
kubectl get secret agentteams-runtime-env \
  -n agentteams-system \
  -o go-template='{{index .data "AGENTTEAMS_ADMIN_PASSWORD" | base64decode}}{{"\n"}}'
```

The Secret name depends on the release name. If it is not found, list the Secrets first:

```bash
kubectl get secret -n agentteams-system
```

### 8.2 Shared access through an Ingress

Use HTTPS in production. This example assumes an NGINX Ingress and an existing `agentteams-tls` TLS Secret:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: agentteams
  namespace: agentteams-system
spec:
  ingressClassName: nginx
  tls:
    - hosts:
        - agentteams.example.com
      secretName: agentteams-tls
  rules:
    - host: agentteams.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: higress-gateway
                port:
                  number: 80
```

Set the same origin in the values file:

```yaml
gateway:
  publicURL: https://agentteams.example.com
```

After updating the release, verify the web entry point and Matrix routing:

```bash
curl -fsSI https://agentteams.example.com/
curl -fsS https://agentteams.example.com/_matrix/client/versions
```

Expose only the Higress Gateway. Keep the Controller API, Tuwunel, MinIO, and Higress Console private by default. If you must expose them, add separate authentication, TLS, and network policies.

## 9. Create the first Worker

The recommended path is to log in to Dashboard and ask the Manager directly:

```text
Create a development Worker named alice with the default model and runtime.
```

The Manager asks the Controller to create the `Worker` CR, Matrix identity, permissions, and Pod. Check its state:

```bash
kubectl get workers.agentteams.io -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=standalone
```

After learning the CRDs, you can also apply YAML directly:

When applying a Worker directly, match `agentteams.io/controller` to the target Controller's `AGENTTEAMS_CONTROLLER_NAME`. The example uses the default release name `agentteams`. For other releases, inspect the environment variable on the target Deployment. Without this label Kubernetes accepts the Worker but the Controller does not create its Pod.

```yaml
apiVersion: agentteams.io/v1beta1
kind: Worker
metadata:
  name: alice
  namespace: agentteams-system
  labels:
    agentteams.io/controller: agentteams-controller
spec:
  model: gpt-5.4
  runtime: qwenpaw
  identity: Software engineer responsible for implementation, tests, and code review
```

```bash
kubectl apply -f worker-alice.yaml
```

See [Declarative Resource Management](../resource-management.md) and the [Worker Guide](../worker-guide.md) for more fields.

## 10. Common configuration options

### Images and versions

| Value | Purpose |
|---|---|
| `global.imageTag` | Shared version for AgentTeams components without an explicit tag; defaults to the chart `appVersion` |
| `controller.image.*` | Controller image repository, tag, and pull policy |
| `manager.image.*` | Manager image repository and tag |
| `worker.defaultImage.<runtime>.*` | Default image for each Worker runtime |
| `imagePullSecrets` | Pull credentials for private image registries |

`global.imageRegistry` is passed to subcharts that consume it, but the current Controller, Manager, and Worker values use complete `repository` paths. When switching regions or using a private registry, inspect and override every relevant `*.image.repository`; do not assume that one global value rewrites all image addresses.

When `global.imageTag` is empty, it resolves to `v<Chart.appVersion>`. That tag must exist in the Controller, Manager, and default Worker repositories. The LLM preflight also reuses the Controller image, so a missing Controller tag appears as a preflight `ImagePullBackOff` before the main workloads are created. Source-tree validation can temporarily use `latest`; production environments should pin a published and verified version.

### Persistence

| Value | Default | Meaning |
|---|---|---|
| `matrix.tuwunel.persistence.enabled` | `true` | Persist Matrix data |
| `matrix.tuwunel.persistence.size` | `10Gi` | Tuwunel PVC capacity |
| `matrix.tuwunel.persistence.storageClassName` | Empty | Use the default StorageClass when empty |
| `storage.minio.persistence.enabled` | `true` | Persist MinIO data |
| `storage.minio.persistence.size` | `10Gi` | MinIO PVC capacity |
| `storage.minio.persistence.storageClassName` | Empty | Use the default StorageClass when empty |

Do not disable persistence in production. Before upgrading, confirm StorageClass expansion support and a backup plan. Deleting a Namespace commonly deletes its PVCs as well.

### Resources

Resources can be set independently through:

- `controller.resources`
- `manager.resources`
- `worker.resources`
- `matrix.tuwunel.resources`
- `storage.minio.resources`
- `dashboard.resources`
- `credentialProvider.resources`
- `preflight.llm.resources`

`worker.resources` is the default when a `Worker.spec.resources` value is not set. Increase CPU and memory for Workers that run builds, large repositories, or browser workloads.

### Controller and monitoring

- `controller.replicaCount`: Controller replicas; multiple replicas rely on leader election for consistent reconciliation.
- `controller.metrics.enabled`: expose the metrics Service.
- `controller.metrics.serviceMonitor.enabled`: create a ServiceMonitor when Prometheus Operator is installed.
- `cms.enabled`: enable Alibaba Cloud CMS/ARMS observability; endpoint, license key, project, and workspace are also required.
- `dashboard.enabled`: deploy the default web client. If disabled, provide another Matrix client entry point.

## 11. External AI Gateway and OSS

This profile is intended for environments that already have Alibaba Cloud AI Gateway, OSS, and an enterprise credential-issuing service. Its minimum structure is:

```yaml
gateway:
  provider: ai-gateway
  mode: existing
  publicURL: https://agentteams.example.com
  higress:
    enabled: false
  aiGateway:
    region: cn-hangzhou
    gatewayId: "<gateway-id>"
    modelApiId: "<model-api-id>"
    envId: "<environment-id>"

storage:
  provider: oss
  mode: existing
  bucket: agentteams-storage
  oss:
    region: cn-hangzhou
    endpoint: ""

credentialProvider:
  enabled: true
  image:
    repository: registry.example.com/agentteams/credential-provider
    tag: latest
  envFrom:
    - secretRef:
        name: credential-provider-config
```

There is no generic default `credentialProvider` image. It must implement the temporary credential API expected by AgentTeams and be configured with your organization's RAM roles, permission boundaries, and identity source. Continue using managed Higress and MinIO if this service is unavailable.

## 12. Upgrade

For an existing Helm release, use [the upgrade script](../../../install/k8s_upgrade.py) from the source checkout. A plain `helm upgrade` leaves existing CRDs and agent images behind. This path targets stable chart releases with the in-cluster Kubernetes backend and a single release namespace.

1. Check `kubectl config current-context`, access to `https://agentteams.cloud/helm-charts` and your permissions to apply cluster-wide CRDs, read agents, patch the default Manager and create Pod evictions. Coordinate schema changes with all releases sharing the cluster.
2. Back up Matrix and object storage. Pause dispatch and wait for active tasks to finish. The script blocks on reported Worker activity. Some runtimes do not report it.
3. Use Python 3.9+ with PyYAML 6, Helm 3 and kubectl. Set `VERSION` to the published chart version without `v`. Run the preview, then run the last line only after checking the context, CRDs and target images.

```bash
python3 install/k8s_upgrade.py --version "$VERSION"
python3 install/k8s_upgrade.py --version "$VERSION" --apply
```

Use `-n NAMESPACE --release NAME` for other releases. The script layers the release's saved user values over new chart defaults. Supply `-f overrides.yaml` to override them. Check for pinned tags, including `global.imageTag` and component tags. To resume tracking chart versions, clear the relevant tag with an empty string.

With `--apply`, the script saves configuration under a private `~/agentteams-backup-*` directory (contains secrets), validates and applies only AgentTeams CRDs, then upgrades Helm from the same package. It updates the default Manager only if its runtime is unchanged and its image matches the previous Helm default. It evicts outdated local Worker Pods one by one, waiting for the expected image and readiness. Workers with explicit images, sleeping or stopped Workers, and external agents are skipped. Unpinned sleeping Workers use the new defaults on next start.

On failure, stop dispatch until you inspect the release and Pods. To retry a partial upgrade, pass `--previous /path/to/original-backup` with the same target and overrides. Helm rollback alone cannot revert CRDs or Manager edits. Review the saved configuration before restoring anything. Verify a Matrix exchange and a task before resuming dispatch.

## 13. Uninstall

Uninstalling stops AgentTeams and may clean up Managers, Workers, Matrix users, and Agent data in object storage. Back up data and confirm your retention plan for PVCs, object storage, and CRs first.

Normal uninstall:

```bash
helm uninstall agentteams -n agentteams-system
```

By default, a pre-delete hook removes Manager, Worker, Team, and Human CRs and waits for the Controller to process their finalizers before removing the Controller. Do not casually use `--no-hooks`.

Delete the Namespace only after confirming that its Secrets, PVCs, and other resources are no longer needed:

```bash
kubectl delete namespace agentteams-system
```

Helm does not delete the CRDs automatically. Run the following only after confirming that no other AgentTeams release or custom resource in the cluster needs them:

```bash
kubectl delete crd \
  managers.agentteams.io \
  workers.agentteams.io \
  teams.agentteams.io \
  humans.agentteams.io
```

## 14. Troubleshooting

### Installation is stuck at LLM preflight

Check the API key, provider, model name, and Base URL, and confirm that cluster Pods can reach the model service. Helm may quickly clean up a failed hook Job. Use `helm install --debug` to inspect the output, or temporarily set `preflight.llm.strict=false` to collect more runtime logs.

### A Pod remains `Pending`

```bash
kubectl describe pod <pod-name> -n agentteams-system
kubectl get events -n agentteams-system --sort-by=.lastTimestamp
kubectl get pvc -n agentteams-system
```

Check node resources, the default StorageClass, PVC binding, taints, and scheduling constraints.

### A Pod is in `ImagePullBackOff`

Confirm that nodes can reach the registry, the image tag exists, the CPU architecture matches, and private registries have `imagePullSecrets`. When switching to the QwenPaw Manager, verify that both the runtime and Manager image match.

If a source installation reports that an image such as `agentteams-controller:v<Chart.appVersion>` does not exist, inspect the rendered images and temporarily override the tag with one that exists:

```bash
helm template agentteams ./helm/agentteams \
  -n agentteams-system \
  -f agentteams-values.yaml \
  | grep 'image:' | sort -u

helm upgrade --install agentteams ./helm/agentteams \
  -n agentteams-system \
  --create-namespace \
  -f agentteams-values.yaml \
  --set global.imageTag=latest \
  --wait \
  --timeout 15m
```

Replace `latest` with a fixed version after validation succeeds.

### Helm prints a Higress values type warning

The current dependency combination can print a warning similar to `destination for higress-core.controller.image is a table`. If the Helm release reaches `deployed` and the Higress Controller and Gateway Pods are Ready, this warning does not block the deployment by itself. Record it and recheck values compatibility when upgrading the Higress subchart.

### Dashboard opens but cannot log in or connect to Matrix

Confirm that `gateway.publicURL` matches the browser origin and that `/_matrix/client/versions` works. For an Ingress, also check WebSocket support, long-lived connections, request-body limits, and timeouts.

### The Manager CR exists but its Pod is not ready

```bash
kubectl describe manager default -n agentteams-system
kubectl get events -n agentteams-system --sort-by=.lastTimestamp
kubectl logs -n agentteams-system deployment/agentteams-controller --tail=200
```

If the Manager Pod exists, inspect its describe output and logs. Common causes include a model service that remains inaccessible after a non-strict preflight, a runtime/image mismatch, insufficient resources, or initialization dependencies that are not ready.

### A Running Worker does not reply in a group room

First confirm that the message actually mentions the Worker instead of containing ordinary text that only looks like a mention. A full Matrix ID looks like `@e2e-worker:<matrix-domain>`, and the event must contain the same user in `m.mentions.user_ids`. Select the Worker from the member list in Element, or ask the Manager to assign the task with its built-in Matrix message tool.

Then inspect the Worker logs:

```bash
kubectl logs -n agentteams-system \
  -l agentteams.io/role=standalone \
  --tail=200 \
  | grep -E 'matrix-auto-reply|resolveAgentRoute|embedded run start|error'
```

- `matrix-auto-reply skipping room message` usually means that the event has no valid mention or that the sender is not allowed.
- `resolveAgentRoute` without `embedded run start` means you should inspect the full Matrix ID, `m.mentions`, and `groupAllowFrom`.
- `embedded run start` means the message reached the model path; continue with model errors, tool calls, and Matrix send logs.

See the [FAQ](../troubleshooting/faq.md) for more help.
