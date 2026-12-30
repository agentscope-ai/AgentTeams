# Task 角色指引与升级回归

## 运行边界

Task 的角色来自可信运行时。Core 的 `role_actions` 同时供原生调用、MCP 调用和工具声明使用。Manager、Leader、Worker、远程成员分别保留 6、17、7、7 个动作。旧参数和 Controller 生命周期保持兼容。未知角色没有可执行动作。

`plugins/teamharness/skills/team/task-management/SKILL.md` 是指引源文件。构建和运行时通过 `role_instructions` 选择段落。角色固定时，各阶段使用相同的 Task 指引。Leader 保留管理员直接委托、规划、验收、修订、恢复和完成。Worker 及远程成员保留执行和产物读取。任务快照、审批和交付回执仍按事件注入。新增二级标题时需明确归属角色并检查构建产物。

Persist 只在已有授权范围内跟进。延期等待审批不增加停滞次数。提交后优先核对审核通知，执行结果不确定时先查代次、回执和已有副作用。全部步骤完成之后仍须验证目标。停止监控和撤销主任务是两个独立操作。

## 历史记录

Controller 启动时在后台读取共享目录与各团队的 `projects/<id>/meta.json`。只在存储支持严格条件创建时写入同一范围的 `tasks/legacy-<id>/meta.json`。冲突时保留现有数据，跳过已删除、标识冲突或结构无效的记录。发现存储异常后最多重试两次。重启可重新扫描。

归档列表使用 `scope=archived`。`task_kind=history` 只展示原始状态、标题与内嵌步骤，未完成状态映射为 blocked。旧文件和原始记录留在原位。禁止用历史步骤 ID 查询现行执行、恢复旧审批、重建房间、启动监控或重派工作。回退时保留原记录与快照。

## 复验

在两个版本上使用同一份 `scripts/evaluate_task_decisions.py`。安装 Ollama 并准备 `qwen3:1.7b` 后执行以下命令。

```sh
python3 scripts/evaluate_collaboration.py
python3 scripts/evaluate_task_decisions.py
python3 scripts/evaluate_task_decisions.py --check
```

首条运行 Controller 场景并统计静态上下文。后两条使用本地模型、温度 0、固定种子和按角色约束的动作枚举，逐条输出 JSON。比较时按 case 对齐，分别统计命中数与 input_tokens 总和。该实验只检查下一步动作选择，不执行工具，不能衡量参数、交付质量或端到端成本。

以 Core `a57ed897c` 为基线，24 条调优回归由 20 条命中升至 24 条，输入从 240070 降到 200898 token。独立的 12 条复核前后均命中 9 条，输入从 120046 降到 100460 token。两个版本均未正确处理插入翻译步骤、启动持续跟进和修改未开始步骤的地址。不能据此推断整体任务成功率提升。
