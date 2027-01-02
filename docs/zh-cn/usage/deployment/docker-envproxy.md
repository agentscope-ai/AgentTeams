# Docker 和 Kubernetes Worker 的私密环境变量

## 适用范围

Docker 和 Kubernetes Pod 后端通过安全输入 `agent-env` 保存的变量，在新建 Worker 时按原变量名投影随机占位符。Skill 沿用 `$API_KEY`、`os.environ["API_KEY"]` 等写法。普通 `spec.env`、平台运行凭证、订阅登录和其他后端保持原有行为。请勿把敏感值放入普通环境变量。

## 凭证授权

Worker 中读取变量只得到占位符。未使用占位符的请求无需凭证审批。代理在替换占位符之前向 Controller 查询授权。若使用私有服务别名，校验和展示的都是实际接收凭证的域名。未配置长期授权时，Dashboard 向已用 Matrix 身份登录的人类管理员弹出已有的操作审批卡片。关闭普通命令审批不会跳过此检查。

| 操作 | 结果 |
| --- | --- |
| 仅允许本次 | 只放行当前等待的请求，同一工具后续发起的轮询也要单独判断 |
| 始终允许此域名 | 记录当前 Worker UID、敏感变量名和完整 HTTPS 域名的关系，并放行本次请求。仅限 443，覆盖该域名下全部路径及方法，不含子域名 |
| 拒绝本次或超时 | 不替换、不发往上游，仍在等待的客户端收到 HTTP 403 |

卡片显示 Worker、变量名、域名、方法和路径，不包含查询串、请求体、请求头或凭证值。路径应避免放置敏感信息。请求最长等待 90 秒，客户端或工具本身可能更早超时。取消时关闭等待，不主动重放原请求。当前实现通过 Dashboard 每两秒查询 Controller 并弹出卡片，需要管理员打开 Dashboard。授权仅接受受信任 API 返回的申请 ID，拒绝模型生成的文本、机器人账号或服务账号直接审批。

在 Worker 环境变量页面的「凭证授权域名」中可预设、查看或撤销完整域名。输入主机名，例如 `api.example.com`。撤销影响后续请求，无法收回已发送到上游的凭证。授权属于同一 Worker 的同名变量，重启、切换 Harness、更换同名变量值后仍保留。改换用途时先撤销旧授权。删除后重建同名 Worker 的 UID 已变，不继承之前的权限。不同密钥单独校验，同一请求包含多把密钥时都必须通过。

**只授权可信域名。** 该域名上的服务可以存储、转发或变换密钥，也可以提供回显或转发接口。不可信 Skill 仍可使用已授权的 API 权限。代理只能尽量遮盖原样回显，无法撤销已发生的调用或保证不可信收件方保密。上游日志可能记录 URL 查询参数。应优先使用最小权限凭证和专用 API 域名。

## 独立授权文件

默认路径为 `/data/agentteams-controller/authorization/grants.json`，位于 Controller 的持久化数据卷，随 `AGENTTEAMS_DATA_DIR` 变化。目录权限 0700，文件权限 0600，版本校验后通过临时文件和原子重命名更新。仅支持单 Controller 写入。文件缺失视为无长期授权，损坏或读取失败时阻止密钥外发。待审批请求及单次允许只驻留内存。Worker CRD 与 Secret 不存授权关系。凭证本体继续由现有安全输入存储管理。

文件中一条授权的结构如下。

```json
{
  "subject": {"kind": "worker", "id": "worker-uid"},
  "action": "credential.send",
  "resource": {"kind": "agent-env", "id": "EXAMPLE_API_KEY"},
  "target": {"kind": "https-host", "id": "api.example.com"},
  "grantedBy": "@owner:example.com",
  "grantedAt": "2026-12-31T12:00:00Z"
}
```

凭证长期授权和托管 MCP 授权分别保留在 Controller 数据卷和对象存储中。托管 MCP 沿用 `mcp-servers/<服务名>.json` 和 Higress Consumer 授权。两者没有双写，也不互相授予权限。后续可以按[统一授权表设计和迁移演练](../../../design/worker-authorization.zh-CN.md)迁到同一张表。

## Kubernetes 升级与隔离

使用支持[原生 Sidecar](https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/) 的 Linux 集群，建议 Kubernetes 1.33 或更高版本。1.29 至 1.32 需启用 SidecarContainers。普通 Harness 通过一次性初始化容器配置 iptables，要求允许 NET_ADMIN 和 NET_RAW。启用 [Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/) Baseline 或 Restricted 的命名空间会拒绝此配置。升级前请在目标命名空间验证准入策略、镜像拉取、网络和资源配额。禁止主机网络、主机 PID、共享进程空间、hostPath 和特权容器。Worker 服务账号不得具有读取 Secret、创建 Pod 或进入代理容器的权限。

- 升级 Controller、Dashboard 和所用 Harness。Helm 默认使用与 Controller 相同的受信任镜像运行初始化程序和代理。自定义安装可以通过 `AGENTTEAMS_K8S_ENVPROXY_IMAGE` 指定包含该程序与 iptables 的受信任镜像。旧 Chart 未指定时，Controller 尝试从自身 Pod 的 controller 容器获取镜像。审批地址使用 `AGENTTEAMS_CONTROLLER_URL`，需允许代理访问内网 Controller。待审批队列保存在进程内，使用单 Controller 副本。
- 已有安全输入沿用原 Worker UID 和原 Secret 版本，不需要再次输入。Controller 等待已知活动结束后重建没有代理的旧 Pod。旧 Pod 在重建前仍可读取原值。普通 `spec.env` 按现有规则保留，不自动猜测哪些值是秘密。如有直接写入普通变量的密钥，应将其改由安全输入保存并考虑轮换。无安全输入的 Worker 不创建凭证代理。
- 同一个 Pod 内，只有代理挂载原始 Secret。Worker 只获得与该 Pod 绑定的占位符、公开的 CA 和必要的启动文件。Antigravity 需要支持项目 HTTPS 的新镜像，通过任务级通道访问代理，不安装全局流量规则。临时会话 Secret 归属 Pod，重建会更换占位符。挂载或审批验证失败时不会回退为明文注入。
- Kubernetes 的长期授权保存在命名空间内独立的 `<Controller 名>-authorization` Secret 的 `grants.json` 中。它使用和 Docker 一致的文档格式，通过资源版本检测并发修改。请保留该对象和原有安全输入。升级不会修改 MCP 绑定或扩展 Worker CRD。
- 验收时检查有私密变量的 Worker Pod 包含 `agentteams-envproxy` 且就绪。用测试密钥验证未授权请求被拦截、允许本次后下次仍需授权、授权域名外的请求须重新确认。避免在日志或工单中展示环境变量值。

## Docker 生命周期

- 只有配置了私密变量的 Worker 才创建独立的 `agentteams-envproxy-*` 容器。Controller 经 Docker archive API 向该容器写入权限为 `0400` 的配置。配置包含替换表和每次创建时生成的 CA 私钥。Docker 管理员、宿主机及 Controller 属于信任边界，禁止把 Docker socket 挂给 Worker。私密配置存在代理的可写层，不要导出、提交或备份运行中的代理容器。
- 两容器通过 [Docker 的容器网络模式](https://docs.docker.com/engine/network/#container-networks) 共用网络，PID 和文件系统独立。原有网络别名、额外主机记录和控制台端口由代理容器持有。代理初始化时用 `NET_ADMIN` 在专属网络命名空间配置 TCP 443 重定向，随后降至 UID 65532 并放弃能力。Worker 移除 `NET_ADMIN` 和 `NET_RAW`，无需安装代理。此模式需要支持 iptables、owner 匹配和 REDIRECT 的 Linux Docker 与自定义网络。
- Worker 只接收占位符和拼入公有 CA 的证书包。代理从自己的系统根证书校验上游。未就绪时不会启动 Worker 或回退为明文。检测到代理缺失时进入重建流程。删除或交接 Worker 时清理对应代理。暂停 Worker 时保留代理以便恢复。
- 旧的明文容器需要重建。更新后的 Controller 会等待使用中的 Worker 空闲再迁移，迁移前旧容器仍保留原有环境。轮换凭证会更新版本并触发重建。旧日志、历史导出及已泄露的密钥无法追溯清除。建议迁移后轮换密钥。此版本的临时根证书有效期一年，届满前应重建该 Worker。
- 默认从运行中的 Embedded Controller 镜像 ID 启动代理。常规构建要先更新 Controller 镜像，再用该版本构建 Embedded。运维人员可在 Controller 容器设置 `AGENTTEAMS_ENVPROXY_IMAGE_ID`，值必须是本地可信独立镜像的完整 `sha256:…` ID，由 `docker image inspect --format '{{.Id}}' IMAGE` 获取。镜像不存在或配置无效时创建失败。无需引入 OpenSandbox。更新 Dashboard 和 Controller 后再启用本功能。默认审批地址为 Controller 容器名的内部 8090 端口，自定义网络可用 Controller 环境变量 `AGENTTEAMS_ENV_APPROVAL_URL` 指定内网根地址。每个代理独立生成随机认证密钥，Controller 经 Docker socket 读取当前代理身份。请求和放行回执都绑定随机数并校验 HMAC。内网默认 HTTP 不加密请求元数据，只在可信 Docker 网络使用。未通过检查的旧代理会触发重建。

## Antigravity 与 Harness 切换

Antigravity 的项目命令有独立的网络命名空间，会清空父进程环境。需要同时更新 Docker Controller 和 Antigravity Harness 镜像。通过 `AGENTTEAMS_ANTIGRAVITY_IMAGE` 选择带 `io.agentteams.harness.envproxy=project-https-v1` 标签和对应运行代码的版本。只给旧镜像贴标签无法启用该功能。

1. Controller 保管 Worker 的私密变量引用，按目标镜像声明选择投影方式，不解析 Skill 或决定工具审批。切换时保留原 Worker UID 和私密变量版本，清理旧实例及代理，为新实例重新生成占位符和证书。新建同名 Worker 无权沿用原 UID 的凭证。订阅授权仍按目标 Harness 的要求单独完成。
2. 声明上述能力时，代理以 UID 65532 启动，移除全部 Linux capabilities，只监听共享网络命名空间的回环地址。此模式跳过全局 443 重定向。登录和模型连接继续使用原始 TLS。Controller 将随机占位符写到仅桥接进程可读的文件，登录账号和常驻工具进程的环境都没有这些变量。
3. 在 Worker 的已分配任务执行阶段，Harness 沿用原生 `execute_command` 审批策略。每条授权命令只读挂载当前分配且通过快照校验的 Skill 到 `/skills/<名称>`，为本次 Bash 和子进程设置原名占位符、证书包及 `HTTPS_PROXY`。命令结束后关闭通道。未配置私密变量时保持离线。独立的 `run_python` 仍然禁网，需联网的 Python 脚本通过原生项目命令执行。
4. 该沙箱仅支持遵守 HTTPS 代理和 CA 设置的客户端，目标为带 DNS 名的 HTTPS 443。代理在拨号时拒绝回环、内网、链路本地等地址。命令审批与凭证审批分别生效。

## 支持的请求

支持带 DNS 主机名和 SNI 的 HTTPS TCP 443。请求头、查询串和未压缩的 JSON、表单、纯文本正文中可直接携带占位符。正文要求已知长度且不超过 4 MiB。私密 `*_BASE_URL` 支持 HTTPS 主机及常见的 `/api`、`/v1`、`/api/v1` 路径，保留 DNS 后缀和版本路径，随机化首个主机标签。含用户名、查询、片段或自定义路径的私密地址会被拒绝。公开地址可以直接放普通环境。重建后占位符变化，保存旧占位符的会话或任务状态需要重新初始化。

通用透明代理模式下，所有通过此网络发往 TCP 443 的 TLS 连接都会经过代理，包括未携带占位符的请求。客户端需要信任注入的证书包。证书固定、自带独立根证书、双向 TLS、HTTP/3、其他端口、非 HTTP 协议、客户端自行签名、对凭证编码、校验真实格式、脱离该网络或清空环境的工具不保证可用。代理不提供任意本地密钥运算。

## 独立构建

从 `agentteams-controller` 目录执行，按主机架构选择 `arm64` 或 `amd64`。代理代码仅依赖 Go 标准库。可使用本地 Ubuntu Embedded 镜像作为工具来源，将 `--build-arg TOOLS_IMAGE=<本地镜像>` 加到构建参数中。最终镜像从 scratch 构建。

```sh
dir=$(mktemp -d)
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o "$dir/agentteams-envproxy" ./cmd/envproxy
docker build -f cmd/envproxy/Dockerfile -t agentteams/envproxy:local-test "$dir"
```

独立调用时，在可信空目录执行 `agentteams-envproxy project`，从标准输入读取键值均为字符串的 JSON 对象。标准输出是公开环境映射。将生成的 `envproxy.json` 仅交给独立代理，放在根目录，设为 UID 65532 可读、权限 `0400`。将 `envproxy.crt` 加入客户端信任包。私密地址的别名还需解析到共享网络内的回环地址。还需接入审批端，缺少 Authority 时凭证替换默认拒绝。Docker 后端已自动处理这些步骤。

## 隔离复测

使用本地 Docker、Go、OpenSSL、unzip、官网仓库和下列七种镜像。从 AgentTeams 根目录运行，脚本默认读取官网修订 `ebd06f3e4c24c87d8142eba32efb00b26b66fe29`，不会修改其文件。设置 `ENVPROXY_STANDALONE` 可把同一组测试切换到独立代理镜像。测试镜像只临时信任本地模拟上游的证书。设置 `ENVPROXY_CARD_DRIVER=/path/to/dashboard/scripts/envproxy-card-driver.sh` 时使用 Dashboard 的 React 审批卡片进行联调，需要已安装 Dashboard 测试依赖。身份、Worker 记录和上游响应使用本地模拟数据。

```sh
ENVPROXY_WEBSITE=/path/to/website \
ENVPROXY_EMBEDDED=agentteams/agentteams-embedded:local-test \
ENVPROXY_CODEX_IMAGE=agentteams/agentteams-harness-codex:v1.3.2-preview \
ENVPROXY_ANTIGRAVITY_IMAGE=agentteams/antigravity:local-test \
bash tests/envproxy/run.sh
```

测试为每个镜像临时改用等待进程作为入口，使用真实 Docker 后端创建容器。独立的内部网络中运行 HTTPS 模拟上游，校验假密钥后返回排队状态。普通镜像的脚本、Go、curl、Node 测试与工具入口测试分开计数。原生入口分别调用三个官网脚本，首次放行某个测试域名的请求后，同域名下一次提交被拒绝。Antigravity 使用带上述改动的预览镜像，通过原生工具运行三个官网脚本。以下为 Linux ARM64、`v1.3.2-preview` 的覆盖范围。

| Harness | 原生入口及覆盖范围 |
| --- | --- |
| Codex | App Server 的 `command/exec`，工作区沙箱开启网络 |
| QwenPaw | `execute_shell_command` |
| Hermes | `terminal_tool` |
| DeepSeek | 本地 Bash 和子进程插件。Docker 为 Bash 设置只含随机占位符的启动文件，补回被名称规则过滤的变量 |
| Claude Code | 随 SDK 发布的 CLI 和 Bash，模型响应由本地模拟服务提供 |
| Qoder | 仅用 Worker 启动器以其专用 UID 运行，未做订阅登录和模型调度 |
| Antigravity | 同一 Worker 从 Codex 切换，真实 agy CLI 经 ACP、工具审批、execute_command 和 Bubblewrap 调用音乐、视频、图片三个原版 Skill。模拟模型、本地订阅配置和 HTTP 上游，另测 Shell curl、审批重放、登录 TLS 和旧占位符失效 |

验证覆盖提交和轮询、错误证书、无效占位符、代理退出、Worker 停启和配对清理。没有调用生产模型、生成付费媒体或进行 Matrix 整链路验收。
