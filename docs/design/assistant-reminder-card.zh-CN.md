# 主动提醒卡片 v1

Manager 和 Team Leader 通过 `agt assistant send --file` 的顶层可选字段 `card` 提供公开内容。Controller 校验并将它放到 Matrix 事件的 `content["org.agentteams.assistant_reminder"].card`。原有 requestId、recipient、title（助手名称）和 kind 保持不变。消息仍是 m.room.message / m.text，body 保留完整公开正文，兼容旧客户端。

以下是 card 的示例。

```json
{
  "version": 1,
  "headline": "新版主动提醒可以体验了",
  "preview": "展开卡片查看测试建议。",
  "contextSummary": "你最近在对比各端的提醒体验。",
  "sources": [{"label":"项目主页","url":"https://github.com/agentscope-ai/AgentTeams"}],
  "actions": [{"label":"生成回归清单","draft":"请帮我整理一份回归清单。"}]
}
```

- version 固定为数字 1。headline 和 preview 必填，上限分别为 80 和 240 个字符。
- contextSummary 可选，最多 400 字。综合上下文概括提醒依据，不绑定某条历史消息。不得复制私有 summary 或其他隐私信息。
- sources 最多 5 个，每项包含不超过 80 字的 label 和不含用户凭据的 HTTPS 地址 url，地址最长 2048 字节。
- actions 最多 1 个，每项包含不超过 24 字的 label 和不超过 500 字的 draft。客户端仅填入空闲输入框，禁止自动发送和执行。没有操作时省略字段。
- 跳过提醒时不带 card。需要用户决策的编号选项沿用原有交互。重试应复用原回执中的 card 和正文，禁止变更已准备的内容。
- 客户端按 recipient 识别当前用户收到的提醒。默认显示标题、摘要与时间，展开后显示正文、可选依据和来源。没有 card 或遇到未知版本时用正文预览，不解析未知操作。来源和操作缺失时隐藏对应区域。
