# 主任务持续模式（Persist）

持续模式让 Leader 持续跟进一个自然语言目标。默认关闭。每个主任务同时保存一个目标，停止跟进后任务仍可继续。任务完成或取消后停止巡检。已发出的外部操作不会被撤销。

## 设置与查看

团队管理员可在主任务房间直接对 Leader 说「开启持续模式，等两份报告都返回，核对统计口径一致后告诉我」，或「关闭持续模式，保留任务」。目标应写清对象、验收条件、可执行的动作和权限边界。只有管理员主动要求时才开启或改写目标。

Web、iOS、Android、macOS 的任务详情和 watchOS、Wear OS 的最近任务详情提供设置与关闭入口。iOS 聊天框仅在开启时显示动态图标和进度，独立占用输入区的一行。步骤数来自任务节点，不能代表外部目标已经达成。

## 截止时间与 Token 预算

在任务房间明确告诉 Leader「跟进到北京时间 2030 年 5 月 1 日 18 点，最多使用 50000 个 Token」。也可以直接调用 CLI。

```sh
agt task persist main --team alpha --mode follow_up --goal '等待两份报告并核对数字' \
  --deadline '2030-05-01T18:00:00+08:00' --max-tokens 50000
```

- Task API 与 Leader 工具的字段是 `deadline`（带时区的 RFC3339 时间）和 `maxTokens`（正整数）。两者均可省略，同时设置时先到者生效。没有巡检次数上限。修改目标时省略的限制继续有效，修改时间或额度沿用原计量起点。需要清空限制时先关闭再重新开启。
- 到期后任务详情返回 `expired`。Controller 停止安排巡检，Harness 拒收超时通知。达到已上报的预算时状态为 `budget_reached`。两者均保留主任务和产物，不取消已派发的工作，也不代表目标达成。
- Token 预算要求配置 Langfuse。Controller 在拟唤醒时读取从首次设置预算起、可见且带该主任务和团队标识的模型调用，累计 GENERATION 的总 Token，排除工具和父级重复统计。没有历史调用可以开始首次检查。查询失败、已知数据不完整或上次唤醒后用量没有增长时，状态为 `usage_unavailable`，暂缓新唤醒并重试计量。未配置后端时拒绝开启带预算的跟进。
- 预算只控制下一次自动巡检。已在运行的模型调用、独立任务调度、未打标的调用和遥测延迟都可能使实际消耗超出预算。要限制账单还需在模型网关进行请求级配额控制。

## 存储和调度

1. 客户端或 Leader 的 Task 工具通过 `POST /api/v1/tasks/{id}/persist?team=...` 写入 `{"mode":"follow_up","goal":"…"}`。目标最多 8192 字节，留空时采用任务标题。Core 在对象存储 `teams/<team>/shared/tasks/<mainTaskID>/meta.json` 的 `persist` 中保存模式、目标、配置代次 generation、状态和最近观测。相同配置重复开启保留代次，目标改变会生成新代次。关闭使用 `{"mode":"off"}`。客户端退出不影响巡检。
2. QwenPaw、Hermes、DeepSeek Harness、OpenHuman、Codex 和 Claude Code 共用 Leader 健康进程的 PersistLoop、Task 工具协议及回执校验，各自适配原生会话。Controller 的活跃任务内存索引可从主任务元数据重建。
3. Harness 每 5 秒尝试读取 `GET /api/v1/tasks/persist/active`，检查任务节点和验收状态。首次及任务状态变化时触发唤醒。状态不变时从 60 秒开始退避，正常执行中的节点从 180 秒开始，最长 300 秒。约每 60 秒刷新观测。连续两个退避周期未见节点变化时，给 Leader 停滞提示，先核查回执和审批，避免重复派发。发现授权范围内的工作缺口时，用主任务的 `amend` 追加必要步骤并保留已有结果。
4. Core 校验归属、配置代次和上一份指纹，条件写入观测及待发通知。Harness 校验内部 Matrix 事件的房间、身份、投递标识和当前配置。定时轮只能关闭对应任务的当前代次，不能改目标或新开监控。手动关闭后旧通知失效。
5. Leader 逐项对照用户目标、授权和最新证据，决定继续、等待或关闭跟进。外部反馈不能授予权限。停止跟进与完成任务是两个动作。Controller 不判断业务结果，不额外拦截原有结单流程。Leader 仍可能误判并提前结单。

## ProjectFlow 退役评估

新协作可以直接使用 Task。用 `plan` 组织并行和依赖，用 `amend` 追加步骤，用验收、返工、恢复和 `complete` 交付结果。需要跨轮跟进时加上 Persist。这个路径无需先创建 Project，也无需预先定义迭代模板。

删除独立执行入口之前还要处理以下差异。

| 当前入口 | 退役条件 |
| --- | --- |
| Project 的暂停、恢复、重排、节点取消 | 迁移 Dashboard 和 CLI 调用，验证暂停期间不再派发新节点。关闭 Persist 只会停止巡检，不能替代暂停执行。 |
| ProjectFlow 的 `plan_loop`、`ready_loop_nodes`、`record_loop_iteration` | 将目标型循环迁到 Task。对要求固定模板、迭代记录或确定性停止条件的调用，明确终止支持或提供等价行为，不能把巡检视为一次业务迭代。 |
| Project 历史、信号、审批和请求方回报 | 拆开查询与执行。确认历史读取范围、在途项目处理及回报去重后再删除写入口。 |

例如，`manager/agent/AGENTS.md` 仍要求多 Worker 项目建立 Project 房间，Dashboard 的 `src/app/api/agentteams/projects/` 仍代理项目管理接口。建议先统一这些入口的任务路由，迁走管理及回报调用后，再移除 ProjectFlow 工具、技能和 Project Loop 调度。Worker 的自定义健康检查循环不在此范围内。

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
