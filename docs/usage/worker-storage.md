# Worker tools, caches and projects

[中文](../zh-cn/usage/worker-storage.md)

Use the same paths on Docker and Kubernetes. The controller mounts the volume and prepares its directories. Choose additional tools by role. Basic commands ship in the Harness image. Software installed in the container system directories disappears on replacement.

| Path | Purpose |
| --- | --- |
| `/opt/agent-data/tools` | Private toolchains, grouped by tool, version and platform, e.g. `tools/go/1.26.10/linux-amd64`. Put executable entry points in `tools/bin`. |
| `/opt/agent-data/cache` | Rebuildable package and build caches managed by each tool. |
| `/opt/agent-data/projects/<name>` | Personal long-lived projects. Use separate checkouts for concurrent work. |
| `/home/member/workspace` | Personal Harness workspace. Large caches add overhead when object storage sync is enabled. |
| Task workspace and output paths | Use the paths supplied in the task context for repositories, deliverables and test evidence, e.g. under `/home/member/shared/tasks/`. |

Each Worker keeps its own volume across sleep, wake and container replacement. Check architecture, libraries and versions before reusing tools with another Harness. Back up and restore data separately when moving between installations. Keep credentials in the platform login and authorization mechanisms.

## Use the volume

Check the mount and permissions in the Worker shell. This example installs a pinned TypeScript version. Choose a trusted source and version suitable for your project.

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

After replacement, set PATH again and repeat the last two commands. Install project dependencies from the lockfile even with a warm cache. Harness sandbox permissions still apply. If the path is missing or read-only, check the deployment and permissions first.

| Default variable | Directory under `/opt/agent-data/cache/` |
| --- | --- |
| GOMODCACHE | go-mod |
| GOCACHE | go-build |
| NPM_CONFIG_CACHE | npm |
| PIP_CACHE_DIR | pip |
| UV_CACHE_DIR | uv |

Explicit Worker environment values take precedence. Check usage with `du -sh /opt/agent-data/*`. Clean rebuildable caches with the relevant package manager while idle. Back up tools and projects before removing a volume.

## Operator setup

Applies to controller-managed local Workers running Codex, QwenPaw, Hermes, DeepSeek Harness, OpenHuman, Claude Code, Qoder or Antigravity, including ChatGPT subscription profiles for Codex, QwenPaw and DeepSeek. Managers, remote Workers and independent sandboxes do not inherit this mount. Migrate temporary files and let tasks finish before recreating existing containers.

### Docker

The controller mounts a named volume automatically. Check the destination and write flag.

```sh
docker inspect --format '{{range .Mounts}}{{println .Name .Destination .RW}}{{end}}' "$CONTAINER"
```

A Worker can start without persistence after a `WorkerVolumeCreateFailed` warning. Check disk space and the volume driver before recreation. Back up conflicting files or symlinks before preparing the three directories. Standard volume names follow the container name. Subscription volumes use the profile and member UID. Switching profiles on Docker can select a different volume. Check detached volumes before reassigning names.

### Kubernetes

Choose a ReadWriteOnce filesystem StorageClass in your Helm values. This is opt-in and may incur storage charges for each eligible Worker.

```yaml
controller:
  env:
    AGENTTEAMS_K8S_WORKER_DATA_STORAGE_CLASS: private-rwo
    AGENTTEAMS_K8S_WORKER_DATA_SIZE: 10Gi
```

Replace private-rwo with your class and upgrade using your existing Helm settings. The root init container prepares the three directories for UID 10302 (10301 for Qoder) with mode 0750. Helm defaults to the controller image. Without Helm set `AGENTTEAMS_K8S_WORKER_DATA_INIT_IMAGE` to a trusted image containing sh, mkdir, chown and chmod.

```sh
kubectl -n "$NS" get pvc -l agentteams.io/worker-data=true
kubectl -n "$NS" describe pod "$POD"
kubectl -n "$NS" logs "$POD" -c init-worker-data
```

Check for a Bound claim, Pod events and init logs. Check quota, storage class, zone and permissions on failure. Expand existing claims before increasing the minimum size. The controller never changes the class or expands an existing claim. Pod replacement retains the claim. Deleting the Worker triggers PVC garbage collection and the storage reclaim policy applies. A new Worker with the same name gets a new claim.
