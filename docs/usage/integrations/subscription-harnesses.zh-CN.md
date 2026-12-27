# 在 Docker 上使用 Google Antigravity 和 Qoder 订阅

[English](subscription-harnesses.md) · [Google 授权和模型选择](antigravity.md) · [Qoder 验证记录与限制](../../design/qoder-harness.md)

创建 Worker 时直接选择运行时，无需提前创建 Higress 模型连接。每个成员单独登录。同一账号登录多个成员时，共用该账号的订阅额度。其他成员仍可通过网关使用模型。

| Harness | 运行时 | 支持角色 | 手机授权 |
|---|---|---|---|
| Google Antigravity | `antigravity` | Manager、负责人、成员 | 通过官方 CLI 提供的链接登录 Google，将一次性验证码填回安全卡片 |
| Qoder | `qoder-subscription` | 负责人、成员 | 打开 Qoder 官方链接，确认设备授权 |

## Docker 安装与升级

v1.3.2 镜像发布后，使用配套安装器新装或升级，控制端会为两种运行时选择与 Core 同版本的镜像。自定义镜像仍按原配置使用。Qoder 仅支持负责人和成员。请使用未启用 Matrix 端到端加密的 Docker 实例。

## 发布前本地构建

当前本地测试需要自行构建镜像，搭配支持对应登录卡片的 Dashboard 和 Docker 控制端，使用未开启端到端加密的 Matrix 房间。将两个 Harness 仓库与 Core 放在同级目录，按 [Core 构建配置](../../../.github/workflows/publish-harnesses.yml) 选择对应版本，在 Core 根目录执行以下命令。

```sh
git submodule update --init deepseek-harness
make build-agentteams-controller LOCAL_CONTROLLER=agentteams/controller:local
docker build --build-context at=. -t agentteams/antigravity:local ../agentteams-harness-antigravity
docker build --build-context at=. --build-arg CONTROLLER_IMAGE=agentteams/controller:local -t agentteams/qoder:local ../agentteams-harness-qoder
```

在配套的 Docker 控制端设置 `AGENTTEAMS_ANTIGRAVITY_IMAGE=agentteams/antigravity:local` 和 `AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE=agentteams/qoder:local`。只使用一种时仅需设置对应变量。构建命令不会自动升级正在运行的实例。

## 用手机完成授权

1. 在 Dashboard 创建 Worker，或在 Manager 私聊中要求创建对应订阅类型的 Worker。无需填写 API Key。
2. 等 Worker 启动，打开授权卡片，用手机完成上表中的操作。Google 也可从「模型连接」进入。验证码只填入安全卡片，请勿发到聊天或群里。
3. 链接过期后重新申请。显示已连接后，发一条短消息确认模型可用。

Qoder 使用账号默认模型，已移除原有的 `qoder` 网关选项。订阅模式下开启自动审批也不会开放 Shell。研发团队可让 Qoder 编写或审查文件，交给支持命令执行的成员构建和测试。需要用户决定的业务问题仍会等待答复。

以上命令适用于新建测试成员。已迁移工作区提示词的成员需要带有效版本和提示词能力标记的镜像才能切换，详见[提示词迁移规则](../../design/agent-prompt-workspace.md)。
