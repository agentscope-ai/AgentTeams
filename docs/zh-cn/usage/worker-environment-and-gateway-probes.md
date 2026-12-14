# Worker 环境变量与网关连通性探针

管理员和 Manager 调用方可在 Worker 的 create / update 请求中设置 `env`：

```json
{"env":{"MY_SERVICE_URL":"https://example.com","MY_FEATURE_ENABLED":"true"}}
```

更新时：省略 `env` 保留原值，发送 `{}` 清空用户变量，发送完整对象则整体替换。值统一为字符串，包括空串和空白。名称必须匹配 `[A-Za-z_][A-Za-z0-9_]*`；值不得包含 NUL。API 拒绝与系统环境冲突的键。已有的直接 CR 用户沿用 reconciler 的“系统胜出”行为。

环境值属于管理员级配置，不是机密保险箱。Worker 读接口只返回 `envEditable`，仅 Admin/Manager 调用方能收到完整 `env`。切勿把凭据放进截图或日志。Scoped 用户既不能写入环境变量，也不能通过 Worker 响应读取它们的值。

环境变更复用现有的容器规格协调流程：受管的 Docker 容器会重建，可能打断当前任务；持久化工作区数据保留。API 接受更新并不代表替换容器已就绪。远端、非受管的 Worker 需由其操作员单独更新进程环境。

## Coding CLI 的内部 npm 镜像

Qwen Code、OpenCode、Qoder 都是在 Worker 内用 `npm install -g` 运行时安装的 npm 包。Worker 入口脚本会在运行时改变 `HOME`，因此镜像构建参数 `NPM_REGISTRY`（只写入 `/root/.npmrc`）对这些运行时安装不生效。请在 Controller 上配置一个部署级镜像：

```bash
AGENTTEAMS_NPM_REGISTRY=http://npm.internal.example/
```

使用 Helm 时，把它放到 controller 的环境变量 map 中，例如
`controller.env.AGENTTEAMS_NPM_REGISTRY=http://npm.internal.example/`。

Controller 会把 `NPM_CONFIG_REGISTRY` 注入所有 Worker 与 Manager 容器的环境。它属于系统键：该部署级值生效时，Worker 的 create/update 请求不能按 Worker 覆盖它。Controller 的 Coding CLI 安装路径和 Worker 侧的 QwenPaw qwen-code-bridge 安装路径都会继承该值。在 UI 中提供某个 CLI 版本之前，需要先把该精确版本及其依赖包、平台包同步到镜像（例如 OpenCode 的平台包、Qoder 的依赖闭包）；npm 仍会从镜像解析版本和可选平台包。修改该值后需要重建 Worker 容器。

对于没有 npm 镜像的完全离线 Worker，qwen-code-bridge 插件还支持按 CLI 制作的离线包（`.zip`，内含针对目标平台校验过的 npm cache，由 `qwenpaw/plugins/qwen-code-bridge/scripts/build-offline-bundle.py` 生成），通过其上传接口安装。这是次要方式；首选的部署模型仍是内部 npm 镜像。

在构建自定义 Worker 镜像时预装固定版本的 CLI 仍是基线方案：运行时不需要 registry，但 CLI 版本绑定到镜像；Coding CLI 探针也会对这类镜像级二进制回退到 `PATH`。

## 网关连通性探针

`POST /api/v1/workers/{name}/gateway-probe` 接受以下任一请求体：

```json
{"kind":"model"}
```

```json
{"kind":"mcp","server":"github"}
```

需要 Admin/Manager 访问权限和网关更新授权。处理函数会重新加载已保存的 Worker 规格和已持久化的 Consumer 凭据；不接受调用方提供的 URL、凭据、模型覆盖、提示词或工具调用，也不会修改授权。

- **Model**：下发 [Harness 统一健康探测](../../design/harness-health.md)，返回 **202 pending** 和 `request_id`。通过 `GET /api/v1/workers/{name}/health` 等待结果回传同一 ID，或等待请求过期。Harness 按自己的模型绑定和协议执行有超时限制、不调用工具的推理，可能产生少量费用。缺失或过期的报告为 `unknown`。Controller 不直连模型。
- **MCP**：在已配置网关的 `/mcp-servers/` 路径下，使用已保存的 Streamable HTTP 端点，初始化协议并用 Worker 凭据列出可用工具，但不会真正执行任何工具调用。Legacy SSE 端点和任意外部 MCP 主机不在本探针的覆盖范围内；上游 SSE 服务可经由 Streamable HTTP 网关端点代理访问。

MCP 请求有 20 秒截止时间、有界的响应读取、不跟随重定向。不会返回上游的错误体和凭据。MCP 结果只标识 Worker Consumer 与本次网关请求是否通过，不说明运行中的 Worker 任务或其本地网络是否成功。供应商特定的网关端点会报告为不支持，而不是错误地探测部署默认网关。

被拒调用时，检查目标路由的 Consumer 白名单与上游配置。切勿为让探针通过而关闭认证或允许所有 Worker 访问。
