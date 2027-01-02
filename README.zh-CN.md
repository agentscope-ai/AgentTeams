<a name="readme-top"></a>
<h1 align="center">
    <img src="./docs/assets/agentteams-logo.svg" alt="AgentTeams" width="290" height="290">

<p align="center">
  <a href="https://deepwiki.com/agentscope-ai/AgentTeams"><img src="https://img.shields.io/badge/DeepWiki-Ask_AI-navy.svg?logo=data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAACwAAAAyCAYAAAAnWDnqAAAAAXNSR0IArs4c6QAAA05JREFUaEPtmUtyEzEQhtWTQyQLHNak2AB7ZnyXZMEjXMGeK/AIi+QuHrMnbChYY7MIh8g01fJoopFb0uhhEqqcbWTp06/uv1saEDv4O3n3dV60RfP947Mm9/SQc0ICFQgzfc4CYZoTPAswgSJCCUJUnAAoRHOAUOcATwbmVLWdGoH//PB8mnKqScAhsD0kYP3j/Yt5LPQe2KvcXmGvRHcDnpxfL2zOYJ1mFwrryWTz0advv1Ut4CJgf5uhDuDj5eUcAUoahrdY/56ebRWeraTjMt/00Sh3UDtjgHtQNHwcRGOC98BJEAEymycmYcWwOprTgcB6VZ5JK5TAJ+fXGLBm3FDAmn6oPPjR4rKCAoJCal2eAiQp2x0vxTPB3ALO2CRkwmDy5WohzBDwSEFKRwPbknEggCPB/imwrycgxX2NzoMCHhPkDwqYMr9tRcP5qNrMZHkVnOjRMWwLCcr8ohBVb1OMjxLwGCvjTikrsBOiA6fNyCrm8V1rP93iVPpwaE+gO0SsWmPiXB+jikdf6SizrT5qKasx5j8ABbHpFTx+vFXp9EnYQmLx02h1QTTrl6eDqxLnGjporxl3NL3agEvXdT0WmEost648sQOYAeJS9Q7bfUVoMGnjo4AZdUMQku50McDcMWcBPvr0SzbTAFDfvJqwLzgxwATnCgnp4wDl6Aa+Ax283gghmj+vj7feE2KBBRMW3FzOpLOADl0Isb5587h/U4gGvkt5v60Z1VLG8BhYjbzRwyQZemwAd6cCR5/XFWLYZRIMpX39AR0tjaGGiGzLVyhse5C9RKC6ai42ppWPKiBagOvaYk8lO7DajerabOZP46Lby5wKjw1HCRx7p9sVMOWGzb/vA1hwiWc6jm3MvQDTogQkiqIhJV0nBQBTU+3okKCFDy9WwferkHjtxib7t3xIUQtHxnIwtx4mpg26/HfwVNVDb4oI9RHmx5WGelRVlrtiw43zboCLaxv46AZeB3IlTkwouebTr1y2NjSpHz68WNFjHvupy3q8TFn3Hos2IAk4Ju5dCo8B3wP7VPr/FGaKiG+T+v+TQqIrOqMTL1VdWV1DdmcbO8KXBz6esmYWYKPwDL5b5FA1a0hwapHiom0r/cKaoqr+27/XcrS5UwSMbQAAAABJRU5ErkJggg==" alt="DeepWiki"></a>
  <a href="https://discord.com/invite/NVjNA4BAVw"><img src="https://img.shields.io/badge/Discord-Join_Us-blueviolet.svg?logo=discord" alt="Discord"></a>
  <a href="https://qr.dingtalk.com/action/joingroup?code=v1,k1,MF0nEpuU3YkW2aBsoyJE0mUM3LFDSBqMGvRmTIjUQNk=&_dt_no_comment=1&origin=11?"><img src="https://img.shields.io/badge/DingTalk-Join_Us-orange.svg" alt="DingTalk"></a>
</p>

</h1>

[English](./README.md) | [中文](./README.zh-CN.md) | [日本語](./README.ja-JP.md)

**AgentTeams 是一个开源的协作式多智能体运行平台。让多个 Agent 在一个受控、可审计的房间中协作，人类全程可见、随时可介入。采用 Manager-Workers 架构，AgentTeams 平台助手 Teami（Manager）统一调度多个 Workers，专注于企业内的人和 Agent、Agents 之间的协作场景。**

AgentTeams 不再实现 Agent 运行时本身，而是编排和管理多个 Agent 容器（Manager 和众多 Workers）。
- 🧑‍💻 **设计了 Manger-Workers 架构**：不用真人去管理每个干活的 Worker Claw，实现由 Agent 管理 Agents。
- 🤝 **多运行时协作**：OpenClaw、QwenPaw、Hermes 和实验性的 DeepSeek Harness Worker 可以在同一个 IM 房间中协作，并通过 Matrix 保持过程可见。
- 📚 **引入 MinIO 共享文件系统**：用于 Agent 之间的信息共享，大幅降低多 Agent 协作带来的 Token 消耗。
- ⛑️ **引入 Higress AI Gateway**：流量入口和各类凭证风险降低了，减少了用户对原生龙虾在安全上的顾虑。
- 🎨 **使用 Element IM 客户端+Tuwunel IM 服务器（均基于 Matrix 实时通信协议）**：节省钉钉、飞书 IM 的接入和企业内的审批成本，方便用户快速体验在 IM 的交互环境中体验模型服务的"爽感"，同时支持以 OpenClaw 原生的方式接入 IM。
- 🧬 **集成** [AgentLoop](https://www.aliyun.com/product/agentloop?spm=at.readme.0.0.0) ：提供 Agent 全栈观测与审计、Agent 评估与实验、Agent 资产管理与持续优化等能力。

## 动态
- **2026-12-25:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.3.1) — AgentTeams v1.3.1 支持检查停滞节点，由 Leader 补充执行要求并重新派发。团队和成员头像支持多端同步，Web 端新增幻灯片和视频审阅。[watchOS 和 Wear OS 预览版](https://github.com/agentteams-group/agentteams-app-client/releases/tag/v0.0.2) 支持在手表上查看提醒和处理审批。
- **2026-12-18:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.3.0) — AgentTeams v1.3.0 启用全新 Logo，新增辩论小队。多个 Agent 并行工作时，你可以向指定 Agent 补充要求或单独叫停。验收时，可只对需要修改的节点和受影响的下游节点发起返工。iOS、Android 和 macOS 原生 App 同步推出预览版，与 Dashboard v1.4.5 共享会话、任务和文件。
- **2026-11-30:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.9) — AgentTeams v1.2.9 新增一键部署 AI 研发小队。选择 GitHub 仓库后，团队分工完成开发、测试和独立验收。任务状态机自动推进派单、交接与返工。本版还新增原生 Steer、主动提醒与统一审批，降低部分运行时的内存开销，优化 Trace 排查，并搭配 Dashboard v1.4.4。
- **2026-11-20:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.8) — AgentTeams v1.2.8：优化 Team 从任务分配、执行、提交到验收交付的完整流程，降低协作耗时与上下文消耗；完善主任务与子任务协作、任务会话归档及六种 Harness 的 Worker 运行恢复；新增会话停止与补充指令、消息读取状态、原生审批及运行诊断；搭配 Dashboard v1.4.3，改善任务看板和团队管理，并支持通过 Higress 统一访问 `/api` 与 `/dashboard`。
- **2026-11-12:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.7) — AgentTeams v1.2.7：简化一键启动与保留数据升级；统一六种 Harness 运行时的镜像命名与版本，Manager 复用 OpenClaw / QwenPaw 镜像；Tracing 支持按 Agent、团队、会话和任务查询；搭配 Dashboard v1.4.1，统一团队与 Agent 管理，优化工具调用过程展示，并修复模型、MCP、Skill、文件及登录管理中的多项问题。
- **2026-11-08:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.6) — AgentTeams v1.2.6：搭配 Dashboard v1.4.0，带来新版工作台、语音输入及可选的 QwenPaw/Hermes 会话追踪；新增任务暂停与恢复、团队人工事项收件箱；增强多用户权限与模型授权；完善运行时配置、用户独立文件区及 S3 兼容存储；实验性 DeepSeek Harness Worker 镜像更新至 v0.1.1；并提升 Matrix 协作与升级可靠性。
- **2026-10-16:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.5) — AgentTeams 1.2.5 重点增强编码工具委派、Worker 配置管理和 QwenPaw 运行时升级，默认搭配 Dashboard v1.3.1，并修复 MCP 注册、Matrix 消息协作及 Worker 恢复中的多项问题。
- **2026-09-20:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.4) — AgentTeams v1.2.4：新增 TeamHarness 任务状态历史、进度跟踪与完成通知；升级至 QwenPaw 2.2.1 和 Dashboard v1.2.4.9；完善团队权限、审计与技能管理；引入实验性 DeepSeek Harness Worker；并改进 Worker 状态持久化与安装可靠性。
- **2026-08-22:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.3) — AgentTeams v1.2.3：通过新增 Controller API、`agt` 命令和 Dashboard v1.2.4，让长时运行的 Project 工作流可见、可控；新增带审计记录的人工干预、Project 历史和 QwenPaw Worker 检查点；将 QwenPaw 提升为本地 Manager 和 Worker 的推荐默认运行时；并增强 Skill 恢复、Windows AppService 启动及运行可靠性。
- **2026-08-08:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.2) — AgentTeams v1.2.2：新增 Manager 向 Worker 下发自定义 Skill，支持校验、上传存储、更新 `Worker.spec.skills`，并由 QwenPaw 无需重启即可热刷新和启用；增强 Manager 与 Worker 的 Skill 加载保护；同时确保 Team Leader 和 Worker 在受邀后显式加入 Team Room。
- **2026-08-06:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.1) — AgentTeams v1.2.1：将 Manager 和 Worker 运行时栈统一到 QwenPaw 2.0.1，正式发布 QwenPaw Worker 多架构镜像，增强 Matrix 与 TeamHarness 任务分配原子性以及 CoPaw 到 QwenPaw 的状态迁移，新增自定义模型视觉与推理能力覆盖，并提升 Worker 生命周期和运行时管理可靠性。
- **2026-07-30:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.0) — AgentTeams v1.2.0（正式版）：端到端统一 AgentTeams 命名并确立最终的 Team/Worker 资源契约；新增可选的 AgentTeams Dashboard；同时改进 Worker 存储同步、Team 路由与生命周期收敛，安装器可按旧环境变量与存储契约安装 v1.1.2（更早版本仍需使用对应的旧版安装器），并提升 Dashboard 可靠性以及工具和诊断安全性。
- **2026-07-17:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.0-beta.1) —  AgentTeams v1.2.0-beta.1（预发布版）：完成了从已停用的前代产品的公开更名，覆盖镜像、Kubernetes API、Helm、Matrix、存储和运行时契约；新增插件平台、TeamHarness 与 WorkerFlow 集成、Matrix AppService 与 Human SSO、模型提供方路由与 LLM 预检，以及更丰富的控制器可观测性。Beta 版安装需显式手动启用（opt-in），而稳定版默认仍为 v1.1.2。
- **2026-05-27:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.1.2) — AgentTeams v1.1.2：安装器默认改为 QwenPaw 运行时并支持 keep-all 升级；Team 支持人类协调员，Team Leader 协作工具刷新；控制器支持 Nacos 远程技能与 `sts-agentteams` / `ai-registry` STS 凭据；Worker 控制器资源名与运行时名称解耦；新增控制器 reconcile 指标与优雅退出。
- **2026-05-07:** [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.1.1) | [Changelog](changelog/v1.1.1.md) — AgentTeams v1.1.1：Worker/Manager/Team CRD 上的声明式 MCP（破坏性变更）并扩展至 Team Leader；CR 支持自定义 `spec.env`；新增 Token Plan、Qwen 国际线路与 `qwen3.6-plus` 模型；Helm 控制器 RBAC 收敛到单命名空间；Worker 包可不含 `SOUL.md`。
- **2026-04-24:** [English](blog/agentteams-1.1.0-release.md) | [中文](blog/zh-cn/agentteams-1.1.0-release.md) — AgentTeams v1.1.0：Kubernetes 原生控制面、Hermes 自主编程 Agent 运行时、镜像体积减少 1.7 GB，`agt` CLI 替代 shell 脚本。
- **2026-04-14:** [English](blog/agentteams-k8s-native-multi-agent-collaboration.md) | [中文](blog/zh-cn/agentteams-k8s-native-multi-agent-collaboration.zh-CN.md) — 深度解析：AgentTeams 作为基于 Kubernetes 原生的多 Agent 协作编排系统。
- **2026-04-03:** [English](docs/usage/resource-management.md) | [中文](docs/zh-cn/usage/resource-management.md) — AgentTeams 1.0.9 发布：Kubernetes 风格声明式资源管理（YAML 定义 Worker、Team、Human）；上线 Worker 模板市场；支持 Manager QwenPaw 运行时；新增 Nacos Skills 注册中心等。
- **2026-03-14:** [English](blog/agentteams-1.0.6-release.md) | [中文](blog/zh-cn/agentteams-1.0.6-release.md) — AgentTeams 1.0.6：企业级 MCP Server 管理，凭证零暴露；Worker 经 Higress AI Gateway 安全调用 MCP。
- **2026-03-10:** [English](blog/agentteams-1.0.4-release.md) | [中文](blog/zh-cn/agentteams-1.0.4-release.md) — AgentTeams 1.0.4：支持 QwenPaw（原 CoPaw）Worker，内存占用降低约 80%，本地模式可操作浏览器。
- **2026-03-04:** [English](blog/agentteams-announcement.md) | [中文](blog/zh-cn/agentteams-announcement.md) — AgentTeams 以其旧名称开源，引入 Manager Agent 与多 Agent 协同平台能力。

## 为什么选 AgentTeams

- **企业级安全**：Worker 永远不持有真实的 API Key 或 GitHub PAT，只有一个消费者令牌（类似"工牌"）。即使 Worker 被攻击，攻击者也拿不到任何真实凭证。
- **多 Agent 群聊网络**：Manager Agent 智能分解任务，协调多个 Worker Agent 并行执行，大幅提升复杂任务处理能力。
- **Matrix 协议驱动**：基于开放的 Matrix IM 协议，所有 Agent 通信透明可审计，天然支持分布式部署和联邦通信。
- **人工全程监督**：人类可随时进入任意 Matrix 房间观察 Agent 对话，实时干预或修正 Agent 行为，确保安全可控。
- **真正开箱即用的 IM**：内置 Matrix 服务器，不需要申请飞书/钉钉机器人，不需要等待审批。浏览器打开 Element Web 就能对话，或者用手机上的 Matrix 客户端（Element、FluffyChat）随时指挥，iOS、Android、Web 全平台支持。
- **Manager-Worker 架构**：清晰的 Manager-Worker 两层架构，职责分明，易于扩展自定义 Worker Agent 以适应不同场景，支持纳管 Copaw、NanoClaw、ZeroClaw 或是企业自建的 Agent

- **一条命令启动**：一个 `curl | bash` 搞定所有组件 — Higress AI 网关、Matrix 服务器、文件存储、Web 客户端和 Manager Agent 本身。

- **技能生态**：Worker 可以按需从 [skills.sh](https://skills.sh) 获取技能（社区已有 80,000+ 个）。Worker 隔离能限制技能的影响范围，但不能保证第三方技能安全。优先选择熟悉且可信的发布者，并在安装前检查技能的文件和命令。

## 快速开始
**前置条件**：OrbStack、Docker Desktop、Docker Engine 或兼容的 Podman。未安装或未启动时，安装器会引导安装和启动，并等待引擎就绪后继续。若在 ECS 或云桌面等虚拟机上部署，请采用 Linux 系统，图形化需求，请使用 Ubuntu，官方镜像包暂不支持虚拟机上的 Window 系统，原因是虚拟机上的 Window 系统不是 Linux Container。

- [Docker Desktop](https://www.docker.com/products/docker-desktop/)（Windows / macOS）
- [OrbStack](https://orbstack.dev/download)（macOS 推荐）
- [Docker Engine](https://docs.docker.com/engine/install/)（Linux）或 [Podman Desktop](https://podman-desktop.io/)（替代方案）

**资源需求**：最低 2C4GB 内存。如果希望部署较多 Worker 体验更强大的 Agent Teams 能力，建议 4C8GB 内存。目前 OpenClaw 内存占用较高。Docker Desktop 用户可在 Settings → Resources 中调整。

![资源](https://img.alicdn.com/imgextra/i4/O1CN01c8qOlx1hPiKMjzGZQ_!!6000000004270-0-tps-2496-690.jpg)

安装步骤：
以下展示默认的本地部署、本地访问流程。

第一步：打开终端，Mac 系统输入以下安装命令。

```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

**Windows（建议 PowerShell 7+）输入以下安装命令：**

```powershell
iwr -UseBasicParsing https://agentteams.cloud/install.ps1 | iex
```

第二步：等待本地服务和 Dashboard 启动。默认流程无需选择模型、embedding 或 Manager/Worker 运行时。需要逐项设置时，在命令末尾添加 `--manual`（PowerShell 使用 `-Manual`）。

第三步：Dashboard 会自动打开 http://127.0.0.1:13000，用户名预填 `admin`，生成的密码自动复制到剪贴板。粘贴密码并登录即可；浏览器或剪贴板不可用时，使用终端打印的地址和账号密码。

第四步：未配置模型时，在 Teami 对话页点击“配置模型”，到模型列表填写 API Key 并选择模型。安装前导出的 `AGENTTEAMS_LLM_API_KEY` 会保留。随后直接让 Teami 创建 Worker、分配任务，运行时在创建 Worker 时选择，镜像按需下载。自定义模型服务等配置参见[快速开始](docs/zh-cn/quickstart.md)。

若希望通过移动端来访问和使用，则需要使用美区账号下载 FluffyChat/Element Mobile。（之所以采用这两个 IM，是因为他们是支持 Matrix 协议的）下载后，连接您的 Matrix 服务器地址，就能随时随地管理您的 Agent 团队。
![测试](https://img.alicdn.com/imgextra/i3/O1CN01Tl4T8q29HIHtPVSJL_!!6000000008042-2-tps-2372-1282.png)

可选：浏览器中输入 http://127.0.0.1:18088/#/login，使用同一账号密码登录 Element Web，也可以与 Teami 对话。
![登录](https://img.alicdn.com/imgextra/i1/O1CN01C5NvV41P6msPuucrs_!!6000000001792-2-tps-2748-1224.png)

⚠️ **注意：AgentTeams 内置了 Higress AI 网关，负责模型 API Key 管理以及入口流量的安全管控。模型 API Key 的切换、新增，以及路由、域名、证书管理，均可在 Higress 控制台管理。**
![网关](https://img.alicdn.com/imgextra/i3/O1CN01dNJz4x1yJcWjHGuVj_!!6000000006558-0-tps-1596-180.jpg)

## 升级

每次更新新版本，您在终端执行以下命令，即可原地升级，默认升级到最新版本：

```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```
检测到已有安装时，只需确认一次，即可保留原账号、模型配置、数据和工作空间。安装器先准备镜像，再备份原配置并替换服务。数据库备份、回滚及配置恢复说明参见[升级指南](install/README.md#upgrade-an-existing-local-installation)。全新重装是单独操作，会删除数据并要求额外确认。

若要升级到指定版本，请使用以下命令：

```bash
AGENTTEAMS_VERSION=v1.2.7 bash <(curl -fsSL https://agentteams.cloud/install.sh)
```


## 卸载

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) uninstall
```

**Windows (PowerShell):**
```powershell
Set-ExecutionPolicy Bypass -Scope Process -Force; $wc=New-Object Net.WebClient; $wc.Encoding=[Text.Encoding]::UTF8; $s=$wc.DownloadString('https://agentteams.cloud/install.ps1'); & ([scriptblock]::Create($s)) uninstall
```

将移除所有 AgentTeams 容器（Manager、Worker、docker-proxy）、Docker 卷、网络、env 文件、工作空间目录和安装日志。

## Kubernetes 部署（Helm）

如果希望在团队内共享或生产环境部署 AgentTeams，可以使用官方 Helm Chart 在任意 Kubernetes 集群上安装。默认配置内置了 Higress AI 网关、Tuwunel（Matrix）、MinIO 与 AgentTeams Controller，无需额外依赖。

以下内容用于快速安装。集群规划、values 文件、模型服务、runtime、持久化、Ingress 和运维选项参见 [Kubernetes 部署指南](docs/zh-cn/usage/deployment/kubernetes.md)。

**前置条件**

- Kubernetes 1.24+（kind / minikube / k3s / 各类托管 K8s 均可）
- Helm 3.7+
- 默认 StorageClass（用于 Tuwunel 与 MinIO 的 PVC）

**安装（OpenAI / OpenAI 兼容模式）**

```bash
helm repo add agentteams https://agentteams.cloud/helm-charts
helm repo update agentteams

helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<你的-API-Key> \
  --set credentials.adminPassword=<你的-管理员密码> \
  --set gateway.publicURL=http://localhost:18080
```

如果使用非 OpenAI 但兼容 OpenAI API 的服务商，还需设置 `llmBaseUrl`：

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<你的-API-Key> \
  --set credentials.llmBaseUrl=https://your-provider.example.com/v1 \
  --set credentials.defaultModel=your-model-name \
  --set credentials.adminPassword=<你的-管理员密码> \
  --set gateway.publicURL=http://localhost:18080
```

<details>
<summary>使用通义千问（Qwen）</summary>

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<你的-通义千问-API-Key> \
  --set credentials.llmProvider=qwen \
  --set credentials.defaultModel=qwen3.5-plus \
  --set credentials.adminPassword=<你的-管理员密码> \
  --set gateway.publicURL=http://localhost:18080
```

</details>

| 参数 | 是否必填 | 说明 |
|---|---|---|
| `credentials.llmApiKey` | 可选 | LLM 服务商 API Key |
| `gateway.publicURL` | 必填 | 用户访问 Dashboard 的对外地址（端口转发场景填 `http://localhost:18080`，正式环境填 `https://agentteams.example.com` 等） |
| `credentials.adminPassword` | 推荐 | Matrix 管理员密码；留空时会自动生成（之后需要从 Secret 中读取） |
| `credentials.llmProvider` | 可选 | LLM 服务商名，默认 `openai-compat` |
| `credentials.defaultModel` | 可选 | 默认模型，默认 `gpt-5.4` |
| `credentials.llmBaseUrl` | 可选 | OpenAI 兼容的 Base URL（例如 `https://api.deepseek.com/v1`）。使用官方 OpenAI API 时留空 |
| `preflight.llm.enabled` | 可选 | 安装或升级前通过 hook 验证 LLM API Key、Base URL 和模型；默认 `false` |
| `preflight.llm.strict` | 可选 | LLM 探测失败时终止安装或升级；默认 `true`，设为 `false` 时仅告警并继续 |
| `preflight.llm.timeoutSeconds` | 可选 | LLM 探测单次 HTTP 请求的超时时间；默认 `30` 秒 |
| `preflight.llm.retries` | 可选 | 限流、网络错误和服务商 5xx 等临时错误的重试次数；默认 `2` |
| `preflight.llm.activeDeadlineSeconds` | 可选 | 探测 Job 的最长运行时间；默认 `120` 秒 |
| `preflight.llm.resources` | 可选 | 探测容器的 Kubernetes requests/limits |
| `manager.runtime` | 可选 | 当前源码 Chart 支持 `qwenpaw`（默认）、`openclaw`（兼容，不推荐）、`hermes`、`deepseek-harness`、`openhuman`；`copaw` 为 QwenPaw 兼容别名。未覆盖镜像时自动选择对应 Harness |
| `worker.defaultRuntime` | 可选 | `codex`（Chart 默认）、`qwenpaw`、`openclaw`（兼容，不推荐）、`hermes`、`deepseek-harness`、`openhuman`、`codex`；旧版 `copaw` 必须显式固定旧镜像 |

源码 Chart 默认通过 Higress 在 `/dashboard/` 提供 Dashboard。可以先安装，再配置模型。需要在安装前验证模型时，显式启用严格预检。

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --set credentials.llmApiKey=<你的-API-Key> \
  --set credentials.adminPassword=<你的-管理员密码> \
  --set gateway.publicURL=http://localhost:18080 \
  --set preflight.llm.enabled=true --set preflight.llm.strict=true
```

<details>
<summary>使用其他运行时（QwenPaw Manager + Hermes Workers）</summary>

在当前源码检出的仓库根目录运行：

```bash
helm dependency build helm/agentteams
helm install agentteams ./helm/agentteams \
  -n agentteams-system --create-namespace \
  --set global.imageTag=v1.2.7 \
  --set manager.runtime=qwenpaw \
  --set worker.defaultRuntime=hermes \
  --set credentials.llmApiKey=<your-api-key> \
  --set credentials.llmBaseUrl=https://your-provider.example.com/v1 \
  --set credentials.defaultModel=your-model-name \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080
```

当前源码 Chart 自动选择 QwenPaw Harness 镜像。共享 Harness 镜像通过 `worker.defaultImage.<runtime>` 配置，仅自定义镜像时覆盖 `manager.image`。Chart 与镜像版本选择参见 [Kubernetes 部署指南](docs/zh-cn/usage/deployment/kubernetes.md)。

</details>

**多地域镜像仓库**

默认镜像指向中国区域。如果在中国大陆以外部署，可以使用以下就近镜像仓库：

| 区域 | Registry |
|---|---|
| 中国（默认） | `higress-registry.cn-hangzhou.cr.aliyuncs.com/higress` |
| 北美 | `higress-registry.us-west-1.cr.aliyuncs.com/higress` |
| 东南亚 | `higress-registry.ap-southeast-7.cr.aliyuncs.com/higress` |

`global.imageRegistry` 只会影响读取该全局值的子 Chart；Controller、Manager、Worker、Tuwunel、MinIO 和 Dashboard 使用各自的完整 `image.repository`。切换地域或私有仓库时，请在 values 文件中逐项覆盖相关镜像地址。完整示例和可配置项参见 [Kubernetes 部署指南](docs/zh-cn/usage/deployment/kubernetes.md)与 [`helm/agentteams/values.yaml`](helm/agentteams/values.yaml)。

**访问**

临时从本机管理集群时，可以转发 Higress Gateway：

```bash
kubectl port-forward -n agentteams-system svc/higress-gateway 18080:80
```

然后在浏览器中打开 http://localhost:18080/dashboard/ 登录 Dashboard。命令退出后转发即停止，
因此该方式不适合多人共享。

公司内网或公网访问时，只需通过 HTTPS Ingress 或 LoadBalancer 暴露
`svc/higress-gateway`。`gateway.publicURL` 必须与用户实际打开的公网 Origin 完全一致，例如
`https://agentteams.example.com`。

1. 将公网域名解析到 Ingress Controller 或负载均衡器。
2. 在 `agentteams-system` 命名空间中准备 TLS 证书 Secret。
3. 在 Helm Release 中设置相同的公网地址：

```bash
helm upgrade agentteams agentteams/agentteams \
  -n agentteams-system --reuse-values \
  --set gateway.publicURL=https://agentteams.example.com
```

4. 将该域名路由到 Higress Gateway。以下通用示例假设使用 NGINX
   IngressClass，并已存在 `agentteams-tls` Secret；请按集群实际情况替换：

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

DNS 与 TLS 生效后，分别验证 Web 入口和 Matrix 路由：

```bash
curl -fsSI https://agentteams.example.com/
curl -fsS https://agentteams.example.com/_matrix/client/versions
```

Controller API、Tuwunel、MinIO 和 Higress Console 应保持集群内访问；如确需暴露，
请另行配置身份认证和网络策略。多人共享时必须使用 HTTPS，因为 Matrix 登录凭据和
Access Token 都会经过该入口。也可以用 `LoadBalancer` Service 代替 Ingress，但 DNS、
TLS 和 `gateway.publicURL` 的要求不变。

**升级**

在源码根目录执行，先将 `VERSION` 设为已发布的 Chart 版本号（不带 `v`）。请先[检查依赖并备份数据](docs/zh-cn/usage/deployment/kubernetes.md#12-升级)，暂停派单，等任务结束并确认预览结果后再执行最后一行。

```bash
python3 install/k8s_upgrade.py --version "$VERSION"
python3 install/k8s_upgrade.py --version "$VERSION" --apply
```

**卸载**

```bash
helm uninstall agentteams -n agentteams-system
kubectl delete namespace agentteams-system
```

更深入的 K8s Native 架构说明（CRD、Controller、声明式 `Worker` / `Team` / `Human` 资源）请参考 [docs/zh-cn/design/k8s-native-orchestration.md](docs/zh-cn/design/k8s-native-orchestration.md)。

## 工作方式

### Manager 是你的 AI 管家

Manager 通过自然语言完成 Worker 的全生命周期管理：

```
你：帮我创建一个名为 alice 的前端 Worker

Manager：好的，Worker alice 已创建。
         房间：Worker: Alice
         可以直接在房间里给 alice 分配任务了。

你：@alice 帮我用 React 实现一个登录页面

Alice：收到，正在处理……[几分钟后]
       完成了！PR 已提交：https://github.com/xxx/pull/1
```

<p align="center">
  <img src="https://img.alicdn.com/imgextra/i3/O1CN01Kvz9CF1l8XwU7izC9_!!6000000004774-0-tps-589-1280.jpg" width="240" />
  &nbsp;&nbsp;&nbsp;&nbsp;
  <img src="https://img.alicdn.com/imgextra/i2/O1CN01lifZMs1h7qscHxCsH_!!6000000004231-0-tps-589-1280.jpg" width="240" />
</p>
<p align="center">
  <sub>① Manager 创建 Worker，分配任务</sub>
  &nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;
  <sub>② 人类也可以直接在房间里指挥 Worker</sub>
</p>

Manager 还会定期发送心跳检查--如果某个 Worker 卡住了，它会自动提醒你。

### 安全模型

```
Worker（只持有消费者令牌）
    → Higress AI 网关（持有真实 API Key、GitHub PAT）
        → LLM API / GitHub API / MCP Server
```

Worker 只能看到自己的消费者令牌。网关统一管理所有真实凭证。Manager 知道 Worker 在做什么，但同样接触不到真实的 Key。

### 人工全程监督

每个 Matrix 房间里都有你、Manager 和相关 Worker。你可以随时跳进来：

```
你：@bob 等一下，密码规则改成至少 8 位
Bob：好的，已修改。
Alice：前端校验也更新了。
```

没有黑盒，没有隐藏的 Agent 间调用。

## AgentTeams vs OpenClaw 原生

| | OpenClaw 原生 | AgentTeams |
|---|---|---|
| 部署方式 | 单进程 | 分布式容器 |
| Agent 创建 | 手动配置 + 重启 | 对话式 |
| 凭证管理 | 每个 Agent 持有真实 Key | Worker 只持有消费者令牌 |
| 人工可见性 | 可选 | 内置（Matrix 房间） |
| 移动端访问 | 取决于渠道配置 | 任意 Matrix 客户端，零配置 |
| 监控 | 无 | Manager 心跳，房间内可见 |

## 多运行时协作

AgentTeams 提供多类 Worker 运行时，可以**在同一个 IM 房间中共存协作**：

- **OpenClaw**（Node.js）— 通用 Agent 运行时，拥有丰富的 Skills 生态，擅长任务编排和工具调用
- **QwenPaw**（Python）— 轻量级运行时，适合浏览器自动化和快速任务
- **Hermes**（[hermes-agent](https://github.com/NousResearch/hermes-agent)）— 自主编程 Agent，具备终端沙箱、自我进化的 Skill 和持久化记忆
- **DeepSeek Harness**（实验性）— Headless 编程 Agent，支持按 Matrix 房间续聊、文件往返和重启恢复；当前固定在通过测试的 DSH release candidate
- **Google Antigravity** 使用官方 CLI 登录 Google 账号，可担任 Manager、负责人或成员。
- **Qoder** 使用官方账号订阅，可担任负责人或成员。

从 v1.3.2 起，Docker 安装器会为这两种运行时选择同版本镜像。正式镜像发布前，参阅[本地构建与手机授权](docs/usage/integrations/subscription-harnesses.zh-CN.md)。

`copaw` 仍作为已有 CoPaw Worker 的兼容 runtime 值保留；当前 CRD 同时接受 `copaw` 和 `qwenpaw`。DeepSeek Harness runtime 目前属于实验能力，固定在通过兼容性测试的 DSH release candidate 上，支持按 Matrix 房间续聊、文件往返和重启恢复。所有运行时都通过 Matrix 房间通信——完全可见、随时可干预。

```bash
# 原地切换任意 Worker 的运行时
agt update worker --runtime hermes
```

各 Harness 的实现统一维护在 `agentteams-group` 的独立仓库：[OpenClaw](https://github.com/agentteams-group/agentteams-harness-openclaw), [QwenPaw](https://github.com/agentteams-group/agentteams-harness-qwenpaw), [Hermes](https://github.com/agentteams-group/agentteams-harness-hermes), [DeepSeek](https://github.com/agentteams-group/agentteams-harness-deepseek), [OpenHuman](https://github.com/agentteams-group/agentteams-harness-openhuman), [Codex](https://github.com/agentteams-group/agentteams-harness-codex)、[Google Antigravity](https://github.com/agentteams-group/agentteams-harness-antigravity)、[Qoder](https://github.com/agentteams-group/agentteams-harness-qoder)。Core 固定引用对应提交用于构建。

## 架构

```
┌───────────────────────────────────────────────┐
│            agentteams-controller                  │
│  Higress │ Tuwunel │ MinIO │ Element Web      │
└──────────────────┬────────────────────────────┘
                   │ Matrix + HTTP Files
┌──────────────────┴──────────┐
│     agentteams-manager-agent     │
│     Manager (OpenClaw/       │
│       QwenPaw)               │
└──────────────────┬──────────┘
                   │
┌──────────────────┼────────────────────────────┐
│                  │                            │
▼                  ▼                            ▼
Worker Alice    Worker Bob              Worker Charlie
(OpenClaw)      (QwenPaw)               (Hermes)
```

| 组件 | 职责 |
|------|------|
| agentteams-controller | Kubernetes 原生控制平面，协调 Worker/Team/Manager CR |
| Higress AI 网关 | LLM 代理、MCP Server 托管、凭证管理 |
| Tuwunel (Matrix) | 自建 IM 服务器，承载所有 Agent + 人类通信 |
| Element Web | 浏览器客户端，零配置 |
| MinIO | 集中式文件存储，Worker 无状态 |
## 常见问题

如果 Manager 容器启动失败，执行以下命令查看具体原因：

```bash
docker exec -it agentteams-manager cat /var/log/agentteams/manager-agent.log
```

更多常见问题（启动超时、局域网访问等）参见 [docs/zh-cn/usage/troubleshooting/faq.md](docs/zh-cn/usage/troubleshooting/faq.md)。

### 提交 Bug

提交 Issue 前，建议先导出 Matrix 消息记录，用 AI 工具结合代码库分析问题根因，这能大幅加快修复速度。

```bash
# 导出调试日志（Matrix 消息 + Agent 会话日志，PII 自动脱敏）
python scripts/export-debug-log.py --range 1h
```

然后在 Cursor、Claude Code 等 AI 工具中打开 AgentTeams 仓库，让它分析：

> "读取 debug-log/ 下的 JSONL 文件，同时分析 Matrix 消息日志和 Agent 会话日志。结合 AgentTeams 代码库，定位 [描述你的 bug] 的根因。重点关注 Agent 交互流程、工具调用失败和错误模式。"

将 AI 的分析结果贴到 [Bug Report](https://github.com/agentscope-ai/AgentTeams/issues/new?template=bug_report.yml) 中。

你也可以让 AI 工具直接提交 Issue 或 PR。先安装 [GitHub CLI](https://cli.github.com/)，执行 `gh auth login` 在浏览器中完成登录，然后将 [OpenClaw GitHub skill](https://github.com/openclaw/openclaw/blob/main/skills/github/SKILL.md) 配置到你的 AI 编程工具（Cursor、Claude Code 等）中。之后直接让它根据分析结果提交 Issue 或 PR 即可。

欢迎[提交 Issue](https://github.com/agentscope-ai/AgentTeams/issues)，或在 [Discord](https://discord.gg/n6mV8xEYUF) / 钉钉群里随时提问。

## 文档

新版工作区、模型配置、团队、文件和 Tracing，参见 [Dashboard 使用指南](docs/zh-cn/usage/dashboard.md)。

浏览 [中文文档目录](docs/zh-cn/)，或从概览和快速入门开始：

### 入门

| | |
|---|---|
| [docs/zh-cn/overview.md](docs/zh-cn/overview.md) | 产品概览、核心概念与文档导航 |
| [docs/zh-cn/quickstart.md](docs/zh-cn/quickstart.md) | 端到端快速入门，含验证检查点 |

### 使用指南（usage/）

| | |
|---|---|
| [docs/zh-cn/usage/use-cases.md](docs/zh-cn/usage/use-cases.md) | AgentTeams 使用案例：软件交付、研究、内容、故障分析和长期项目协作 |
| [docs/zh-cn/usage/deployment/local.md](docs/zh-cn/usage/deployment/local.md) | AgentTeams 本地部署指南：实例创建、安装选项、升级与卸载 |
| [docs/zh-cn/usage/deployment/kubernetes.md](docs/zh-cn/usage/deployment/kubernetes.md) | Kubernetes 部署指南：集群规划、values 文件、模型服务、持久化、Ingress 与运维 |
| [docs/zh-cn/usage/deployment/windows.md](docs/zh-cn/usage/deployment/windows.md) | AgentTeams Windows 部署手册 |
| [docs/zh-cn/usage/manager-guide.md](docs/zh-cn/usage/manager-guide.md) | Manager 使用指南 |
| [docs/zh-cn/usage/worker-guide.md](docs/zh-cn/usage/worker-guide.md) | Worker 使用指南（含部署与故障排查） |
| [docs/zh-cn/usage/worker-storage.md](docs/zh-cn/usage/worker-storage.md) | Worker 工具、缓存与项目目录 |
| [docs/zh-cn/usage/single-and-multi-user.md](docs/zh-cn/usage/single-and-multi-user.md) | 单人与多人部署：同一套部署模型、角色与权限级别、接入更多人时什么会变（[English](docs/usage/single-and-multi-user.md)） |
| [docs/zh-cn/usage/import-worker.md](docs/zh-cn/usage/import-worker.md) | 导入 Worker 指南 |
| [docs/zh-cn/usage/resource-management.md](docs/zh-cn/usage/resource-management.md) | 声明式资源管理（Worker / Team / Human YAML）、模板市场与 API 参考 |
| [docs/zh-cn/usage/task-api.md](docs/zh-cn/usage/task-api.md) | 任务查询与团队待办 API |
| [docs/zh-cn/usage/module-update.md](docs/zh-cn/usage/module-update.md) | 模块更新与分发：Millforge 三通道、发布索引与 `channels.json` 契约、worker / team / manager 三平面安装（[English](docs/usage/module-update.md)） |
| [docs/zh-cn/usage/higress-gateway-api.md](docs/zh-cn/usage/higress-gateway-api.md) | Higress 网关 API 参考（LLM / MCP / 暴露端口 / Console） |
| [docs/zh-cn/usage/integrations/dingtalk.md](docs/zh-cn/usage/integrations/dingtalk.md) | AgentTeams/OpenClaw 钉钉机器人配置教程 |
| [docs/zh-cn/usage/integrations/cms.md](docs/zh-cn/usage/integrations/cms.md) | 接入阿里云云监控 CMS 2.0 |
| [docs/zh-cn/usage/integrations/credagent.md](docs/zh-cn/usage/integrations/credagent.md) | CredAgent 凭证保护配置 |
| [docs/zh-cn/usage/development.md](docs/zh-cn/usage/development.md) | 开发指南：贡献与本地开发 |
| [Harness 接入指南](docs/design/harness-integration-guide.md) | 运行时接入、任务协作、重启续跑和跨 Harness 切换验收 |
| [docs/zh-cn/usage/troubleshooting/faq.md](docs/zh-cn/usage/troubleshooting/faq.md) | 常见问题 |
| [docs/zh-cn/usage/troubleshooting/legacy-faq.md](docs/zh-cn/usage/troubleshooting/legacy-faq.md) | 旧版常见问题 |

### 设计文档（design/）

| | |
|---|---|
| [docs/zh-cn/design/architecture.md](docs/zh-cn/design/architecture.md) | AgentTeams 架构说明：系统架构详解 |
| [docs/zh-cn/design/k8s-native-orchestration.md](docs/zh-cn/design/k8s-native-orchestration.md) | 基于 Kubernetes 原生的多 Agent 协作编排：CRD、控制器、声明式资源 |
| [docs/zh-cn/design/agent-pod-template.md](docs/zh-cn/design/agent-pod-template.md) | Agent Pod 模板 |
| [docs/zh-cn/design/team-skills.md](docs/zh-cn/design/team-skills.md) | Team 技能 —— 上传、目录与指派时物化 |
| [docs/zh-cn/design/skill-catalog-api.md](docs/zh-cn/design/skill-catalog-api.md) | 技能目录 API（`GET /api/v1/skills`） |
| [docs/zh-cn/design/worker-channels-api.md](docs/zh-cn/design/worker-channels-api.md) | Worker Channels API：通道配置代理端点 |
| [docs/zh-cn/design/worker-chats-api.md](docs/zh-cn/design/worker-chats-api.md) | Worker Chats API（只读会话可见性） |
| [docs/zh-cn/design/room-power-levels.md](docs/zh-cn/design/room-power-levels.md) | 人类成员的房间权限级别 |
| [docs/zh-cn/design/capability-foundation.md](docs/zh-cn/design/capability-foundation.md) | Capability 地基：字段、校验、helper 与双层审计 |
| [docs/zh-cn/design/humans-update-api.md](docs/zh-cn/design/humans-update-api.md) | Human 更新 API（`PUT /api/v1/humans/{name}`） |
| [docs/zh-cn/design/audit-events-api.md](docs/zh-cn/design/audit-events-api.md) | 审计事件查询端点（`GET /api/v1/audit`） |
| [docs/zh-cn/design/ai-routes-list-api.md](docs/zh-cn/design/ai-routes-list-api.md) | AI 路由列表 API |
| [docs/zh-cn/design/l2-worker-scoped-write.md](docs/zh-cn/design/l2-worker-scoped-write.md) | L2 人类 Worker 范围写 |
| [docs/zh-cn/design/l3-worker-scoped-read.md](docs/zh-cn/design/l3-worker-scoped-read.md) | L3 Worker 范围读访问 |
| [docs/zh-cn/design/member-runtime-config-contract.md](docs/zh-cn/design/member-runtime-config-contract.md) | 成员运行时配置契约 |
| [docs/zh-cn/design/teamharness/boundary-and-contracts.md](docs/zh-cn/design/teamharness/boundary-and-contracts.md) | TeamHarness v0.1 边界与契约 |
| [docs/design/task-api-coordination.md](docs/design/task-api-coordination.md) | Task 派发、验收、通知和交付回执 || [docs/zh-cn/design/task-completion-notification.md](docs/zh-cn/design/task-completion-notification.md) | 任务完成通知（submit_task）与生命周期 attention 事件 |
| [docs/zh-cn/design/storage-external-s3-backend.md](docs/zh-cn/design/storage-external-s3-backend.md) | 外部 S3 兼容存储后端（`provider=s3`）：启用、兼容性、MinIO 迁移与 cutover 操作手册 |

> 中文设计文档另见 [Task 协作协议](docs/design/teamharness/task-cli-protocol.md)、[持续模式](docs/design/task-persist.zh-CN.md)、[运行时集成计划](docs/design/teamharness/runtime-integration-tdd-plan.md) 和 `docs/design/internal/`。

## 构建与测试

```bash
make build               # 构建所有镜像
make test                # 构建 + 运行全部集成测试
make test SKIP_BUILD=1   # 不重新构建，直接运行测试
make test-quick          # 快速冒烟测试（仅 test-01）
```

## 其他命令

```bash
# 通过 CLI 向 Manager 发送任务
make replay TASK="创建一个名为 alice 的前端开发 Worker"

# 卸载所有内容
make uninstall

# 推送多架构镜像
make push VERSION=0.1.0 REGISTRY=ghcr.io REPO=agentscope-ai/AgentTeams

make help  # 查看所有可用目标
```

## 社区

- [Discord](https://discord.gg/NVjNA4BAVw)
- [钉钉群](https://qr.dingtalk.com/action/joingroup?code=v1,k1,OPhRSPWeie5/IMWQkyrCI34IqMdl/h/6ObYHKKzZJCI=&_dt_no_comment=1&origin=11)
- 微信群--扫码加入：

<p align="center">
  <img src="./docs/assets/agentteams-wechat-qr.png" width="200" alt="微信群" />
</p>

## 许可证

Apache License 2.0
