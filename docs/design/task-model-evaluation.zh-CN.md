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
