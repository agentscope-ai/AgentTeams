# Worker 的工具、缓存与项目目录

[English](../../usage/worker-storage.md)

同一个 Worker 在 Docker 和 Kubernetes 中都使用 `/opt/agent-data`。Controller 负责挂载和准备目录。Worker 根据岗位选择工具，无需判断部署环境。基础命令随 Harness 镜像交付，额外安装到容器系统目录的程序会随容器替换而丢失。

## 文件放在哪里

| 位置 | 用法 |
| --- | --- |
| `/opt/agent-data/tools` | 私有工具链。按工具、版本和平台分目录，例如 `tools/go/1.26.10/linux-amd64`。常用入口放在 `tools/bin`。 |
| `/opt/agent-data/cache` | 可重新下载的依赖和构建缓存。由各包管理器维护索引。 |
| `/opt/agent-data/projects/<项目名>` | 个人长期项目和可复用的本地准备工作。不同任务分目录，避免并发修改同一份检出。 |
| `/home/member/workspace` | Harness 提供的个人工作区。启用对象存储同步时，大型缓存会增加同步开销。 |
| 任务上下文指定的 workspace 和 output | 当前任务的仓库、交付物和验收证据。以任务下发的路径为准，例如 `/home/member/shared/tasks/` 下的任务目录。 |

同一 Worker 休眠、唤醒或更换容器后复用自己的卷。切换兼容的 Harness 时，先核对架构、系统库和工具版本。不同 Worker 即使属于同一团队也各用各的卷。跨主机或跨部署迁移需要单独备份和恢复。登录信息、令牌和密钥使用平台授权机制，避免写入项目、缓存或工具目录。

## 使用示例

在 Worker 的 Linux 终端确认挂载，再安装项目指定版本的工具。例如以下命令把 TypeScript 安装到私有前缀。使用前确认来源和版本符合项目要求。

```sh
set -eu
root=/opt/agent-data
awk -v p="$root" '$5==p {ok=1} END {exit !ok}' /proc/self/mountinfo
for d in tools cache projects; do test -w "$root/$d"; done
export PATH="$root/tools/bin:$PATH"
npm install --global --prefix "$root/tools" typescript@5.8.3
tsc --version
npm config get cache
```

更换容器后重新设置当前 Shell 的 PATH，再执行最后两行即可验证。项目依赖继续按锁文件安装。缓存命中只节省下载或编译，无法替代锁文件、项目依赖或测试。部分 Harness 沙箱需要额外的正常授权。若只读或没有挂载，请先检查部署和沙箱权限。

| 默认变量 | 相对于 `/opt/agent-data/cache/` 的目录 |
| --- | --- |
| GOMODCACHE | go-mod |
| GOCACHE | go-build |
| NPM_CONFIG_CACHE | npm |
| PIP_CACHE_DIR | pip |
| UV_CACHE_DIR | uv |

Controller 保留 Worker 显式设置的同名变量。磁盘不足时先执行 `du -sh /opt/agent-data/*`，在空闲时按工具清理可重建缓存。删除卷前备份项目和自装工具。

## 管理员配置与排查

适用于 Controller 管理的本地 Codex、QwenPaw、Hermes、DeepSeek Harness、OpenHuman、Claude Code、Qoder 和 Antigravity Worker，包括 Codex、QwenPaw 和 DeepSeek 的 ChatGPT 订阅配置。远程 Worker、Manager 和独立沙箱不自动继承挂载。已有容器需要重建，建议等任务完成后再操作。原临时目录中的文件需要提前迁移。

### Docker

自动挂载命名卷。检查实际容器，确认目标路径和可写标志。

```sh
docker inspect --format '{{range .Mounts}}{{println .Name .Destination .RW}}{{end}}' "$CONTAINER"
```

遇到 `WorkerVolumeCreateFailed` 时 Worker 可能在无卷状态启动，检查 Docker 磁盘及卷驱动后重建。已有同名文件或符号链接与三个目录冲突时，先备份再处理。普通卷沿用容器名，订阅卷按登录配置和成员 UID 命名，Docker 切换登录配置时可能使用不同的卷。删除成员后检查残留卷，再将同名成员分配给其他人。

### Kubernetes

在 Helm values 中选用支持 ReadWriteOnce 的文件系统存储类。默认未启用，每个符合条件的 Worker 会单独申请存储，可能产生费用。

```yaml
controller:
  env:
    AGENTTEAMS_K8S_WORKER_DATA_STORAGE_CLASS: private-rwo
    AGENTTEAMS_K8S_WORKER_DATA_SIZE: 10Gi
```

将 private-rwo 换成集群实际存储类，随现有 Helm 配置升级。初始化容器以 root 为成员 UID 10302（Qoder 为 10301） 准备三个目录，权限 0750。默认使用 Controller 镜像，非 Helm 部署需设置 `AGENTTEAMS_K8S_WORKER_DATA_INIT_IMAGE` 为带有 sh、mkdir、chown、chmod 的可信镜像。

```sh
kubectl -n "$NS" get pvc -l agentteams.io/worker-data=true
kubectl -n "$NS" describe pod "$POD"
kubectl -n "$NS" logs "$POD" -c init-worker-data
```

检查 PVC 是否 Bound、Pod 事件和初始化日志。挂载失败时检查配额、存储类、调度区域和权限。已有卷不会自动扩容或更换存储类，先扩容再提高申请值。删除 Worker 会触发所属 PVC 回收，底层磁盘按存储类策略处理。同名重建的 Worker 会获得新卷。仅替换 Pod 时保留原卷。
