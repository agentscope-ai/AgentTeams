# AgentTeams v1.2.9

AgentTeams v1.2.9 引入一键部署 AI 研发小队，改进任务房间、工具回执和运行恢复。配套 Dashboard 为 v1.4.4。

## AI 研发小队与任务交付

- 从 Dashboard 团队页选择 GitHub 仓库和模型，由 AgentTeams 助手部署 Leader、分析、开发和测试角色。开发和用例设计可以并行。测试验证草稿 PR 的确切提交，通过后由开发将原 PR 转为待审核，Leader 在发起会话回告。
- 主任务共享一个任务房间，执行节点使用独立任务 ID。交接保留需求、阶段结论、产物版本与验收证据。返工保留原候选和审核意见。
- Dashboard 改进阶段进度、审批状态、文件预览及消息已读状态。只 @ 某些成员时，消息已读统计按接收范围计算。

[Core 任务协议](https://github.com/agentscope-ai/AgentTeams/pull/1678) · [Dashboard 小队部署](https://github.com/agentteams-group/agentteams-dashboard/pull/292) · [Dashboard 已读回执](https://github.com/agentteams-group/agentteams-dashboard/pull/311)

## 运行时、工具和模型

- Claude Code 和 DeepSeek Harness 纳入正式运行时支持。QwenPaw、Hermes、DeepSeek、Claude Code、Codex 共用任务交付和运行恢复协议。
- 改善模型流中止、Matrix 重连和工具回执恢复。工具失败、请求未发出和写入结果待核查使用各自的状态，避免重复执行结果未知的写操作。
- 大型 MCP 返回内容暂存在 Worker 本地，工具返回小型引用。正式交付继续使用任务文件。统一 Agent 和 Manager 的模型连接、MCP 分配与审批配置。

[Core 工具回执](https://github.com/agentscope-ai/AgentTeams/pull/1756) · [Harness 固定版本](https://github.com/agentscope-ai/AgentTeams/pull/1757) · [MCP 大结果暂存](https://github.com/agentscope-ai/AgentTeams/pull/1750)

## Trace 与安装

- 可从 Dashboard 按任务及 Agent 查询 Trace，查看模型生成、工具调用、用量与请求结果。长链路分段查询，轨迹详情按需展开。
- 1.2.9 安装入口支持 Higress 统一路由。新装默认 Manager 为 QwenPaw、Worker 为 Codex。升级保留既有数据和入口方式。Dashboard 提供独立入口与 `/dashboard` 统一入口镜像。
- 官网默认安装版本继续为 v1.2.8。镜像 `latest` 与官网默认版本将在后续确认后更新。

[Core Trace](https://github.com/agentscope-ai/AgentTeams/pull/1755) · [Dashboard Trace](https://github.com/agentteams-group/agentteams-dashboard/pull/319) · [完整变更](https://github.com/agentscope-ai/AgentTeams/compare/v1.2.8...v1.2.9)

## 已知问题

- Hermes 的部分任务阶段 Trace 缺少团队标识，Dashboard 按任务查询时可能漏掉这些阶段。
