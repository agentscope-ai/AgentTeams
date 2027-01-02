# Kubernetes 部署指南

[Worker 工具、缓存与项目目录](../worker-storage.md)

[English](../../../usage/deployment/kubernetes.md) | 中文

本指南介绍如何使用官方 Helm Chart 在 Kubernetes 中创建和维护 AgentTeams 实例，包括集群准备、模型服务、Manager 与 Worker runtime、镜像、持久化、访问入口以及升级和卸载选项。

如果只是第一次体验 AgentTeams，建议先使用[快速入门](../../quickstart.md)中的本地部署。Kubernetes 部署更适合团队共享、长期运行和生产环境。

## 1. 部署后会创建什么

默认配置会在 Kubernetes 中部署一套自包含的 AgentTeams 实例：

| 组件 | 默认形态 | 作用 |
|---|---|---|
| Higress | Helm 子 Chart | 模型与 API 网关，同时承载 Web、Matrix 等入口路由 |
| Tuwunel | StatefulSet + PVC | Matrix Homeserver |
| MinIO | StatefulSet + PVC | Agent 配置、工作空间和共享文件存储 |
| Dashboard | Deployment | 通过 Higress 提供的默认 Web 客户端 |
| AgentTeams Controller | Deployment | 管理 Manager、Worker、Team 和 Human CR |
| Manager | 由 `Manager` CR 创建的 Pod | 接收用户目标并编排 Worker |
| Worker | 按需创建的 Pod | 执行具体任务；安装时不会预先创建 |

Kubernetes 模式不会把这些组件塞进同一个容器。基础设施、Manager 和每个 Worker 都是独立工作负载，Controller 通过 CRD 管理它们的生命周期。

## 2. 前置条件

安装前确认：

- Kubernetes 1.24 或更高版本。
- Helm 3.7 或更高版本。
- 当前 `kubectl` context 指向目标集群，并拥有创建 Namespace、CRD、ClusterRole、StatefulSet、Deployment、Job 和 Secret 的权限。
- 集群节点可以拉取所选镜像，并能访问模型服务。
- 使用默认 Tuwunel 和 MinIO 时，集群存在默认 StorageClass，或已经准备好可用的 StorageClass 名称。
- 如需模型推理，准备模型服务 API Key、模型名，以及自定义 OpenAI 兼容服务所需的 Base URL。

先执行以下命令检查环境：

```bash
kubectl version
kubectl cluster-info
kubectl get storageclass
helm version
```

建议至少为首次体验准备 4 核 CPU、8 GiB 内存和 20 GiB 可动态分配存储。实际资源需求取决于 Worker 数量、runtime 和任务类型；并行 Worker、浏览器自动化或构建任务通常需要更多资源。

### 在阿里云 ACS 上首次安装

先启用集群 DNS（如托管 CoreDNS），并从集群内验证 `kubernetes.default.svc.cluster.local` 可以解析。仅使用 VPC DNS 时，Pod 可能已启动，但 Controller 无法找到 MinIO 和 Matrix。在已有集群上补装 DNS 后，检查旧 Pod 的 `/etc/resolv.conf`，按需滚动重建受影响的工作负载。

如果没有默认存储类，请先执行 `kubectl get sc alicloud-disk-topology-alltype`。该存储类可用时，可在下方源码安装命令的自定义 values 参数前加上 `-f helm/agentteams/values-aliyun.yaml`。示例为 Matrix 和 MinIO 分别申请 20 GiB 和 40 GiB，并显式设置 Higress 容器资源，网关保持 ClusterIP。请根据负载调整。不要用该示例直接替换已有 StatefulSet 的卷模板。

## 3. 先确定部署方案

### 3.1 基础设施组合

当前 Chart 支持以下组合：

| 能力 | 推荐默认值 | 可选组合 |
|---|---|---|
| Matrix | `tuwunel` + `managed` | `tuwunel` + `existing` |
| Gateway | `higress` + `managed` | `ai-gateway` + `existing` |
| Storage | `minio` + `managed` | `oss` + `existing`；`s3` + `existing`（外部 S3/RustFS）；`s3` + `engine=rustfs`（chart 托管 RustFS） |

第一次部署建议全部使用默认的托管组合。外部 AI Gateway 或 OSS 需要额外部署 `credentialProvider` sidecar，用于签发受限的临时凭证；它不是一个只填写外部地址即可完成的通用接入模式。

以下组合会在 Helm 渲染阶段直接报错：

- `matrix.provider` 不是 `tuwunel`，或者 `matrix.mode` 不在 `managed`、`existing` 之中。
- `gateway.provider=higress` 与非 `managed` 模式组合。
- `gateway.provider=ai-gateway` 与非 `existing` 模式组合。
- `storage.provider=minio` 与非 `managed` 模式组合。
- `storage.provider=oss` 与非 `existing` 模式组合。
- `storage.provider=s3` 在 `storage.engine=external`（默认）下与非 `existing` 模式组合。
- `storage.engine=rustfs` 与 `storage.mode=existing` 组合。
- `storage.engine=rustfs` 且设置了 `storage.s3.endpoint`（chart 托管 RustFS 使用集群内端点）。
- 使用 AI Gateway 或 OSS，却没有启用并配置 `credentialProvider`。

#### 接入已有的 Tuwunel

全新安装 AgentTeams 时，可以接入一个专供本次部署使用的 Tuwunel 实例。在 Tuwunel 中启用带注册令牌的注册方式，并使用已有的 Matrix 管理员账号。将以下配置加入 values 文件：

```yaml
matrix:
  provider: tuwunel
  mode: existing
  internalURL: https://matrix-api.example.com
  serverName: matrix.example.com
  appservice:
    enabled: false
credentials:
  adminUser: "<已有 Matrix 管理员的用户名>"
  adminPassword: "<已有 Matrix 管理员的密码>"
  registrationToken: "<Tuwunel 注册令牌>"
```

`internalURL` 填 Controller、Worker 和 Chart 托管的 Higress 都能访问的 HTTP(S) 地址。`serverName` 填 Tuwunel 配置的 Matrix 服务器名，也就是用户 ID 的后缀，它可以和访问地址的主机名不同。此模式下 Chart 不会创建 Tuwunel StatefulSet 或 Service。Controller 通过注册令牌和密码管理账号。

### 3.2 访问方式

安装前必须确定 `gateway.publicURL`：

| 场景 | 示例值 | 说明 |
|---|---|---|
| 本机临时访问 | `http://localhost:18080` | 配合 `kubectl port-forward`；命令停止后不可访问 |
| 团队内网 | `https://agentteams.example.internal` | 通过内网 Ingress 或 LoadBalancer 暴露 |
| 公网访问 | `https://agentteams.example.com` | 必须配置可信 TLS 证书和访问控制 |

该值会写入 Dashboard 和 Matrix 相关配置，必须与用户实际打开的 Origin 完全一致。正式共享实例应先规划好域名和 HTTPS，避免安装后更换地址造成客户端连接异常。

### 3.3 Manager runtime

当前源码 Chart 和 Manager CRD 支持 `openclaw`、`qwenpaw`、`hermes`、`deepseek-harness` 和 `openhuman`。Chart 默认 QwenPaw；本地安装器推荐 QwenPaw，并提供 OpenClaw 选项。`copaw` 是旧 Manager 配置映射到 QwenPaw 的兼容别名。Codex 用于 Worker，Manager CRD 不接受它。

Manager、Leader 和 Worker 复用所选 Harness 镜像。`manager.image.repository` 留空时，Chart 自动从 `worker.defaultImage` 选择对应镜像；只有自定义镜像时才需要覆盖：

```yaml
manager:
  runtime: qwenpaw
```

例如，QwenPaw 使用 `agentteams-harness-qwenpaw`，OpenClaw 使用 `agentteams-harness-openclaw`。显式覆盖的镜像必须与 runtime 匹配。Core v1.2.7 不再发布专用 Manager 镜像。

### 3.4 默认 Worker runtime

`worker.defaultRuntime` 决定新 Worker 的默认运行时，单个 `Worker.spec.runtime` 可覆盖它。

| runtime | 默认镜像配置项 | 说明 |
|---|---|---|
| `openclaw` | `worker.defaultImage.openclaw` | 兼容镜像，固定为 v1.2.8 |
| `qwenpaw` | `worker.defaultImage.qwenpaw` | 本地安装器默认值 |
| `hermes` | `worker.defaultImage.hermes` | Python Harness |
| `deepseek-harness` | `worker.defaultImage.deepseekHarness` | 实验性 headless Harness；启动时拒绝 Matrix E2EE |
| `openhuman` | `worker.defaultImage.openhuman` | 原生 Matrix 的 Rust Harness |
| `codex` | `worker.defaultImage.codex` | 独立维护的 Codex Harness |
| `copaw` | `worker.defaultImage.copaw` | 仅供旧部署使用，必须同时固定旧镜像仓库和 tag |

当前 Worker CRD 接受以上七个值。六种现行 Harness 镜像均发布 Core `v1.2.7` 标签。DeepSeek 和 Codex 在 Chart 中有显式 tag，选择其他镜像集时需单独覆盖对应 `tag`。CoPaw 不再发布新镜像，也没有默认镜像仓库。

## 4. 配置模型服务

Helm Chart 使用 `credentials.*` 配置默认模型服务：

| 配置项 | 默认值 | 意义 | 示例 |
|---|---|---|---|
| `credentials.llmApiKey` | 无 | 可选，启用预检时必填 | `sk-...` |
| `credentials.llmProvider` | `openai-compat` | 网关采用的模型服务类型 | `openai-compat`、`qwen` |
| `credentials.defaultModel` | `gpt-5.4` | Manager 和未显式指定模型的 Worker 使用的模型名 | `gpt-5.4`、`qwen3.5-plus` |
| `credentials.llmBaseUrl` | 空 | OpenAI 兼容 API 的 Base URL；官方 OpenAI 或已有 provider 默认地址可留空 | `https://api.deepseek.com/v1` |

`llmBaseUrl` 应填写 API 根路径，不要填写具体的 `/chat/completions` 接口。模型名必须是该服务端真实接受的标识。

### OpenAI 官方 API

```yaml
credentials:
  llmApiKey: "<your-openai-api-key>"
  llmProvider: openai-compat
  defaultModel: gpt-5.4
  llmBaseUrl: ""
```

### 自定义 OpenAI 兼容服务

```yaml
credentials:
  llmApiKey: "<your-provider-api-key>"
  llmProvider: openai-compat
  defaultModel: your-model-name
  llmBaseUrl: https://your-provider.example.com/v1
```

模型连接描述是可选的展示信息。Controller 使用单个 `agentteams-model-connection-metadata`
ConfigMap，在 `descriptions.json` 中保存连接 ID 到描述的映射，供 Dashboard 和 Manager 共用。
迁移安装时如需保留描述，请一并保留此 ConfigMap。不要在描述中填写凭据。

内网模型的连接测试可在 Dashboard **模型 → 内网白名单** 中动态放行，仅管理员可修改。
Controller 将策略保存到当前 namespace 的 `agentteams-model-probe-policy` ConfigMap，新增或移除后，后续测试立即生效，无需重启。
读取使用 API Server 的最新配置，避免 informer 缓存延迟；迁移安装时请保留这个 ConfigMap。

首次保存前，沿用 `MODEL_PROBE_ALLOW_HOSTS` 和 `MODEL_PROBE_ALLOW_PRIVATE_NETWORK` 的旧默认值；
保存后，持久化配置覆盖这两个环境变量，空列表和关闭内网全量放行也会生效。
高级选项保留原有的允许所有内网地址模式；普通主机条目仅填写主机名或 IP，不含协议、端口、路径、通配符或 CIDR。
此配置只控制 Controller 的模型连接测试，不控制 Chart 安装前探测或 Worker 运行时健康检查。

模型测试被规则拦截后，Dashboard 可弹窗确认加入实际被拦截的主机，保存到最新配置后重试当前模型。
拦截响应提供 `code: model_probe_host_not_allowed` 和 `host`，主机来自 Controller 最终解析的模型地址；
使用已保存连接时，不会用浏览器传入的覆盖地址替代它。

管理员也可通过 `GET` / `PUT /api/v1/gateway/model-probe-policy` 管理策略。PUT 使用
`{"allowedHosts":["172.16.50.89"],"allowPrivateNetwork":false,"revision":"<GET 返回值>"}`
整体替换；首次保存前 GET 的 revision 为空字符串。并发修改返回 409，需重新读取后再保存；
配置不可用或损坏时返回 503，不会回退到更宽泛的环境变量权限。

### 通义千问

```yaml
credentials:
  llmApiKey: "<your-qwen-api-key>"
  llmProvider: qwen
  defaultModel: qwen3.5-plus
```

默认跳过模型预检。可先安装再通过 Dashboard 配置模型。若要在安装和升级前强制验证模型，使用以下配置。

```yaml
preflight:
  llm:
    enabled: true
    strict: true
    timeoutSeconds: 30
    retries: 2
    activeDeadlineSeconds: 120
```

- `enabled`：是否执行探测。
- `strict`：探测失败时是否阻止安装或升级。
- `timeoutSeconds`：单次请求超时。
- `retries`：网络错误、限流或服务端错误的重试次数。
- `activeDeadlineSeconds`：整个探测 Job 的最长运行时间。

生产环境建议保留严格探测。只有在集群暂时无法访问模型服务、并且计划安装后再完成网络配置时，才临时设置 `strict: false` 或关闭探测。

## 5. 编写 values 文件

与在命令行中传入大量 `--set` 相比，values 文件更容易审查、复用和升级。下面是一份使用默认托管基础设施、QwenPaw Manager 和 QwenPaw Worker 的示例：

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

将包含密钥的文件限制为仅当前用户可读：

```bash
chmod 600 agentteams-values.yaml
```

不要把真实密钥提交到 Git。生产环境可以结合 Secret 管理工具生成或注入 values；启用预检时， `credentials.llmApiKey` 都必须在 Helm 渲染时可用。

首次安装时，`credentials.adminPassword` 留空会由 Chart 生成密码。保留数据升级时，Controller 会校验旧 `runtime-env` 中的密码并迁入 `*-admin-credentials` Secret。后续以该 Secret 中的凭据为准。

### 选择对象存储后端

默认是内置 MinIO。下面三个完整预设覆盖当前支持的后端；渲染前请把 `<...>` 占位符替换为自己的值。

预设 1 — 默认内置 MinIO（当前默认）：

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

预设 2 — chart 托管 RustFS（单节点，镜像随发布 pin）：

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

预设 3 — 已有的外部 S3/RustFS（自行运维）：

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

预设 3 中 chart 不配置任何 PVC：外部服务的持久化、备份与保留由运维方负责。接入前的最小检查清单——bucket 已存在且凭据可管理用户与策略（controller 通过 MinIO 兼容管理 API 创建 per-worker IAM）；bucket 版本化/生命周期规则已配置；跨副本读一致性已确认；凭据有轮换计划。

两个需要注意的边界：

- **本地（embedded）安装固定使用内置 MinIO。** 本 PR 只覆盖 Helm chart。本地安装器今天没有 RustFS 或外部 S3 选项；本地外部 S3 由 #1464（open）承接，本地 RustFS 选择流程为提议中的后续 PR（见设计文档[本地安装器边界](../../design/storage-external-s3-backend.md#local-installer-boundary)）。本 PR 不使本地安装可选 RustFS。
- **存量切换不是数据迁移。** 预设选择的是全新安装部署什么——见下方[新装选择与存量后端切换](#新装选择与存量后端切换)。

#### 新装选择与存量后端切换

上面的预设定义的是**全新安装**部署什么。对已运行的安装修改 `storage.provider`（或 `storage.engine`）**不是数据迁移**：对象仍留在旧后端，新后端从空开始，切换窗口内读写会中断。要切换就先冻结安装、再在冻结期间做全量复制（若无法为整个复制过程保持冻结，则下文的最终追平为必需）：

1. 停写（冻结）：停**全部**写者——缩容 Worker（维护窗口）**并且**停 manager 文件同步（它将 `/root/manager-workspace/` mirror 到 `<prefix>manager/`）；记录冻结开始时间。
2. 把每个 bucket 全量复制到新后端（`mc mirror`，逐 bucket 执行），并记录基线（每 bucket 的对象数 + 总大小）。
3. 在新后端重放 IAM：重建 per-worker 用户与策略（精确的 `mc admin` 命令见下方链接的 runbook）。
4. 切换（cutover）：修改 values（`storage.provider` / `storage.engine`、endpoint、凭据）并执行 `helm upgrade`。
5. 验证：controller 日志显示新 provider，一个 Worker 通过新后端完成一次文件读写，且每 bucket 的对象数/总大小与基线一致。
6. 旧后端保留（停服、数据留存）作为回滚窗口，度过后再退役。

若无法为全量复制全程维持冻结：可在冻结前先做一次全量复制，但**停写之后、切换之前必须重跑一次复制做最终追平，并与冻结后的源对账**——首次复制到停写之间新建/更新的对象只能靠这次最终追平保留。

包含对账与目标端已写入后回滚的完整操作指南，见存储后端设计文档的[Migrating an embedded MinIO deployment to an external backend](../../design/storage-external-s3-backend.md#migrating-an-embedded-minio-deployment-to-an-external-backend)一节。

## 6. 安装 AgentTeams

### 6.1 使用官方 Helm 仓库

```bash
helm repo add agentteams https://agentteams.cloud/helm-charts
helm repo update agentteams
helm show values agentteams/agentteams
```

安装或幂等更新实例：

```bash
helm upgrade --install agentteams agentteams/agentteams \
  --namespace agentteams-system \
  --create-namespace \
  --values agentteams-values.yaml \
  --render-subchart-notes \
  --wait \
  --timeout 15m
```

`agentteams` 是 Helm Release 名称，`agentteams-system` 是 Namespace。可以更换名称，但后续所有命令必须保持一致。

### 6.2 从源码安装当前 Chart

需要验证仓库中的未发布 Chart 时，在项目根目录执行：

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

Chart 默认把 `appVersion` 转换成带 `v` 前缀的镜像 tag；当前仓库中的 `appVersion: 1.1.1` 会解析为 `v1.1.1`。由于该值可能与 AgentTeams 最新发布版本不同，验证当前源码时应像上面的命令一样显式设置 `global.imageTag=latest`；生产环境则应设置为已经确认存在、且与目标部署版本匹配的固定 tag，避免依赖 Chart 的隐式默认值或使用可变标签。

安装前可以先检查渲染后的实际镜像：

```bash
helm template agentteams ./helm/agentteams \
  --namespace agentteams-system \
  --values agentteams-values.yaml \
  --set global.imageTag=latest \
  | grep 'image:' | sort -u
```

## 7. 验证安装

不要只以 `helm install` 返回成功作为验收标准。建议依次确认模型预检、基础组件、Manager、Worker 和 Matrix 消息链路。

### 7.1 确认 Helm、Pod 和存储状态

```bash
helm status agentteams -n agentteams-system
kubectl get pods -n agentteams-system
kubectl get pvc -n agentteams-system
kubectl wait --for=condition=Ready pod --all \
  -n agentteams-system \
  --timeout=15m
```

预期 Helm 状态为 `deployed`，基础组件 Pod 全部为 `Running` 且 Ready，Tuwunel 和 MinIO PVC 为 `Bound`。Worker 按需创建，因此首次安装后没有 Worker Pod 是正常现象。

### 7.2 确认模型预检通过

可选的 LLM preflight 是 Helm 的 pre-install/pre-upgrade hook。严格模式下，只有模型 API Key、Base URL、provider 和模型名均可用，Helm 才会继续安装正式组件。

成功的 hook Job 会被自动删除，因此安装完成后可能无法再通过 `kubectl get job` 找到它。需要保留排查信息时，为安装命令增加 `--debug`，并在执行期间观察：

```bash
kubectl get job,pod -n agentteams-system \
  -l app.kubernetes.io/component=llm-preflight
```

如果安装停留在 preflight，另开终端查找实际 Job/Pod 名称并读取日志：

```bash
kubectl get job,pod -n agentteams-system
kubectl logs -n agentteams-system job/agentteams-llm-preflight
```

Release 名称不是 `agentteams` 时，Job 名称也会随之变化。

### 7.3 确认 Manager 就绪

默认 Manager 由 Controller 创建，不是 Helm 中的静态 Deployment。继续检查 CR 和对应 Pod：

```bash
kubectl get managers.agentteams.io -n agentteams-system
kubectl describe manager default -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=manager
```

如果初始化较慢，查看 Controller 日志：

```bash
kubectl logs -n agentteams-system deployment/agentteams-controller --tail=200
```

Release 名称不是 `agentteams` 时，Controller Deployment 名称通常也会变化。先通过 `kubectl get deployment -n agentteams-system` 确认实际名称。

Manager CR 的 `PHASE` 应为 `Running`。如果 Manager Pod 已经 Ready，还应登录 Dashboard 向 Manager 发送一条短消息，确认它能实际调用模型并返回内容；仅有 Pod Ready 不能证明模型推理链路可用。

### 7.4 创建 Worker 并完成消息闭环

登录 Dashboard 后，请 Manager 创建一个验收 Worker：

```text
请创建一个名为 e2e-worker 的 Worker，使用默认模型和 openclaw runtime；创建完成后简洁汇报状态。
```

确认 CR 和 Pod 就绪：

```bash
kubectl get workers.agentteams.io -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=standalone
```

然后继续让 Manager 向 Worker 分配一个最小任务：

```text
请在 e2e-worker 的 Worker Room 中 @mention 它，要求它只回复：K8S_E2E_OK；收到结果后向我汇报。
```

Worker 群聊默认启用 `requireMention`。消息必须在 Matrix 事件中包含完整 Worker ID 对应的 `m.mentions`；只在正文中手工输入 `@e2e-worker`、没有完整 Matrix 域名，或客户端没有生成 mention 元数据，都会被 Worker 忽略。通过 Manager 分派任务，或在 Element 中从成员列表选择 Worker 完成 @mention，可以避免发送成普通文本。

需要从日志确认消息是否已经进入模型时执行：

```bash
kubectl logs -n agentteams-system \
  -l agentteams.io/role=standalone \
  --tail=200 \
  | grep -E 'resolveAgentRoute|embedded run start|model='
```

看到 `embedded run start` 和期望的模型名，表示 Matrix → Worker → 模型链路已经启动；最终还应以 Worker 在房间中返回结果、Manager 收到并汇报为完整验收标准。

## 8. 访问 Dashboard

使用内置 Higress 时，默认通过 `/dashboard/` 访问 Dashboard。升级旧版前请先验证新入口，迁移原有 Element Web 用户并清理旧的 `element-web` 根路由，再显式设置 `elementWeb.enabled=false` 确认迁移。旧的预览镜像需要指定 `dashboard.image.tag=v1.3.2-preview-unified`。

### 8.1 临时端口转发

当 `gateway.publicURL` 为 `http://localhost:18080` 时执行：

```bash
kubectl port-forward -n agentteams-system svc/higress-gateway 18080:80
```

然后打开 `http://localhost:18080/dashboard/`。默认用户名来自 `credentials.adminUser`，默认是 `admin`。

如果安装时没有设置管理员密码，可以读取自动生成的值：

```bash
kubectl get secret agentteams-controller-admin-credentials \
  -n agentteams-system \
  -o go-template='{{index .data "password" | base64decode}}{{"\n"}}'
```

Secret 名称取决于 Release 名称。无法找到时，先执行：

```bash
kubectl get secret -n agentteams-system
```

### 8.2 使用 Ingress 提供团队访问

正式环境应使用 HTTPS。以下示例假设集群使用 NGINX Ingress，并已经存在 `agentteams-tls` TLS Secret：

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

同时把 values 中的地址设置为相同 Origin：

```yaml
gateway:
  publicURL: https://agentteams.example.com
```

更新 Release 后验证 Web 与 Matrix 路由：

```bash
curl -fsSI https://agentteams.example.com/
curl -fsS https://agentteams.example.com/_matrix/client/versions
```

只需要对外暴露 Higress Gateway。Controller API、Tuwunel、MinIO 和 Higress Console 默认应保持集群内访问；如需暴露，应另外配置身份认证、TLS 和网络策略。

## 9. 创建第一个 Worker

推荐登录 Dashboard 后直接告诉 Manager：

```text
请创建一个名为 alice 的开发 Worker，使用默认模型和 runtime。
```

Manager 会通过 Controller 创建 `Worker` CR、Matrix 身份、权限和 Pod。检查状态：

```bash
kubectl get workers.agentteams.io -n agentteams-system
kubectl get pods -n agentteams-system -l agentteams.io/role=standalone
```

熟悉 CRD 后，也可以直接应用 YAML：

直接提交 Worker 时，`agentteams.io/controller` 必须匹配目标 Controller 的 `AGENTTEAMS_CONTROLLER_NAME`。以下示例使用默认 Release 名 `agentteams`。如果自定义了 Release 名，请检查目标 Deployment 中的环境变量。缺少此标签时 Kubernetes 仍会保存 Worker，但 Controller 不会创建 Pod。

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
  identity: 开发工程师，负责编码、测试和代码审查
```

```bash
kubectl apply -f worker-alice.yaml
```

更多字段参见[声明式资源管理](../resource-management.md)和 [Worker 指南](../worker-guide.md)。

## 10. 常用配置选项

### 镜像与版本

| 配置项 | 作用 |
|---|---|
| `global.imageTag` | 未单独指定 tag 的 AgentTeams 组件使用的统一版本；默认取 Chart `appVersion` |
| `controller.image.*` | Controller 镜像仓库、tag 和拉取策略 |
| `manager.image.*` | Manager 镜像仓库和 tag |
| `worker.defaultImage.<runtime>.*` | 各 Worker runtime 的默认镜像 |
| `imagePullSecrets` | 私有镜像仓库拉取凭证 |

`global.imageRegistry` 会传递给使用该全局值的子 Chart，但当前 AgentTeams Controller、Manager 和 Worker 使用各自的完整 `repository`。切换地域或私有镜像仓库时，应检查并覆盖所有相关 `*.image.repository`，不要假设只改一个全局值就会重写全部镜像地址。

`global.imageTag` 为空时会解析为 `v<Chart.appVersion>`。该标签必须同时存在于 Controller、Manager 和默认 Worker 的镜像仓库中；LLM preflight 也复用 Controller 镜像，因此缺失的 Controller tag 会在正式组件创建前表现为 preflight `ImagePullBackOff`。源码验收可以暂时使用 `latest`，生产环境应固定到已发布且经过验证的版本。

### 持久化

| 配置项 | 默认值 | 说明 |
|---|---|---|
| `matrix.tuwunel.persistence.enabled` | `true` | 是否持久化 Matrix 数据 |
| `matrix.tuwunel.persistence.size` | `10Gi` | Tuwunel PVC 容量 |
| `matrix.tuwunel.persistence.storageClassName` | 空 | 空值使用默认 StorageClass |
| `storage.minio.persistence.enabled` | `true` | 是否持久化 MinIO 数据 |
| `storage.minio.persistence.size` | `10Gi` | MinIO PVC 容量 |
| `storage.minio.persistence.storageClassName` | 空 | 空值使用默认 StorageClass |

生产环境不要关闭持久化。升级前应确认 StorageClass 的扩容能力和备份策略；删除 Namespace 通常也会删除其中的 PVC。

### 资源

可以分别设置：

- `controller.resources`
- `manager.resources`
- `worker.resources`
- `matrix.tuwunel.resources`
- `storage.minio.resources`
- `dashboard.resources`
- `credentialProvider.resources`
- `preflight.llm.resources`

`worker.resources` 是没有在 `Worker.spec.resources` 中显式指定资源时的默认值。为构建、大型仓库或浏览器任务创建 Worker 时，应按任务提高 CPU 和内存限制。

### Controller 与监控

- `controller.replicaCount`：Controller 副本数；提高副本数时依赖 leader election 保证协调一致。
- `controller.metrics.enabled`：是否暴露指标 Service。
- `controller.metrics.serviceMonitor.enabled`：集群已安装 Prometheus Operator 时创建 ServiceMonitor。
- `cms.enabled`：启用阿里云 CMS/ARMS 可观测集成；还需填写 endpoint、license key、project 和 workspace。
- `dashboard.enabled`：是否部署默认 Web 客户端。关闭后需要准备其他 Matrix 客户端入口。

## 11. 外部 AI Gateway 与 OSS

该模式面向已经具备阿里云 AI Gateway、OSS 和企业凭证签发服务的环境。最小结构如下：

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

`credentialProvider` 镜像没有通用默认值。它必须实现 AgentTeams 所需的临时凭证 API，并按照企业环境配置 RAM 角色、权限边界和身份来源。如果没有这样的服务，请继续使用默认 Higress + MinIO 模式。

## 12. 升级

使用 Higress 的部署可在 Dashboard 的管理员头像菜单中修改密码。新密码由 Controller 保存至本次部署的 Kubernetes Secret，后续 Helm 升级会沿用已完成的改密结果。迁移部署时，请随 Matrix 和 Higress 数据一起迁移该凭据 Secret。

已通过 Helm 安装的实例可在源码根目录运行[升级脚本](../../../../install/k8s_upgrade.py)。仅执行 `helm upgrade` 会遗漏已有 CRD 和部分 Agent 镜像。脚本适用于稳定版 Chart、集群内 K8s 后端及组件与 Release 位于同一命名空间的部署。

1. 用 `kubectl config current-context` 确认目标集群，检查 `https://agentteams.cloud/helm-charts` 仓库和权限。需要能更新集群级 CRD、读取 Agent、修改默认 Manager、驱逐 Pod。多个实例共享 CRD 时，先确认各实例兼容。
2. 备份 Matrix 和对象存储，暂停派单并等待任务结束。脚本检测到 Worker 上报运行中任务时会停止，部分运行时不提供此状态。
3. 准备 Python 3.9+、PyYAML 6、Helm 3 和 kubectl。将 `VERSION` 设为已发布的 Chart 版本号（不带 `v`）。先预览，确认集群、CRD 和目标镜像后再执行最后一行。

```bash
python3 install/k8s_upgrade.py --version "$VERSION"
python3 install/k8s_upgrade.py --version "$VERSION" --apply
```

非默认部署可加 `-n 命名空间 --release 实例名`。脚本在新版 Chart 默认值上合并原 Release 保存的用户配置，再应用可选的 `-f overrides.yaml`。注意检查 `global.imageTag` 和各组件固定的 tag。如果希望恢复跟随 Chart 版本，可在覆盖文件中将相应 tag 设为空字符串。

加上 `--apply` 后，脚本将配置备份到仅当前用户可访问的 `~/agentteams-backup-*` 目录（含敏感信息），校验并更新 AgentTeams 自身的 CRD，然后用同一个包升级 Helm。仅当默认 Manager 的运行时不变且镜像与原 Helm 默认值一致时才会更新它。脚本逐个驱逐镜像过期的本地 Worker Pod，等待目标镜像就绪后继续。已指定镜像、休眠、停止及外部托管的 Worker 会跳过。未指定镜像的休眠 Worker 下次启动时使用新的默认镜像。

失败后请暂停派单，检查 Release 和 Pod。使用相同目标版本及覆盖文件，加 `--previous 原备份目录` 可重试部分完成的升级。Helm 回滚无法恢复 CRD 或 Manager 的修改，恢复前请核对备份。恢复派单前验证 Matrix 消息收发和一次任务执行。

## 13. 卸载

卸载会停止 AgentTeams，并可能清理 Manager、Worker、Matrix 用户和存储中的 Agent 数据。需要保留数据时，请先备份并确认 PVC、对象存储和 CR 的保留方案。

正常卸载：

```bash
helm uninstall agentteams -n agentteams-system
```

Chart 默认通过 pre-delete hook 先删除 Manager、Worker、Team 和 Human CR，等待 Controller 执行 finalizer 清理，再移除 Controller。不要随意使用 `--no-hooks`。

确认不再需要 Namespace 中的 Secret、PVC 和其他资源后，再删除 Namespace：

```bash
kubectl delete namespace agentteams-system
```

Helm 不会自动删除 CRD。只有确认集群中没有其他 AgentTeams Release 或需要保留的自定义资源时，才执行：

```bash
kubectl delete crd \
  managers.agentteams.io \
  workers.agentteams.io \
  teams.agentteams.io \
  humans.agentteams.io
```

## 14. 常见问题定位

### 安装停在 LLM preflight

检查 API Key、provider、模型名和 Base URL，并确认集群 Pod 可以访问模型服务。失败的 hook Job 可能很快被 Helm 清理，可先使用 `helm install --debug` 查看输出，或临时设置 `preflight.llm.strict=false` 收集更多运行时日志。

### Pod 一直是 `Pending`

```bash
kubectl describe pod <pod-name> -n agentteams-system
kubectl get events -n agentteams-system --sort-by=.lastTimestamp
kubectl get pvc -n agentteams-system
```

重点检查节点资源、默认 StorageClass、PVC 绑定、污点和调度约束。

### Pod 是 `ImagePullBackOff`

确认节点能访问镜像仓库、镜像 tag 存在、CPU 架构匹配，并为私有仓库配置 `imagePullSecrets`。切换 QwenPaw Manager 时同时检查 runtime 和 Manager 镜像是否匹配。

如果从源码安装时日志显示类似 `agentteams-controller:v<Chart.appVersion>` 不存在，先确认渲染结果，再临时覆盖为确实存在的 tag：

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

验证通过后把 `latest` 换成固定版本。

### Helm 输出 Higress values 类型警告

当前依赖组合可能输出类似 `destination for higress-core.controller.image is a table` 的警告。如果 Helm 最终状态为 `deployed`，并且 Higress Controller 与 Gateway Pod 均 Ready，该警告本身不阻塞部署；仍应记录警告，并在升级 Higress 子 Chart 时重新检查 values 兼容性。

### Dashboard 能打开但无法登录或连接 Matrix

确认 `gateway.publicURL` 与浏览器 Origin 一致，并验证 `/_matrix/client/versions`。如果使用 Ingress，还要检查 WebSocket、长连接、请求体大小和超时配置。

### Manager CR 存在但 Pod 没有就绪

```bash
kubectl describe manager default -n agentteams-system
kubectl get events -n agentteams-system --sort-by=.lastTimestamp
kubectl logs -n agentteams-system deployment/agentteams-controller --tail=200
```

如果 Manager Pod 已创建，再检查对应 Pod 的 describe 和 logs。常见原因包括模型探测虽然非严格通过但运行时仍不可访问、镜像与 runtime 不匹配、资源不足或初始化依赖尚未就绪。

### Worker 已经 Running 但不回复群聊消息

先确认消息真正 @mention 了 Worker，而不是只包含看起来像 mention 的普通文本。完整 Matrix ID 形如 `@e2e-worker:<matrix-domain>`，事件还必须包含对应的 `m.mentions.user_ids`。推荐在 Element 中从成员列表选择 Worker，或让 Manager 使用内置 Matrix 消息工具分派任务。

随后检查 Worker 日志：

```bash
kubectl logs -n agentteams-system \
  -l agentteams.io/role=standalone \
  --tail=200 \
  | grep -E 'matrix-auto-reply|resolveAgentRoute|embedded run start|error'
```

- 出现 `matrix-auto-reply skipping room message`：通常是消息没有有效 mention，或发送者不在允许列表。
- 只有 `resolveAgentRoute`、没有 `embedded run start`：检查完整 Matrix ID、`m.mentions` 和 `groupAllowFrom`。
- 已出现 `embedded run start`：消息已进入模型链路，继续检查模型错误、工具调用和 Matrix 发送日志。

更多问题参见 [FAQ](../troubleshooting/faq.md)。
