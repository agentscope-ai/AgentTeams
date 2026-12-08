# 部署入口：先选路径

AgentTeams 有两种受支持的运行方式。按目标选一行，跟链接走；两条路径最终都是同一个 Dashboard + Manager/Worker 模型。

| 目标 | 使用 | 从这里开始 |
|---|---|---|
| 单台 macOS / Linux 主机（embedded 容器栈） | 本地 installer（`install.sh` / `install.ps1`；embedded controller + Higress + Tuwunel + 存储） | [本地部署](local.md) |
| Windows 工作站（Docker Desktop / Podman） | 本地 installer，PowerShell 7+ | [Windows 部署](windows.md) |
| Kubernetes 集群 | Helm chart `helm/agentteams`（网关/Matrix/存储可用 chart 管理或外接） | [Kubernetes 部署](kubernetes.md) |

如果由 AI agent 做安装，用 [SETUP playbook](setup-playbook.md)：逐项收集决策、产出可审阅的计划，再按步骤执行。

## 存储选择（两条路径通用）

- **本地 embedded installer**：MinIO 在 embedded 栈内运行，无需额外存储服务；
- **Helm**：`storage.provider` 支持 `minio`（chart 托管 MinIO）/ `oss`（阿里云 OSS）/ `s3`（任意 MinIO 兼容 S3，含固定凭据的 RustFS）。见 [chart values 的 storage 段](../../../../helm/agentteams/values.yaml) 与 [external S3 backend 设计](../../../design/storage-external-s3-backend.md)。

## 安装完成后

- 健康检查：Dashboard 可达、Manager ready、数据面 `/healthz` `/readyz`；
- 继续看 [Dashboard 指南](../dashboard.md)、[Manager 指南](../manager-guide.md)、[Worker 指南](../worker-guide.md)；
- 本地安装细节/非交互参数/卸载：[install/README.md](../../../../install/README.md)；
- 升级/回滚：K8s 用 `helm upgrade --install`；本地可重跑 installer。

## 排障

- [FAQ](../troubleshooting/faq.md) 与 [legacy FAQ](../troubleshooting/legacy-faq.md)；
- 部署分篇：[本地](local.md) / [Kubernetes](kubernetes.md) / [Windows](windows.md)。
