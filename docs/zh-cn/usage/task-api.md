# Task 查询与团队待办

使用已有的 Controller 身份访问所属团队的数据。下列示例中的 `alpha` 是团队名，`{id}` 是任务列表返回的任务标识。

```http
GET /api/v1/tasks?team=alpha
GET /api/v1/tasks/{id}?team=alpha
GET /api/v1/tasks/{id}/files?team=alpha
GET /api/v1/tasks/{id}/traces?team=alpha
```

先查列表和详情，核对主任务、执行步骤和依赖。文件接口列出任务声明的产物。追踪接口使用主任务标识，查询主任务及执行节点的调用记录。命令行可用 `agt get tasks --team alpha -o json` 和 `agt tracing task <main-task-id> --team alpha`。

## 协调用户发起的任务

仅当团队原始 `spec.humanMembers` 显式包含 `role: coordinator` 且 Human 身份有效时，用户才能在本队团队房间请 Leader 建单。空角色、普通成员和仅通过 `accessibleTeams` 加入的用户没有此授权。升级前请核实历史数据中已写入的协调角色。

发起人可只读跟进本人任务、节点和结果。主任务的 `requester` 和 `task_origin.requester` 均为原消息发送者的 Matrix ID，`assigned_to` 仍为 Leader。Manager 转交和私聊沿用原规则。

发起协调用户和本队现任管理员共用一张审批卡。名单取自 `m.mentions.user_ids`，仅表示发卡时的收件人。首次成功写入的决定生效，同决定重试保留原审批人，反向决定或旧提交返回 409。撤权后审批返回 403，另一方仍可操作。两人都失去资格时审批暂停。房间成员按后台扫描异步更新，已同步到客户端的历史消息无法收回。

## 持续跟进与升级

使用 [Persist](../../design/task-persist.zh-CN.md) 跟进同一个目标。可按用户要求设置截止时间和 Token 预算。关闭跟进时保留任务。

升级前请在原版本处理完仍需交付的旧协议任务。新版本不会接管旧执行，也不会重新派发。Controller 启动时在支持严格条件创建的存储上将有效的旧项目记录导入为只读快照，保留原记录和文件，不覆盖同名任务。通过 `GET /api/v1/tasks?team=alpha&scope=archived` 查找 `task_kind=history` 的记录。快照提供标题、原状态和已有步骤，不能恢复旧审批或继续执行。详见[归档规则](../../design/task-role-regression.zh-CN.md#历史记录)。

## 团队待办

`GET /api/v1/teams/{name}/attention` 读取授权团队的任务记录，包括仍有待答问题的旧任务。无权访问的团队返回 404。用 `status` 选择 `open`（默认）、`overdue`、`resolved` 或 `all`。用 `limit` 指定返回行数，默认 200，范围 1 到 1000。

响应中的 `items` 是待办列表，`count` 表示本次返回的行数。若 `truncated=true`，还有匹配项未返回。若响应头含 `X-Attention-Skipped`，说明部分任务记录无法读取或校验，此时空列表也不能证明待办已清空。服务端在读取和排序后应用行数限制。

## Worker 检查点

支持检查点的 QwenPaw Worker 可通过 `GET /api/v1/workers/{name}/checkpoints/graph` 查询时间线，通过 `GET /api/v1/workers/{name}/checkpoints/status` 检查是否启用了自动快照及是否已有检查点。

## Worker 知识库（工作区文件）端点

Controller 代理每个 worker 的 QwenPaw app（QwenPaw ≥ 2.1）的四个端点，
让 L2 人类与前端可以查看——并在 Human CR 允许时更新——worker 的知识库：
长期记忆文件 `MEMORY.md`、日记目录树 `memory/` 与沉淀知识目录树 `digest/`。

| 端点 | 含义 |
|:--|:--|
| `GET /api/v1/workers/{name}/workspace-files/tree` | 分页列出某个知识目录：`?path=`（必填，`memory` / `digest` 或其子路径），可选 `?cursor=`（不透明串）与 `?limit=`（1..500）。返回 `{directory, entries[], has_more, next_cursor}`。 |
| `GET /api/v1/workers/{name}/workspace-files/file-metadata` | `?path=`（必填，允许的知识库文件）：`{etag, modified_at, path, preview_kind, size}`。 |
| `GET /api/v1/workers/{name}/workspace-files/file-content` | `?path=`（必填）加可选 `?offset=`（≥0）与 `?limit=`（1..1048576）：有界 UTF-8 分块 `{content, eof, next_offset, truncated, etag, ...}`——`truncated` 为真时用 `offset=next_offset` 续读。 |
| `PUT /api/v1/workers/{name}/workspace-files/file-content` | 保存一个知识库文件：`?path=`（必填），body `{"content": "<文本>"}`（≤1 MiB，非空），`If-Match` 请求头（并发规则见下）。返回新的 `{etag, path, size}`。 |
| `GET /api/v1/workers/{name}/workspace-files/file-download` | 以附件形式流式下载一个知识库文件：`?path=`（必填）。透传上游 `Content-Disposition` / `Content-Length` / `ETag` 头。 |

- **范围**：与 `GET /api/v1/workers/{name}` 相同的 worker 读授权——团队
  leader / L2 人类只能看自己可访问团队内的 worker；未知或越权 worker 一律
  隐藏为 `404`。
- **写范围**：`PUT file-content` 对 admin/manager 全团队开放；L2 人类仅可写
  自己团队内的 worker，且 `Human.spec.workspaceFileAccess` 显式为
  `"readwrite"`（缺省/未设置即 `read` 只读——Controller 升级不会静默授予
  既有用户写权限；L1 把字段设为 `readwrite` 即授予）。团队 leader 在本 API
  上保持只读。跨团队写隐藏 worker 为 `404`（存在性不可探测）；范围内但无
  写权限的调用得到明确的 `403`。
- **并发（ETag）**：写之前代理先探测 `file-metadata`。文件已存在时
  `If-Match` 头必填（worker 会向自己的记忆文件自动追加，无条件覆盖即丢
  更新）；新建文件时不得携带。上游 ETag 不匹配原样透传 `409`——重新加载
  后重试。
- **写限制**：body 上限 1 MiB（与读分块上限一致），`content` 必须为非空
  字符串，每次成功写均由 controller 审计记录（worker、路径、调用者、字节
  数）。
- **`workspaceFileAccess`（Human CRD 字段）**：`read` | `readwrite`
  （缺省为 `read`，写权限为显式 opt-in）——L1 可逐用户授予/收回的团队知识
  库文件写权限。建 Human 时（`agt apply`）与 `PUT /api/v1/humans/{name}`
  均可设置（后者随 humans-update PR 把该字段纳入可更新集）。
- **路径白名单（知识边界）**：只放行 `MEMORY.md`、`memory/**` 与
  `digest/**`（读写同界）。工作区内其他一切位置——`SOUL.md`、`PROFILE.md`、`TODO.md`、
  `checkpoints/`、`skills/`，以及所有 dot 目录（`.copaw/agent.json` 承载
  worker 凭据）——在请求到达 worker 之前即被 `400` 拒绝。根目录按完整首段
  精确匹配，`memories/` 与 `memoryX/` 不构成 `memory/` 的前缀。文件根只能是
  单个顶层文件：`MEMORY.md` 可寻址，但 `MEMORY.md/foo` 被拒（它是文件而非
  目录——嵌套文件必须在 `memory/` 或 `digest/` 下）。
- **root 固定**：QwenPaw 的 `root=workspace` 参数（agent 自身存储根，相对
  于 `root=project` 即主绑定项目目录）由服务端固定，不属于客户端查询面。
- **仅 embedded 模式**：端点经共享 docker 网络代理 worker 的 qwenpaw app，
  地址解析与 checkpoint 端点相同（生效容器前缀 + system-wins 控制台端口）。
  kube 模式返回 `503`。
- **版本门（404 透传）**：worker 运行 QwenPaw < 2.1 时没有工作区文件
  路由，所有请求均为上游 `404` 原样透传。区分"worker 版本过旧"与"文件不
  存在"的方法：探测 `file-metadata?path=MEMORY.md`——该文件在每个已初始
  化的 QwenPaw 工作区中都存在，因此这里的 `404` 表示 worker 为 2.1 以下
  （或工作区未初始化），其余 `404` 即普通文件缺失。
- **Runtime 范围**：端点面向运行 QwenPaw app 的 worker（`qwenpaw`
  runtime）。其他 runtime 的 worker 没有 QwenPaw 工作区 API：该 runtime 的
  应用若在服务 console 端口，代理原样透传其响应（通常 `404`）；无人监听
  时返回 `502`。MEMORY.md 探测因此只对 QwenPaw worker 有意义。
- 转发为固定子路径（tree / file-metadata / file-content GET+PUT /
  file-download）+ 严格查询白名单——不是通用反向代理。multipart 的
  `file-upload` 端点与工作区 API 的其余面均不可达。

错误响应：

| 码 | 含义 |
|:--|:--|
| `400` | worker 名非法 / 不支持的子路径或查询参数 / 路径不在知识白名单内 / `limit` 或 `offset` 越界 /（写）`If-Match` 缺失或误用、body 超限或为空。 |
| `403` | （仅写）范围内但无写权限的调用者——只读人类或团队 leader。 |
| `404` | worker 不存在或不在调用方团队内（存在性隐藏）；或（透传）文件不存在——见上方版本门探测。 |
| `409` / `416` | （透传）读取期间或写入等待期间文件被修改（ETag 不匹配——重载重试）/ offset 超出文件末尾。 |
| `502` | worker app 不可达，或上游错误（状态码回显在 body 中）。 |
| `503` | kube 模式（无稳定的 worker pod DNS 可代理）。 |

## Worker 工具审批端点

每个 QwenPaw worker 的 agent profile 带一个工具执行安全级别（`agent.json` 的
`approval_level`），决定哪些工具调用自动执行、哪些暂停等人工审批。Controller
代理 worker 的 `/workspace/running-config` API 的最小读写面，L2 人类可管理
自己团队内 worker 的该级别：

| 端点 | 含义 |
|:--|:--|
| `GET /api/v1/workers/{name}/approval` | 当前级别：`{"approval_level": "AUTO"}`。 |
| `PUT /api/v1/workers/{name}/approval` | 设置级别。Body：`{"approval_level": "STRICT"}`。 |

- **档位**：`STRICT`（所有工具需审批）/ `SMART`（低风险工具自动放行）/
  `AUTO`（仅受管工具——上游默认）/ `OFF`（关闭守卫）。其他值在触碰 worker
  之前即被 `400` 拒绝（上游模型不校验取值，代理是校验边界）。
- **OFF 为提权档**：`approval_level=OFF` 会完全关闭 Tool Guard，属安全策略
  操作而非普通配置。默认 L2 人类设 `OFF` 得 `403`——只能在受管档位
  （`STRICT`/`SMART`/`AUTO`）间切换；`OFF` 需 L2 权限设计（#1220）定义的
  提权工具审批能力、由 admin 显式授予，该能力模型落地前 admin/manager 保留
  全档位。
- **写范围**：`PUT` 对 admin/manager 全团队开放；L2 人类仅可设自己团队内
  worker——跨团队隐藏为 `404`（存在性不可探测）。团队 leader 保持只读
  （`PUT` 得 `403`，与知识库写 API 同界）。
- **安全写**：上游 `PUT /workspace/running-config` 持久化*完整*运行配置对象，
  代理执行 GET→仅改 `approval_level`→PUT 回全量；其余字段原样往返。上游
  `409`（并发配置变更）透传，客户端以新 `GET` 重试。
- **仅 embedded 模式**：worker 寻址与 checkpoint 代理相同（有效容器前缀 +
  系统优先端口）。kube 模式返回 `503`。
- **降级**：无 running-config 路由的旧版 QwenPaw worker 原样透传上游
  `404`（版本门）。
- 每次成功变更记审计日志（worker、新级别、调用者、角色）。

## Worker 工具设置端点

每个 QwenPaw Worker 的 agent 配置里带一张按工具的表（`tools.builtin_tools`）：
哪些内置工具启用、哪些异步执行。Controller 代理 Worker 本地 `/api/tools`
API 的最小读写面，让 L2 用户管理本团队 Worker 的工具——无需 `docker exec`。

| 端点 | 含义 |
|:--|:--|
| `GET /api/v1/workers/{name}/tools` | 工具列表：`{"tools": [ {name, enabled, description, asyncExecution, icon, requiresConfig}, ... ], "total": N}`。 |
| `PATCH /api/v1/workers/{name}/tools/{tool}` | 声明式更新。Body：`{"enabled": bool, "asyncExecution": bool}` 的一或两者。 |

- **声明式、可重试**：代理先读当前表，仅对「请求值 ≠ 当前值」的字段发起
  Worker 本地变更（本地 toggle 端点无 body、做翻转，裸转发会在重试时双翻转）。
  无变化的 PATCH 返回 `200` 空操作，零上游写入。
- **并发安全**：因本地 enabled 变更是无 body 的盲翻转，「读—判—改」序列在
  每 (worker, tool) 锁内执行，且变更后核验上游返回的 `enabled` 与请求值一致。
  两个重叠的 `PATCH {"enabled":true}` 均返回 `200` 且工具最终为启用（第二个
  读到第一个的写入后空操作）；核验不一致返回 `502`，绝不假 `200`。
- **只暴露状态，绝不暴露配置值**：条目含 `requiresConfig`（标志位）但不含
  工具配置内容——其中可能含凭据。
- **写范围**：admin/manager 可改任意 Worker；L2 用户只能改本团队 Worker——
  跨团队 Worker 隐藏为 `404`（不可探测存在性）。团队 Leader 只读
  （`PATCH` 得 `403`，与审批端点同一边界）。
- **未知字段名被 `400` 拒绝**（fail-closed）；对外字段名为 camelCase
  （`asyncExecution`、`requiresConfig`）。
- **运行时感知**：工具设置模型是 QwenPaw 专有；其他 runtime 的 Worker 返回
  `400`。**仅 embedded 模式**（kube 模式 `503`）。
- **失败语义**：未知 Worker/工具 `404`；上游错误 `502`（无 `/api/tools` 路由
  的 QwenPaw 版本为 `502` "API unavailable"）；上游列表畸形时 fail-closed 返回
  `502`，绝不吐半份列表。
- **生效方式**：本地变更保存 agent 配置并热加载 agent；Worker 自身的同步
  循环把配置持久化到共享存储。
- 每次成功变更记录审计日志（worker、工具、变更字段新旧值、调用者、角色）。
