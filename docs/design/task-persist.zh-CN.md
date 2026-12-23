# 主任务持续模式（Persist）

持续模式让 Leader 持续跟进一个自然语言目标。默认关闭。每个主任务同时保存一个目标，停止跟进后任务仍可继续。任务完成或取消后停止巡检。已发出的外部操作不会被撤销。

## 设置与查看

团队管理员可在主任务房间直接对 Leader 说「开启持续模式，等两份报告都返回，核对统计口径一致后告诉我」，或「关闭持续模式，保留任务」。目标应写清对象、验收条件、可执行的动作和权限边界。只有管理员主动要求时才开启或改写目标。

Web、iOS、Android、macOS 的任务详情和 watchOS、Wear OS 的最近任务详情提供设置与关闭入口。iOS 聊天框仅在开启时显示动态图标和进度，独立占用输入区的一行。步骤数来自任务节点，不能代表外部目标已经达成。

## 存储和调度

1. 客户端或 Leader 的 Task 工具通过 `POST /api/v1/tasks/{id}/persist?team=...` 写入 `{"mode":"follow_up","goal":"…"}`。目标最多 8192 字节，留空时采用任务标题。Core 在对象存储 `teams/<team>/shared/tasks/<mainTaskID>/meta.json` 的 `persist` 中保存模式、目标、配置代次 generation、状态和最近观测。相同配置重复开启保留代次，目标改变会生成新代次。关闭使用 `{"mode":"off"}`。客户端退出不影响巡检。
2. QwenPaw、Hermes、DeepSeek Harness、OpenHuman、Codex 和 Claude Code 共用 Leader 健康进程的 PersistLoop、Task 工具协议及回执校验，各自适配原生会话。Controller 的活跃任务内存索引可从主任务元数据重建。
3. Harness 每 5 秒尝试读取 `GET /api/v1/tasks/persist/active`，检查任务节点和验收状态。未派发、暂停、受阻、忙碌或未就绪可延后，慢请求会拉长间隔。首次及任务状态变化时触发唤醒。状态不变时下一次唤醒从 5 秒逐步倍增至最多 300 秒，约每 60 秒刷新观测。外部证据由被唤醒的 Leader 用已有工具查询，因此外部变化可能延后发现。
4. Core 校验归属、配置代次和上一份指纹，条件写入观测及待发通知。Harness 校验内部 Matrix 事件的房间、身份、投递标识和当前配置。定时轮只能关闭对应任务的当前代次，不能改目标或新开监控。手动关闭后旧通知失效。
5. Leader 逐项对照用户目标、授权和最新证据，决定继续、等待或关闭跟进。外部反馈不能授予权限。停止跟进与完成任务是两个动作。Controller 不判断业务结果，不额外拦截原有结单流程。Leader 仍可能误判并提前结单。

## 本地验收

以下对话仅用于测试，运行时使用同一个 follow_up 模板。

- 作者场景。「跟进我提交的 #42，按管理员意见修正并跑测试，等管理员合并后再结单，不要自行审批或合并。」
- 审核场景。「审核小林提交的 #42。只允许改 answer.txt，内容必须为 42 并以换行结束。最新版测试全绿、没有未解决讨论时，允许你审批并合并这一条。版本变了必须重新审核。」

在 Core 仓库执行以下命令，需要 Go、Python 3 和 Git。

```sh
cd agentteams-controller
AGENTTEAMS_TEST_PERSIST=1 go test -count=1 -v ./internal/server -run TestPersist
```

用例运行本地 agt、HTTP 处理器、巡检、通知发件箱与回执校验，并在临时 Git 仓库提交和合并。六种运行时路由各回放两组预设决策。管理员、外部评审和 Matrix 服务由夹具模拟，时间加速。加上 `AGENTTEAMS_PERSIST_INTERACTIVE=1` 可在终端按目标和证据手动决策。这些测试不访问真实 PR，也不衡量六种模型的自主决策准确率。
