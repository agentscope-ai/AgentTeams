# 通过 Higress 发布 Worker 聊天接口

当前面向内置 Higress 的 Docker 托管 Worker。管理员在 Dashboard 的 Worker 详情中进入「API 发布」。开启后保存一次性显示的调用密钥。每个 Worker 有独立域名，默认是 `<Worker 名>.localhost`。使用本机 Higress 的实际入口端口。外部访问需要提前配置独立域名、DNS 和 HTTPS，并在 Controller 设置 `AGENTTEAMS_WORKER_API_DOMAIN` 为域名后缀。已发布的域名在关闭前保持不变。

```text
调用方 → Higress（域名、精确路径、POST、调用密钥）→ Worker 内部 18961 → 原生 Harness
Dashboard → Controller（管理员发布设置）→ Higress 配置
```

每个支持的 Worker 随进程启动内部监听。仅接受网关源地址和对应消费方身份。不要映射宿主机端口，也不要用 spec.expose 发布这个端口。默认没有调用路由。开启后暂停自动休眠，关闭后移除路由及调用密钥，保留域名和证书配置。开关和轮换都无需重启 Worker。Higress 下发有延迟，关闭后请用原密钥验证已无法调用。已开始的请求可能继续返回结果。

## 通过 Teamy 管理

管理员可以直接对 Teamy 说“开启 demo1 的 API”“查询 demo1 的 API 状态”或“关闭 demo1 的 API”。Teamy 通过 `agt gateway worker-api enable demo1`、`status demo1`、`disable demo1` 操作指定 Worker。重复开启不会替换现有密钥。首次通过 Teamy 开启后，在 Worker 详情的「API 发布」选择「生成密钥」。系统不会把密钥发进聊天。关闭会吊销该 Worker 的全部调用密钥。

## 调用

以本机名为 demo 的 Worker 和网关端口 18080 为例。把密钥放入环境变量 WORKER_API_KEY。

```bash
curl --noproxy '*' http://demo.localhost:18080/v1/chat/completions \
  -H "Authorization: Bearer $WORKER_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"demo","messages":[{"role":"user","content":"你好"}]}'
```

只支持文本消息和可选的布尔字段 stream。model 必须匹配域名里的 Worker 名，底层模型由该 Worker 配置决定。每个请求独立，调用方负责带上所需历史。最后一条必须是 user。上限 64 条消息、128 KiB。每个 Worker 同时处理一个 API 请求，忙时返回 429。stream=true 使用 SSE 发送完整答案和结束事件，暂未逐字输出。

API 调用使用独立会话，不读取聊天记录，不授予文件和工具操作权限。它不会代替团队任务执行，也不会继承 Matrix 会话中的上下文或审批。调用会消耗 Worker 配置的模型额度。

## 密钥与迁移

1. 选择「轮换密钥」，保存新密钥。新旧密钥并行有效。
2. 等待网关生效，用新密钥验证调用并迁移所有客户端。
3. 选择「吊销旧密钥」，确认旧密钥失败、新密钥仍可用。旧密钥不会自动过期。
4. 怀疑泄漏时使用「紧急替换全部密钥」，等待网关更新并复核。调用密钥与 Worker 自己访问模型的凭据独立。

## 旧容器和新增 Harness

适配器覆盖网关模式的 Codex、Claude Code、QwenPaw、DeepSeek Harness（DSH 0.3.0-rc.4）和 Hermes。可用性以实际镜像的原生依赖和 Worker 监听状态为准。Hermes 适配仍需使用实际镜像验证。带签名保护的角色和 Codex 订阅模式暂不开放。

更新 Controller、Dashboard 和包含 shared/lib 的 Worker 镜像。运行中的旧容器可用 `scripts/worker-api-hotload.sh 容器名 codex` 临时加载，前提是容器已有同版本的运行时配置模块和原生依赖。临时进程在容器停止后消失。持久启用需使用新版镜像。

新增 Harness 时，在 Worker 内提供本地适配函数，接收已校验的 messages，返回最终文本。注册到 `shared/lib/worker_api_adapters.py` 的 adapter_for，并更新 Dashboard 能力列表。使用固定的原生命令或 SDK 和 Worker 模型，隔离环境、会话、工具权限和凭据。缺少依赖、订阅模式不兼容或需要签名的受保护角色时禁止回退到裸模型。共享 HTTP 层负责鉴权检查、错误格式、并发和 SSE。用原生依赖和模拟模型验证，并测试跨 Worker、伪造来源、撤销和重启后地址更新。
