# 开发指南

为 AgentTeams 贡献代码、本地构建镜像和运行测试的指南。

## 前置条件

- Docker（用于构建和测试）
- Git
- `mc`（MinIO Client，用于运行集成测试）
- `jq`（用于测试脚本中的 JSON 处理）

## 项目结构

参见 [../../../AGENTS.md](../../../AGENTS.md) 获取完整的代码库导航指南。

## 检出运行时 Harness

OpenClaw Worker 源码维护在
[agentteams-harness-openclaw](https://github.com/agentteams-group/agentteams-harness-openclaw)，
主仓库通过 `worker/` Git 子模块固定提交。`make build-worker` 和
`make push-worker` 会自动初始化缺失的子模块。升级 Worker 打包代码时，先更新独立仓库，
再更新子模块提交。Manager 启动逻辑、`openclaw-base/`、平台插件和角色模板仍在主仓库维护。

Hermes 运行时代码维护在
[agentteams-harness-hermes](https://github.com/agentteams-group/agentteams-harness-hermes)，
主仓库通过 `hermes/` Git 子模块固定其提交。克隆仓库或拉取更新后执行：

```sh
git submodule update --init --recursive
```

`make build-hermes-worker` 会自动初始化缺失的子模块。升级 Hermes 时，先更新独立仓库，
再同时更新子模块提交和 `hack/versions.env` 中的 `HERMES_GIT_REF`。
Helm 镜像默认值由主仓库管理；安装器默认值由官网仓库管理。

## 本地构建镜像

v1.3.2 的默认发布清单包含以下八种 Harness。

| 运行时 | 镜像仓库名称 |
| --- | --- |
| QwenPaw | `agentteams-harness-qwenpaw` |
| Hermes | `agentteams-harness-hermes` |
| DeepSeek Harness | `agentteams-harness-deepseek` |
| OpenHuman | `agentteams-harness-openhuman` |
| Codex | `agentteams-harness-codex` |
| Claude Code | `agentteams-harness-claudecode` |
| Google Antigravity | `agentteams-harness-antigravity` |
| Qoder | `agentteams-harness-qoder` |

本地镜像使用 `agentteams/` 前缀。通过 `.github/workflows/publish-harnesses.yml`
为 amd64 和 arm64 构建与 Core 同版本的镜像。OpenClaw 兼容镜像
`agentteams-harness-openclaw` 需单独选择。Manager 与成员共用对应运行时的镜像。
Google Antigravity 支持三种角色，Qoder 仅支持负责人和成员。
参阅 [Docker 订阅登录指南](../../usage/integrations/subscription-harnesses.zh-CN.md)。

容器名、运行时 ID 和镜像覆盖环境变量保持不变。安装脚本及历史版本映射由
[官网仓库](https://github.com/agentteams-group/agentteams-group.github.io)维护。

常用的本地构建命令如下。

```bash
# 构建 Manager 和 Worker 镜像（原生架构，用于本地开发/测试）
make build

# 仅构建 Manager
make build-manager

# 仅构建 Worker
make build-worker

# Controller + 嵌入式一体化镜像（基础设施 + controller，不含 Manager Agent）
make build-agentteams-controller
make build-embedded

# 其他 Manager / Worker 运行时
make build-manager-qwenpaw
make build-hermes-worker
make build-deepseek-harness-worker

# 使用指定版本标签构建
make build VERSION=local-dev

# 使用明确的开发标签构建本地 DeepSeek Harness 镜像
make build-deepseek-harness-worker VERSION=local-dev

# 为指定平台构建
make build DOCKER_PLATFORM=linux/amd64
```

运行 `make help` 查看所有可用目标。

### Helm Chart（`helm/agentteams`）

生产环境 Kubernetes 安装定义在 **`helm/agentteams/`**（网关、Homeserver、存储等子 Chart）。常用 Makefile 目标：

```bash
make helm-lint      # helm dependency build + helm lint
make helm-template  # 本地渲染模板（校验）
make sync-crds      # 将 agentteams-controller/config/crd/ 同步到 Chart 的 crds/
```

### 推送镜像（默认多架构）

`make push` 始终构建多架构 manifest（amd64 + arm64），避免意外用单架构镜像覆盖多架构镜像。使用 `docker buildx`：

```bash
# 构建 amd64 + arm64 并推送到镜像仓库
make push VERSION=0.1.0 REGISTRY=ghcr.io REPO=agentscope-ai/AgentTeams

# 仅推送 Manager（多架构）
make push-manager VERSION=latest

# 自定义平台（默认：linux/amd64,linux/arm64）
make push MULTIARCH_PLATFORMS=linux/amd64,linux/arm64,linux/arm/v7
```

> **注意**：`make push` 始终直接推送到镜像仓库（buildx 多平台构建的要求——多架构镜像无法存储在本地 Docker 镜像仓库中）。推送前需先执行 `docker login`。
>
> 本地开发和测试请使用 `make build`，它会在本地创建原生架构镜像。如果确实需要推送单架构镜像（不推荐），使用 `make push-native`。

### 区域镜像仓库

所有基础镜像托管在 Higress 阿里云镜像仓库，并设有区域镜像站自动从主站（cn-hangzhou）同步。选择最近的区域以加快拉取速度：

| 区域 | 镜像仓库 | 使用方式 |
|------|----------|----------|
| 中国（默认） | `higress-registry.cn-hangzhou.cr.aliyuncs.com` | 默认，无需额外参数 |
| 北美 | `higress-registry.us-west-1.cr.aliyuncs.com` | `make build HIGRESS_REGISTRY=higress-registry.us-west-1.cr.aliyuncs.com` |
| 东南亚 | `higress-registry.ap-southeast-7.cr.aliyuncs.com` | `make build HIGRESS_REGISTRY=higress-registry.ap-southeast-7.cr.aliyuncs.com` |

或直接传给 Docker：

```bash
docker build --build-arg HIGRESS_REGISTRY=higress-registry.us-west-1.cr.aliyuncs.com -t agentteams/manager:latest ./manager/
```

## 安装 / 卸载 / Replay

### 快速安装（最简）

只需 `AGENTTEAMS_LLM_API_KEY`，其余均使用合理默认值：

```bash
# 一条命令完成镜像构建 + Manager 安装
AGENTTEAMS_LLM_API_KEY="sk-xxx" make install
```

此命令将：
1. 构建 Manager 和 Worker 镜像（`make build`）
2. 运行安装脚本（`bash <(curl -fsSL https://agentteams.cloud/install.sh) manager`）
3. 挂载容器运行时 socket 以支持直接创建 Worker
4. 将配置保存到 `./agentteams-manager.env`

### 自定义安装

通过环境变量覆盖任意配置：

```bash
AGENTTEAMS_LLM_API_KEY="sk-xxx" \
AGENTTEAMS_LLM_PROVIDER="openai" \
AGENTTEAMS_DEFAULT_MODEL="gpt-4o" \
AGENTTEAMS_ADMIN_USER="myadmin" \
AGENTTEAMS_ADMIN_PASSWORD="mypassword" \
make install
```

### 卸载

```bash
make uninstall   # 调用 bash <(curl -fsSL https://agentteams.cloud/install.sh) uninstall（v1.1+：controller、manager、workers、数据卷、env 等）
```

### Replay（向 Manager 发送任务）

安装完成后，通过 Matrix 协议向 Manager 发送任务：

```bash
# CLI 模式：通过参数传递任务
make replay TASK="为前端开发创建一个名为 alice 的 Worker"

# 交互模式：提示输入
make replay

# 管道模式：从 stdin 读取
echo "创建 Worker bob" | ./scripts/replay-task.sh
```

replay 脚本会：
- 从 `./agentteams-manager.env` 读取凭据
- 以管理员身份登录 Matrix
- 查找（或自动创建）与 Manager 的私信房间
- 发送任务消息
- 等待并打印 Manager 的回复（可通过 `REPLAY_WAIT=0` 跳过等待）
- 将对话日志保存到 `logs/replay/replay-{timestamp}.log`（通过 `make replay-log` 查看）

### 对已安装的 Manager 运行测试

执行 `make install` 后，可以直接对运行中的 Manager 运行测试套件，无需重新构建或创建新容器：

```bash
make test-installed

# 或指定测试过滤器
make test-installed TEST_FILTER="01 02"
```

此命令从 `./agentteams-manager.env` 读取凭据，跳过容器生命周期管理（启动/停止）。

## 运行测试

### 完整集成测试套件

```bash
# 构建镜像 + 运行全部 10 个测试用例
export AGENTTEAMS_LLM_API_KEY="your-api-key"
make test
```

### 运行指定测试

```bash
# 仅运行测试 01、02、03
make test TEST_FILTER="01 02 03"
```

### 跳过镜像构建

```bash
# 使用已有镜像（加快迭代速度）
make test SKIP_BUILD=1
```

### 快速冒烟测试

```bash
# 仅运行 test-01（快速健康检查）
make test-quick
```

### GitHub 测试（08-10）

测试 08-10 需要 GitHub 个人访问令牌：

```bash
export AGENTTEAMS_GITHUB_TOKEN="ghp_..."
make test TEST_FILTER="08 09 10"
```

## 修改代码

### 修改 Agent 行为

Agent 行为由 Markdown 文件定义，而非代码：
- **Manager SOUL**：`manager/agent/SOUL.md`
- **Manager 心跳**：`manager/agent/HEARTBEAT.md`
- **技能**：`manager/agent/skills/*/SKILL.md`

### 修改启动序列

每个组件在 `manager/scripts/init/` 中都有独立的启动脚本：
- 修改对应的 `start-*.sh` 脚本
- 重新构建 Manager 镜像
- 运行测试验证

### 修改 Higress 配置

**嵌入式**栈的网关路由、Consumer 与 MCP 引导由 **controller 镜像**（`agentteams-controller` / `Dockerfile.embedded` 编排）负责。传统的 **`manager/scripts/init/setup-higress.sh`** 仍适用于 **≤v1.0.9 的单容器 Manager** 镜像，以及仍由 Manager 侧执行的逻辑——修改前请先确认你的安装形态。

### 添加新的 MCP Server

1. 在 `setup-higress.sh` 中添加服务器配置
2. 创建 Worker 技能 SKILL.md，记录可用工具
3. 在 `manager/agent/worker-agent/skills/` 中更新新技能
4. 在 `tests/` 中添加测试覆盖

## CI/CD

### 并行构建发布镜像

`build.yml` 为每个镜像分配独立 runner。OpenClaw Base、Controller、QwenPaw Worker 独立启动；Embedded、QwenPaw Manager、Hermes Worker 等待 Controller；OpenClaw Manager 和 Worker 等待 Base 与 Controller。每个镜像仍通过 QEMU 构建 amd64 和 arm64。

每个任务在构建前检查目标版本 tag：若 linux/amd64、linux/arm64 均已存在，则直接成功，跳过构建和推送，下游任务继续执行。仅在明确返回镜像不存在，或有效 manifest 缺少所需架构时执行构建。查询失败（认证、限流、网络错误等）或响应无效时直接失败，不触发重建。复用只校验 tag 和架构，不比对源码 commit；`latest` 也适用。复用版本镜像不会更新 `latest` 别名；修改源码后应使用新版本构建。

版本 tag 触发全量构建，全部镜像任务成功后才调用 `release.yml`。Release 校验全部九个版本镜像的双架构 manifest 后发布，不再使用固定轮询窗口等待构建。

手动构建时选择 **Build Images**，填写 `version`，将 `targets` 设为 `all` 或以空格分隔的准确目标名称；所需的 Base/Controller 依赖会自动构建。手动构建不会发布 GitHub Release。手动发布需先完成全量构建，再用相同版本和源码 ref 运行 **Release**。若镜像成功后发布失败，可仅重跑失败的发布任务。

修改工作流后，可运行 `actionlint` 和 `python3 tests/test-build-workflows.py` 校验（测试依赖 PyYAML 和 jq）。

### GitHub Actions 工作流

| 工作流 | 触发条件 | 用途 | 架构 |
|--------|----------|------|------|
| `build.yml` | 版本 tag / 手动 | 并行构建并推送多架构镜像 | amd64 + arm64 |
| `integration-test.yml` | main 构建成功后 | 运行完整测试套件 | amd64（runner 原生） |
| `release.yml` | tag 构建成功后 / 手动 | 校验镜像并发布 GitHub Release | amd64 + arm64 |

所有 CI 多架构构建使用 `docker/setup-qemu-action` 进行跨平台模拟，并通过 `make push` 调用 `docker buildx`。

### 所需 Secrets

| Secret | 用途 |
|--------|------|
| `AGENTTEAMS_LLM_API_KEY` | Agent 行为测试的 LLM 访问 |
| `AGENTTEAMS_GITHUB_TOKEN` | 测试 08-10 的 GitHub 操作 |

### 本地 CI 模拟

```bash
# 与 CI 相同的流程，但在本地运行（单架构）
export AGENTTEAMS_LLM_API_KEY="your-key"
make test

# 像 CI 在 main 分支上那样进行多架构构建
docker login ghcr.io
make push VERSION=latest REGISTRY=ghcr.io REPO=agentscope-ai/AgentTeams
```

## 网络代理配置（中国大陆）

构建镜像需要访问 GitHub（用于 `git clone`）和 npm 镜像源。在中国大陆环境中通常需要代理。

### 宿主机代理

在运行命令前在 shell 中启用代理：

```bash
# 启用代理（根据你的代理配置调整端口）
export http_proxy="http://127.0.0.1:1087"
export https_proxy="http://127.0.0.1:1087"
export ALL_PROXY="socks5://127.0.0.1:1086"

# 重要：将 localhost 排除在代理之外，否则测试健康检查会失败
export no_proxy="localhost,127.0.0.1,::1,local,169.254/16"
```

### Docker 构建代理

Docker 构建在隔离环境中运行，**不会**继承宿主机的代理设置。通过 `DOCKER_BUILD_ARGS` 传递代理：

```bash
make build-manager DOCKER_BUILD_ARGS="--build-arg http_proxy=http://host.docker.internal:1087 --build-arg https_proxy=http://host.docker.internal:1087"
```

> **注意**：`host.docker.internal` 在 Docker 容器内解析为宿主机。如果代理监听在宿主机的 `127.0.0.1:1087`，在构建参数中使用 `host.docker.internal:1087`。

### 运行测试时的代理配置

运行测试时 `no_proxy` 至关重要——没有它，测试对 `127.0.0.1` 的健康检查会经过代理并返回 503：

```bash
export no_proxy="localhost,127.0.0.1,::1,local,169.254/16"
AGENTTEAMS_LLM_API_KEY="your-key" make test SKIP_BUILD=1
```

## 容器运行时 Socket（直接创建 Worker）

当 Manager 容器启动时挂载了宿主机的容器运行时 socket，它可以直接创建 Worker 容器——本地部署无需人工干预。

### 工作原理

Manager 在启动时检测 socket 并设置 `AGENTTEAMS_CONTAINER_RUNTIME=socket`。`container-api.sh` 脚本通过 Docker 兼容的 REST API 提供创建/启动/停止 Worker 容器的函数（同时支持 Docker 和 Podman）。

### Socket 路径

| 运行时 | Socket 路径（宿主机） | 挂载命令 |
|--------|----------------------|----------|
| Docker | `/var/run/docker.sock` | `-v /var/run/docker.sock:/var/run/docker.sock` |
| Podman（rootful，Linux） | `/run/podman/podman.sock` | `-v /run/podman/podman.sock:/var/run/docker.sock --security-opt label=disable` |
| Podman（macOS machine） | VM 内：`/run/podman/podman.sock` | 与 rootful 相同（VM 在 `/var/run/docker.sock` 提供符号链接） |

### 示例：手动启动并挂载 Socket

```bash
# Docker
docker run -d --name agentteams-manager \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e AGENTTEAMS_WORKER_IMAGE=agentteams/agentteams-harness-openclaw:latest \
  ... \
  agentteams/manager:latest

# Podman
podman run -d --name agentteams-manager \
  -v /run/podman/podman.sock:/var/run/docker.sock \
  --security-opt label=disable \
  -e AGENTTEAMS_WORKER_IMAGE=agentteams/agentteams-harness-openclaw:latest \
  ... \
  agentteams/manager:latest
```

### 测试集成

测试编排器（`tests/run-all-tests.sh`）会自动检测 socket 并在可用时挂载它。

### 安全说明

挂载容器运行时 socket 会赋予容器对宿主机容器运行时的完全控制权（相当于 root 访问）。这在本地开发中是可接受的。生产环境中，建议考虑更严格的方式，如使用 Podman socket activation 并限制 API 访问权限。

## 关键技术说明

### Node.js 版本

OpenClaw 需要 **Node.js >= 22**（内部使用的 `--disable-warning` 标志需要 Node.js 21.3+）。Manager 镜像基于 `openclaw-base` 构建，该基础镜像已包含 Node.js 24。Worker Dockerfile 从构建阶段复制 Node.js 24。

- **Manager**：最新 Node 24 LTS（floor 24.24.0）由 `openclaw-base` 提供（构建时解析并校验 SHA）。
- **Node 覆盖**：`NODE_VERSION` 只能在 24.x 内选补丁（≥24.24.0）；major 固定为 24，即使传 `NODE_MAJOR=24`，25.x/26.x 也会被拒绝。
- **Worker**：从构建阶段复制的最新 Node 24 LTS（floor 24.24.0）二进制文件替换了 Ubuntu 24.04 apt 的 Node.js 18.x（后者不支持 `--disable-warning`）。

### Higress AI Provider API

通过 Higress 控制台 API 创建 `qwen` 类型的 Provider 时，必须包含带有 Qwen 特定字段的 `rawConfigs`，否则 API 会返回 "Missing Qwen specific configurations"。正确的请求体为：

```json
{
  "type": "qwen",
  "name": "qwen",
  "tokens": ["your-api-key"],
  "protocol": "openai/v1",
  "rawConfigs": {
    "qwenEnableSearch": false,
    "qwenEnableCompatible": true,
    "qwenFileIds": []
  }
}
```

对于 OpenAI 兼容的 Provider（DeepSeek 等），使用 `type=openai` 并在 `rawConfigs.apiUrl` 中指向该 Provider 的端点。这些都在 `manager/scripts/init/setup-higress.sh` 中自动处理。

### OpenClaw 技能格式

SKILL.md 文件**必须**包含 YAML front matter 块，否则 OpenClaw 无法发现它们：

```markdown
---
name: my-skill-name
description: 该技能的用途和使用时机
---

# 技能标题
...内容...
```

放置在 `<workspace>/skills/<name>/SKILL.md` 的技能会被自动发现（来源：`openclaw-workspace`）。

### OpenClaw 网关配置

`openclaw.json` 必须包含网关配置才能以无头模式运行：

```json
{
  "gateway": {
    "mode": "local",
    "port": 18799,
    "auth": { "token": "<some-token>" }
  }
}
```

缺少 `gateway.mode=local` 或 `gateway.auth.token`，OpenClaw 都会拒绝启动。

## 代码风格

- Shell 脚本：使用 `${VAR}` 语法，可复用逻辑封装为函数
- 配置模板：使用 `${VAR}` 占位符，每个字段添加注释说明
- 技能（SKILL.md）：必须包含 YAML front matter（`name` + `description`），自包含，含完整 API 参考和示例
- 测试：每个验收用例一个文件，引用共享 helper，使用断言函数

## 调试技巧

### 查看 Manager 日志

容器名称为 `agentteams-manager`（通过 `make install`）或 `agentteams-manager-test`（通过 `make test`）。

**v1.1.0+ 嵌入式安装：** 基础设施日志在 **`agentteams-controller`**，不在 Manager 容器内。

```bash
# Manager Agent
docker exec agentteams-manager cat /var/log/agentteams/manager-agent.log
docker exec agentteams-manager cat /var/log/agentteams/manager-agent-error.log  # OpenClaw 网关 stderr（OpenClaw Manager）
docker exec agentteams-manager bash -c 'cat /tmp/openclaw/openclaw-*.log' | jq .

# Higress / Homeserver（嵌入式 controller）
docker exec agentteams-controller cat /var/log/agentteams/higress-console.log
docker exec agentteams-controller cat /var/log/agentteams/tuwunel.log
```

### 查看 Replay 对话日志

```bash
# 运行 `make replay` 后，日志会自动保存
make replay-log

# 日志目录：logs/replay/replay-{timestamp}.log
```

### 检查 OpenClaw 技能加载情况

```bash
docker exec agentteams-manager bash -c \
  'OPENCLAW_CONFIG_PATH=/root/manager-workspace/openclaw.json openclaw skills list --json' \
  | jq '.skills[] | select(.source == "openclaw-workspace") | {name, eligible, description}'
```

### 进入容器交互式 Shell

```bash
docker exec -it agentteams-manager bash
```

### 检查 Higress 状态

```bash
# 登录（init 使用 "name"，login 使用 "username"）
curl -X POST http://localhost:18001/session/login \
  -H 'Content-Type: application/json' \
  -c /tmp/cookie \
  -d '{"username": "admin", "password": "your-password"}'

# 列出 Consumer
curl -s http://localhost:18001/v1/consumers -b /tmp/cookie | jq

# 列出路由
curl -s http://localhost:18001/v1/routes -b /tmp/cookie | jq

# 列出 AI Provider
curl -s http://localhost:18001/v1/ai/providers -b /tmp/cookie | jq

# 列出 AI 路由
curl -s http://localhost:18001/v1/ai/routes -b /tmp/cookie | jq
```

### 检查 MinIO 状态

```bash
mc alias set test http://localhost:9000 <user> <password>
mc ls test/agentteams-storage/ --recursive
```

### 常见问题

| 现象 | 原因 | 解决方案 |
|------|------|----------|
| `docker build` 期间 `git clone` 卡住 | 构建环境没有代理 | 通过 `DOCKER_BUILD_ARGS` 传递 `--build-arg http_proxy=...` |
| 健康检查返回 503 | `http_proxy` 拦截了 localhost 请求 | 设置 `no_proxy=localhost,127.0.0.1,::1` |
| OpenClaw: `SyntaxError: Unexpected reserved word` | Node.js 版本过旧 | 确保 Manager 使用 `openclaw-base` 镜像；Worker 使用构建阶段的 Node.js 24 |
| OpenClaw: `requires Node >=22.0.0` | 同上 | 同上 |
| `--disable-warning= is not allowed in NODE_OPTIONS` | Node.js < 21.3（如 Ubuntu apt 的 v18） | 确保 Worker 使用构建阶段的 Node.js 24，而非 apt 安装的版本 |
| OpenClaw: `gateway.mode=local` required | openclaw.json 中缺少网关配置 | 添加 `"gateway": {"mode": "local", ...}` |
| OpenClaw: `no token is configured` | 缺少网关认证 token | 添加 `"gateway": {"auth": {"token": "..."}}` |
| Higress: `Missing Qwen specific configurations` | `type=qwen` 需要 `rawConfigs` 字段 | 包含 `rawConfigs: {qwenEnableCompatible: true, ...}`——参见 `setup-higress.sh` |
| OpenClaw 未加载技能 | SKILL.md 缺少 YAML front matter | 添加 `---\nname: ...\ndescription: ...\n---` |
| `setup-higress.sh` 在重启时崩溃 | `set -e` + `curl -sf` 在"已存在"错误时退出 | 使用 `higress_api()` helper，它能优雅处理此情况 |
| Higress 在重启时重新执行 setup，重置 Consumer | 缺少 setup 标记文件 | 检查 `/data/.higress-setup-done`；仅在需要强制重新配置时删除它 |
