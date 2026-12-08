# 项目房间 API（Controller 公网面）

状态：在 1.2.9+ 栈（controller kernel + task 模块）中实现。本文档面向 Workbench 客户端、跨域浏览器构建和原生移动端。

## 端点

| 方法 | 路径 | 用途 |
|---|---|---|
| `GET` | `/api/v1/projects/{id}/rooms` | 项目的权威房间：`project_id`、`team_id`、`rooms[]`（`room_id`、`kind`、`title`） |
| `PUT` | `/api/v1/projects/{id}/rooms` | 绑定一个房间到项目。请求体必须含 `room_id`；`kind`/`title` 为可选投影 |
| `POST` | `/api/v1/projects/{id}/rooms/unbind` | 解绑房间（必须含 `room_id`） |

`GET` 响应带 `ETag`；带 `If-None-Match` 的条件读返回 `304`。写操作按项目鉴权（`ActionUpdate`），请求非法时不会产生变更。

## 认证

- 每个请求都发送 `Authorization: Bearer <token>`。Controller 从 token 解析调用者角色与身份；该面没有 Cookie/Session 登录。
- 状态码：`401` 缺少/无效 token，`403` 已认证但无权，`404` 项目不存在，`400 invalid_request` 请求体非法，`409` 绑定冲突。
- 原生移动端使用同一套 Bearer 流程，不做 CORS 预检，无需额外浏览器配置。

## 浏览器 / 外部 Workbench（CORS）

跨域浏览器页面必须显式允许来源：

```
AGENTTEAMS_CORS_ALLOWED_ORIGINS=https://workbench.example,https://ops.example
```

- 逗号分隔的精确 origin，或仅在刻意公开部署时使用 `*`；留空/不设置 = 关闭 CORS。同源页面无需配置。
- 允许的 origin 会收到 `OPTIONS` 预检 `204`，带 `Access-Control-Allow-Methods` 与 `Access-Control-Allow-Headers`（回显请求头；默认 `Authorization, Content-Type, If-Match, If-None-Match, X-Request-Id`），实际响应会暴露 `Access-Control-Expose-Headers: ETag, X-Workflow-Source, X-Request-Id, Location`。
- CORS 不绕过认证，只是让浏览器能发出请求/读取响应。允许列表应保持最小化，并使用 HTTPS。

## 移动端 / 非浏览器客户端

- Base URL 为 controller HTTP 端点；不要使用 `/internal/v1`（该面是 service 内部面，不对外暴露）。
- token 存放在安全存储中，通过 `Authorization` 头发送，不要放进 query string 或日志。
- `ETag` 视为不透明值，不要解析。

## 变更说明

在 1.2.9+ controller 之前，这些路由不是公网面（internal-only 端点返回 405）。本页描述 cutover 后的栈；CORS 支持随同一栈分支中的 controller 变更一起发布。
