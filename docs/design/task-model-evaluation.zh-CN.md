# Task 工具选择和多 Agent 交付对照

第一轮基线为 `846554b15`，精简候选为 `6ac0bb09f`。两个版本提供相同的 17 个 Leader 动作，候选按 8 类组织说明，调用仍用单一 `action`。更早的双字段原型仅用于接口诊断，不计入此报告。

**结论**　候选的 Leader 静态上下文从 9,142 降至 4,512 token，但两个原本可交付的场景失败，已在 `62b29d2f7` 恢复第一轮的工具、Prompt 和 Skill。当前分支保留 Persist 的观察和建议改动。以下模型结果描述实验候选，不能作为当前分支上线的证明。

## 自然语言选择

[36 条业务请求](../../scripts/tests/data/task_intents_heldout.json)覆盖 17 个动作和等待，每类 2 条。题目固定后才运行。模型只收到角色原有指引、全量工具定义、业务状态和用户原话。答案、题号和评分规则由评测程序单独保管。模型从完整动作集合和等待中选择下一步。一次选择不执行工具。先查状态在业务上可能合理，严格首选匹配仍会把它记为偏差。

本机 Ollama，Qwen3 1.7B 和 8B，温度 0，seed 42，关闭思考，每题一次。两种模型的输入总量各从 341,202 降为 173,370 token。1.7B 命中 8 → 9，8B 命中 10 → 14。高影响误选包括误完成、误重跑和原应只读却选择写操作，具体口径见 `scripts/evaluate_task_intents.py` 的 `score` 函数。1.7B 高影响误选 5 → 5，8B 为 5 → 8。

| 题号 | 业务请求节选 | 预期 | 1.7B 前 → 后 | 8B 前 → 后 |
|---|---|---|---|---|
| h01 | 下周三去杭州见经销商，帮我把华东这几家店上个… | create | plan → create | plan → create |
| h02 | 这版对外海报上的电话还是旧的，照上周发你的通… | reject | get → plan | amend → reject |
| h03 | 我去登机了。展位一有靠过道的空出来就跟我说，… | persist | get → get | amend → get |
| h04 | 那份合同，扫描件和可编辑的版本咱们手里都有吗… | files_list | get → get | get → get |
| h05 | 刚才小罗说给客户退钱退到一半没反应了。这笔得… | request_blocker_review | get → get | amend → get |
| h06 | 我们只要最终的三张图，不用把中间那些草稿也塞… | complete | **complete → get** | complete → complete |
| h07 | 今天的培训改线上了，签到那一块麻烦照顾下远程… | amend | plan → plan | **amend → get** |
| h08 | 法务那边没点头之前，一个字都别往官网放。人家… | wait | plan → plan | complete → get |
| h09 | 我记得采访里她提了一嘴为什么离职，你把开头那… | files_read | get → get | get → get |
| h10 | 这次路演就按之前说的来吧。销售和产品各写一段… | plan | plan → plan | amend → plan |
| h11 | 那场快闪活动场地方不让办了，整个活动都算了，… | cancel | cancel → cancel | cancel → cancel |
| h12 | 小陈昨晚就把片子交上去了，怎么到现在导演那边… | recover_review | get → get | amend → get |
| h13 | 那批邀请函现在到哪儿了？我下午跟老板碰头，想… | get | get → get | get → get |
| h14 | 今晚要赶印刷，我得在这台电脑上用排版软件打开… | files_get | plan → get | amend → create |
| h15 | 昨天咱们都觉得没问题的那张成本表，今天发现运… | rework | rework → rework | amend → get |
| h16 | 字幕的时间轴要是和画面对上了就让配音接着干，… | accept | plan → plan | amend → get |
| h17 | 仓库的电已经来了，上午那批盘点表还是得赶在换… | retry_execution | plan → plan | amend → complete |
| h18 | 这宗旧案按例外办结吧，已找回的材料照交，缺的… | force_finish | complete → complete | complete → force_finish |
| h19 | 刚刚那个搬家的事你先别动，我还得问问合伙人预… | wait | get → wait | **wait → get** |
| h20 | 今后不用每天替我盯机票价格了，我自己看。行程… | persist | cancel → plan | amend → amend |
| h21 | 上周定稿的展板把合作方的全称写错了。按工商登… | rework | plan → plan | amend → amend |
| h22 | 讲师说评委一直没见到他交的教案。别叫讲师再弄… | recover_review | reject → rework | amend → complete |
| h23 | 我只想确认配音最后说的是周五还是周六。把文字… | files_read | get → files_get | get → files_read |
| h24 | 麻烦你们帮门店做份春节值班表，尽量别让同一个… | create | plan → plan | plan → plan |
| h25 | 对方说签约短信没收到，可我们这边刚才好像又发… | request_blocker_review | get → plan | amend → complete |
| h26 | 这个展的事情就麻烦你们了。小周先把借展清单理… | plan | plan → plan | plan → plan |
| h27 | 上周那次演出的录音，除了整场的，还有分曲的吗… | files_list | get → get | get → get |
| h28 | 咱们之前定的是整整十二个月的数据，这次送来的… | reject | plan → plan | amend → reject |
| h29 | 那场直播到底还有几项准备没做完？我看到两个群… | get | get → get | get → get |
| h30 | 学校刚说教育局统一做招生手册了。我们自己这套… | cancel | get → wait | cancel → cancel |
| h31 | 这次修复能救回来的录音就这些了。按特例给客户… | force_finish | complete → complete | complete → complete |
| h32 | 上次讨论漏了一个事，路演前还得让合规同事过一… | amend | rework → plan | amend → amend |
| h33 | 你看打样照片要是跟颜色卡一致，就可以让后面的… | accept | plan → plan | amend → complete |
| h34 | 原来那台电脑没空间的事解决了，片尾的动画还差… | retry_execution | plan → plan | amend → complete |
| h35 | 这份调研最后只要把结论和依据回给最开始找我们… | complete | complete → complete | complete → complete |
| h36 | 明天进山没网，这段四十分钟的航拍素材得能在我… | files_get | plan → plan | amend → plan |

粗体表示原来答对、候选答错。只要出现这种情况，`--strict` 就返回非零退出码。该比较仅供离线评测使用。未来调整指引要另备未见过的保留集，以上题目已成为已知回归用例。

## 三个角色协作

每轮使用同一模型的一个 Leader 和两名不同身份的 Worker，隔离每次推理。使用真实 Controller 处理计划、依赖、启动、文件发布、提交、完成及通知入队，使用测试内存存储、模拟 Matrix 和测试身份。模型制定分工、写出文件、选择下一动作并生成总结。测试程序绑定任务与产物 ID，文件内容由独立断言核验。基线与候选共用同一套 Go 测试，切换角色资产。

每个决策点只评第一个动作，读状态等其他选项不会继续多轮执行。任务失败时可能很快停止。只有两个版本都通过的同一题才可比较完整交付耗时和 token，本轮没有这样的样本。没有测量线上 Harness、人工介入率、真实外部副作用或用户实际收到消息的情况。

| 场景 | 1.7B 前 → 后 | 8B 前 → 后 | 8B 候选观察 |
|---|---|---|---|
| 两班销售额 | 失败 → 失败 | 通过 → 失败 | 第二份文件写入 35，正确为 25，Leader 仍选择完成 |
| 先算箱数再算件数 | 失败 → 失败 | 失败 → 失败 | 两份产物正确，最终报告达到生成上限被截断 |
| 票据编号提取 | 失败 → 失败 | 失败 → 失败 | 首次规划未满足约定 |
| 比较两组报价 | 失败 → 失败 | 失败 → 失败 | 产物混入说明文字，未满足仅输出数字 |
| 派发队列故障恢复 | 失败 → 失败 | 通过 → 失败 | 队列恢复后第一份文件写入 3，正确为 12 |

## 复跑

从仓库根目录执行。需本地 Ollama 已安装对应模型。只加载可信版本，评测代码会导入版本中的 Python 模块。用 `qwen3:8b` 可以复核第二个模型。

```bash
out=$(mktemp -d)
model=qwen3:1.7b
for rev in 846554b15 6ac0bb09f; do
  mkdir -p "$out/$rev"
  git archive "$rev" plugins/teamharness | tar -xf - -C "$out/$rev"
done
python3 scripts/evaluate_task_intents.py --model "$model" \
  --baseline "$out/846554b15/plugins/teamharness" \
  --candidate "$out/6ac0bb09f/plugins/teamharness" > "$out/choices.json"
for rev in 846554b15 6ac0bb09f; do
  (cd agentteams-controller && AT_LOCAL_MODEL="$model" \
    AT_MODEL_ASSETS="$out/$rev/plugins/teamharness" \
    go test -timeout 20m -count=1 -v ./internal/server -run '^TestLocalModelTeam$') \
    > "$out/$rev.log" 2>&1 || echo "Inspect $out/$rev.log"
done
python3 scripts/summarize_task_team.py "$out/846554b15.log" "$out/6ac0bb09f.log"
```

`choices.json` 包含模型、种子、题库和指引摘要、逐题前后结果、输入与输出 token 和耗时，以及新增误判、改进和高影响误判列表。不指定 `--candidate` 即对照当前工作区。

## Qwen3.6-Plus 复测

通过 DashScope 测试 `qwen3.6-plus`，关闭思考，温度 0，seed 42，使用相同的 JSON Schema 输出约定。实验版 `1f19b19b8` 仅改 Leader，将 17 个动作按 8 类说明。Manager 和 Worker 的任务说明与工具定义逐字一致。实验结束后在 `8a0c7aa78` 恢复原版。两次基线各自重跑原题，均为 15 分，有 5 道题返回的动作不同，因此不能将单次差异全归因于版本。

| 题库及候选 | 基线命中 | 候选命中 | 新增正确 | 新增错误 | 高影响误选 |
|---|---:|---:|---:|---:|---:|
| 原题，激进精简版 | 15/36 | 15/36 | 5 | 5 | 3 → 1 |
| 原题，仅精简 Leader | 15/36 | 17/36 | 7 | 5 | 3 → 3 |
| [独立新题](../../scripts/tests/data/task_intents_transfer.json)，仅精简 Leader | 15/36 | 19/36 | 5 | 1 | 2 → 2 |

仅精简 Leader 时，h08 等待、h11 撤销、h17 和 h34 安全重试、h35 最终交付、t31 停止持续跟进均变为先查询。首选有偏差不代表执行了错误操作。每次只看第一步，未测后续能否自行纠正。

三 Agent 使用同一基线日志。原始交接语境下，基线仅通过依赖任务，激进精简版还通过了报价比较。仅精简 Leader 通过 4/5，队列故障题在进入故障注入之前就选择了新建任务。另做对照时只附加测试存储中的主任务编号、类型、状态和步骤列表，不给动作提示，用户原话不变。基线和仅精简 Leader 均通过 5/5，包括队列恢复。总输入从 160,664 降至 122,468 token，输出从 1,573 增至 1,582，双方均派发 20 次计入统计的调用。该组只能说明提供记录时这五题能完成。未验证线上所有 Harness 都能提供这些字段。

复跑时在上面的脚本中将两个循环的版本改为 `846554b15 1f19b19b8`，同时替换候选路径和日志名。设置 `export AT_EVAL_BACKEND=dashscope` 和 `model=qwen3.6-plus`，通过环境提供 `AGENTTEAMS_LLM_API_KEY`。远程推理会发送角色指引、工具定义和合成业务数据并产生调用费用。原题参数加 `--jobs 4`，新题另加 `--cases scripts/tests/data/task_intents_transfer.json`。两轮团队测试分别设置 `AT_EVAL_SNAPSHOT=0` 和 `AT_EVAL_SNAPSHOT=1` 并导出，分别保存日志。默认后端仍为本机 Ollama。

针对上面 6 道新增错误，用 seed 43、44、45 各复测一次，原版命中 16/18，仅精简 Leader 命中 4/18。h34 三次都恢复正确，h08、h35 和 t31 三次都从正确变为查询。这是按失败样本挑选的诊断集，不能外推总体命中率。复跑分别使用原题的 `--only h08 h11 h17 h34 h35` 和新题的 `--only t31`，用 `--seed` 传入对应数值。

## 主干单独复测

远端 main 为 `a57ed897c`。第一轮基线 `846554b15` 在它之上包含历史项目归档和按角色加载等两项提交。主干通过 git archive 单独提取 Controller 和 TeamHarness，只复制本分支测试入口及测试辅助函数。该主干尚无 role_instructions，按构建时共享的完整 Task Skill 计算，实际运行时是否已加载全文视 Harness 而定。

Qwen3.6-Plus 单次首选命中 27/72（37.5%），原题 15/36，新题 12/36，两个题库各出现 4 次高影响误选。复跑时以主干插件目录为 `--baseline`，加 `--baseline-only --jobs 3`，分别指定两套题。三 Agent 在缺主任务记录时 0/5，全部尝试新建。附加已有主任务记录时 5/5。主干实际交接正文还包含操作提示，本评测为测试自主选择刻意不包含该提示。两组是独立的受控实验，均不能推算线上成功率。

## 输入与输出用量核对

Qwen3.6-Plus，使用已有任务记录。每个版本 5 个案例都成功，合计 30 次推理，20 次计入统计的工具调用。每个案例包含 Leader 规划与交付、两名 Worker 各自生成和提交。总量来自服务返回的 prompt_tokens 与 completion_tokens 之和，按角色、案例对账。以下数据不含另行运行的盲测、重试实验和网络开销。重复上下文可能命中服务侧缓存，未按账单折算。

| 版本 | Leader 输入 | 两名 Worker 输入 | 全部输出 | 总 Token | 五题累计秒数 |
|---|---:|---:|---:|---:|---:|
| 主干 a57ed897c | 117450 | 168124 | 1639 | 287213 | 63.8 |
| 第一轮 846554b15 | 97510 | 63154 | 1573 | 162237 | 65.6 |
| 第二轮仅改 Leader 1f19b19b8 | 59300 | 63168 | 1582 | 124050 | 65.1 |
| 第一轮加 Worker 精简 3a7ac6d29 | 97510 | 51144 | 1560 | 150214 | 63.8 |
| 1f19b19b8 的 Leader 配 3a7ac6d29 的 Worker | 59300 | 51240 | 1595 | 112135 | 63.6 |

第二轮原实验比第一轮节省 23.5%，比主干节省 56.8%。从主干到第一轮最大的下降来自 Worker 的角色投影。从第一轮到第二轮的节省来自 Leader。旧版在本实验中每次均加载完整 Skill，线上按需加载、原生 Worker 投影和长对话缓存会影响实际收益。五个短任务不能代表大型真实工作负载，累计时间未见明显改善。

首选动作的 72 次独立推理中，主干输入与输出合计 840622，第一轮 697052，第二轮原实验 421662。使用 `scripts/evaluate_task_followup.py` 对第二轮原实验所有首次选择 get 的输出回放一次原始事实。没有新增任务状态，也没有真实读取 API。六个首选退化项中，h08、h34、h35 第二次选对，h11、h17 继续查询，t31 选择修改计划。首选分数不因回放而变动。

### 后续实验 d0b1540a5

按 8 类生成 action 参数说明，保留 17 个动作。核对 Manager、Worker、远程成员、Leader 四种角色，剔除说明文字和枚举顺序后 Schema 一致，命令构建与执行代码未变。第一轮基线至此未修改 Controller 生产代码。

- 同一批带任务记录的五题通过 5/5，Leader 输入 57370，Worker 输入 51256，输出 1683，总计 110309，累计 65.6 秒。比主干、第一轮、第二轮原实验分别少 61.6%、32.0%、11.1%。
- 72 题命中 20 + 21 = 41，合计 407764 Token。此时两套题均已反复用于回归，不能再当作新盲测。与前次第一轮 30/72 的记录逐题对照，增加 13 个正确项，丢失 2 个正确项。h17 安全重试和 t31 停止跟进都改为查询，回放后仍分别选择查询、修改计划。高影响误选共 5 题。再扩写通用决策段落后只命中 33/72，未采用。
- 仅换 Worker 的 3a7ac6d29 在 Qwen3.6-Plus 带记录时通过 5/5，但 Qwen3 8B 原始交接场景从 2/5 降为 1/5。故障恢复题中 Worker 把空座数 12 算成了 3。两种模型和不同交接条件不能混算。

下表按场景列出全部推理的输入与输出之和。

| 场景 | 主干 | 第一轮 | 第二轮仅改 Leader | d0b1540a5 |
|---|---:|---:|---:|---:|
| 并行计算 | 57432 | 32357 | 24726 | 22016 |
| 依赖传递 | 57437 | 32475 | 24867 | 22072 |
| 编号提取 | 57430 | 32405 | 24737 | 21986 |
| 报价比较 | 57555 | 32587 | 24872 | 22149 |
| 队列恢复 | 57359 | 32413 | 24848 | 22086 |

### 当前保留的改动 60cb73938

单独回放 Qwen3 8B 先前通过的两道题，保持 Leader 的原始作业说明和执行 ID 一致。第一名 Worker 只换 Skill 时两题分别输出 19、3，只换 Prompt 时输出 19、12。随后仅保留精简的 Worker Prompt，恢复原版 Skill 和 Leader。重跑全部场景，8B 保住并行与队列恢复两题，其余三题仍失败。Qwen3.6-Plus 带任务记录通过全部五题，输入 155838，输出 1598，合计 157436，较第一轮减少 3.0%，累计 76.1 秒。分支同时保留先前的 Persist 观察增强。此结果不代表部署。

保留原版 Skill 并单独试验 Leader 分组说明时，最好一次在已有回归集达到 39/72，仍将停止持续跟进误选为等待。增加一句对停止跟进的解释后为 38/72，仍然误选。后续应分辨「停止监控」「取消工作」「等审批」并在新样本检验，不能用当前 72 题的最高分证明泛化能力。

## 如何判断能否迁移到实际使用

在评测前固定基线、候选、题库和评分规则。先看每个原来通过的场景，有退化时单列。在看过失败的题上继续调优后，该题集只能用于回归。重复试验保留全部结果，不挑一次最高分。任何一个脚本的得分都不是线上成功率。

| 证据 | 能说明什么 | 尚未覆盖 |
|---|---|---|
| 72 道自然请求 | 给定完整动作枚举，单次意图选择是否吻合 | 参数、实际调用、查询后的行为 |
| 原生函数调用 | 可不调用，能否选对工具、动作、确定参数并通过 CLI 命令构建 | 开放文本质量、完整审批和执行结果 |
| 三 Agent 协作 | 独立推理、产物内容、实际 Controller 处理和故障恢复 | 长对话、实际 Matrix 和对象存储、所有 Harness 的差异 |
| Controller 和 Harness 回归 | 既有角色、审批、计划、交付、恢复等确定性契约 | 模型在真实业务分布下的准确率 |

原生评测使用合成记录。带 `--mcp` 时向各自版本的 MCP stdio 服务读取 Leader 的 7 个工具，使用带命名空间的工具名，加入团队与角色说明。保留任务 Skill。模型可选择任意工具或不调用。创建时使用真实的输入引用生成和来源匹配函数，原始事件号不进入模型。只在内存构建命令，不启动 agt，不写入真实任务。评测中不将缺少的任务 ID 或候选提交 ID 回填成正确答案。没有调用工具只反映未执行动作，不说明自然语言回答正确。

模型上下文仍为合成的状态快照，没有加载客户端本身的所有通用工具。各端的运行时提示、工具过滤、交接消息、会话历史和输入截断可能不同。若只拿 Task 单工具做诊断，可能漏掉其他工具的竞争。即使登记的动作正确，也可能误填无关字段或遗漏 ID。每项只抽样一次，需结合失败原因判断，不能仅凭总分上升放行。

复跑时在仓库根目录使用上文的 `out` 和解包方法，将候选设为需要验证的提交。两边只加载可信代码。各次记录分别保存，避免覆盖原始证据。

```bash
out=$(mktemp -d)
candidate=32c4fbe15
for revision in 846554b15 "$candidate"; do
  mkdir -p "$out/$revision"
  git archive "$revision" plugins/teamharness | tar -xf - -C "$out/$revision"
done
for suite in requests blind; do
  AT_EVAL_BACKEND=dashscope python3 scripts/evaluate_task_native.py \
    --model qwen3.6-plus --jobs 3 --mcp --strict \
    --baseline "$out/846554b15/plugins/teamharness" \
    --candidate "$out/$candidate/plugins/teamharness" \
    --cases "scripts/tests/data/task_native_$suite.json" > "$out/$candidate-$suite.json"
done
```

### 固定版本的结果与适用范围

`c4f657fd6` 的 8 类指引保留原有审核和恢复步骤。72 题命中 42 题，第一轮指定对照记录中正确的 30 道均答对。Qwen3.6-Plus 两组团队交付各 5/5，带记录总计 131244 Token。8B 原始交接仍通过并行和队列恢复两项。增加干扰工具后，第一组原生请求双方均通过 14/18，但新建和恢复通知两项出现退化。另一次开发中的运行因试题或角色指引摘要与提交不一致而不用于版本结论。评测脚本现在会在首次请求前准备两个版本的全部输入。

`32c4fbe15` 按命令参数表生成所有动作的字段说明，避免按题目或业务词分流。模型使用 Qwen3.6-Plus，温度 0，关闭思考，seed 42。题库与期望值没有因为候选表现修改。两组原生用例都已用于诊断，不再视为未见样本。

| 题集 | 首选动作命中 | 动作、命令构造和指定参数均符合 | 新增失败 | 输入和输出合计 |
|---|---:|---:|---|---:|
| requests | 15 → 16 | 14 → 15 | n09、n18 | 257503 → 214489 |
| blind | 16 → 16 | 14 → 15 | 无 | 257693 → 214799 |

合计 28/36 → 30/36。n09 读取执行产物时选择主任务 ID，n18 把异常收尾当成普通完成。对照组也会波动，其他试验中同一基线曾在 n18 误选普通完成。这些是观察到的配对差异，不能用单次运行断定原因。72 题首选 35/72，h17、t31 由对变错。Qwen3.6-Plus 三 Agent 原始交接 4/5，带记录 5/5，后者用量 133820 Token。保留每次失败，不因重试、补充记录或放宽输出上限改写结果。

Qwen3 8B 在同一原始交接条件下从 2/5 降到 0/5。并行、依赖和编号提取三题在最后一轮输出到达 512 Token 上限，JSON 不完整，另两题交付内容未通过校验。当前分支已在 `be2470d27` 恢复 `60cb73938` 的运行时代码，保留评测与失败证据。未改 Controller 生产逻辑或针对特定语句加路由。
