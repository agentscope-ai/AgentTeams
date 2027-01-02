# Worker 长期授权如何迁入同一张表

## 当前运行方式

Docker 下的凭证长期授权保存在 Controller 数据卷的 `authorization/grants.json`。Kubernetes 以同样的文档格式独立保存在 Controller 所在命名空间的授权 Secret 中。托管 MCP 沿用对象存储的 `mcp-servers/<服务名>.json`，其中 `authorizedWorkers` 记录绑定，`workerConsumers` 记录网关身份，`pendingRemovalWorkers` 表示尚未完成的撤销。Higress 继续执行 Consumer 校验，Worker 的 `spec.mcpServers` 保留运行配置。两条写入路径互不依赖。没有新增 CRD 字段、双写或启动时迁移。

## 统一的长期授权记录

两类关系都用 [grants.Relation](../../agentteams-controller/internal/grants/relations.go) 表示。数据库适配器需要把每次操作限定到同一实例或租户及命名空间的稳定 `scope_id`。同一范围内按主体、动作、资源和目标四项精确匹配。每个引用都保留类型和标识，使用区分大小写的比较。

| 操作 | 主体 | 动作 | 资源 | 目标 |
| --- | --- | --- | --- | --- |
| 向指定主机发送凭证 | Worker UID | `credential.send` | `agent-env` 和变量名 | `https-host` 和完整域名 |
| 调用托管 MCP | Worker UID | `mcp.invoke` | `mcp-server` 和服务名 | `higress-consumer` 和绑定的 Consumer 名 |

[参考表结构](../../agentteams-controller/internal/server/testdata/authorization_grants.sql)用上述组合做主键，另存授权人和时间。相同关系可重复导入。只保存长期允许的关系。单次决定、待审批请求、密钥、MCP 连接参数和探测凭证均留在表外。授权发送凭证不会放行 MCP，服务级绑定也不跳过工具审批。未来接入 A2A 可单独定义动作与对端标识，对端授权仍需独立校验。

## 后续切换数据库

1. 按范围固定两份源数据的版本，先只读生成候选清单。凭证记录沿用 Worker UID、变量名、目标域名、授权人和时间。核实 Worker、变量和目标仍有效，剔除无效或已撤销的记录。
2. 逐个核对托管 MCP 的绑定和网关 Consumer。待撤销的先完成撤销。只出现在 Worker 配置或网关中的条目不能自动推导为授权。旧数据缺少授权时的 UID、授权人或时间时，使用可核实的原始授权记录，缺少依据的单独列为待确认，由管理员重新确认。禁止直接用同名 Worker 当前的 UID 补全历史授权。
3. 切换前暂停旧写入或校验源版本，处理演练期间的新增和撤销。对照两端有效关系及待确认清单后，在事务内导入并切换至唯一的数据库写入路径。沿用 `grants.Store` 按主体读取和带版本更新的接口，在同一事务内检查并推进范围版本，防止旧请求覆盖新决定。切换后不可用旧快照直接覆盖新撤销。
4. MCP 网关执行和 Worker 配置同步仍需独立确认。数据库中的授权代表允许的关系，不能证明网关已成功生效。

## 复现迁移演练

从 `agentteams-controller` 目录执行以下命令。

```sh
go test -count=1 ./internal/server -run '^TestAuthorizationMigration' -v
```

测试通过现有文件接口和托管 MCP 绑定入口生成样本，使用模拟对象存储、Worker、网关和独立授权证明。两类授权写入同一张 SQLite 内存表，检查重复导入、范围隔离、独立撤销和审计字段。测试也覆盖同名重建、别名变更、撤销未完成及缺少授权依据。SQLite 仅用于测试，生产数据库选型及切换尚未实施。
