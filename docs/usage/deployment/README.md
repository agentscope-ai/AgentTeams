# Deployment entry: choose your path

There are two supported ways to run AgentTeams. Pick the row that matches your target and follow the linked guide; both paths end with the same Dashboard and Manager/Worker model.

| Target | Use | Start here |
|---|---|---|
| Single macOS / Linux host (embedded container stack) | Local installer (`install.sh` / `install.ps1`, embedded controller + Higress + Tuwunel + storage) | [Local deployment](local.md) |
| Windows workstation (Docker Desktop / Podman) | Local installer, PowerShell 7+ | [Windows deployment](windows.md) |
| Kubernetes cluster | Helm chart `helm/agentteams` (bring your own or chart-managed gateway, Matrix, storage) | [Kubernetes deployment](kubernetes.md) |

If an AI agent is doing the setup, use the [SETUP playbook](setup-playbook.md): it collects the decisions one at a time, produces a reviewable plan, and then executes it step by step.

## Storage choices (both paths)

- **Embedded / local installer**: MinIO runs inside the embedded stack; no extra storage service is required.
- **Helm**: `storage.provider` supports `minio` (chart-managed MinIO), `oss` (Alibaba Cloud OSS), and `s3` (any MinIO-compatible S3 backend, including RustFS with fixed credentials). See the [storage section of the chart values](../../../helm/agentteams/values.yaml) and [external S3 backend design](../../design/storage-external-s3-backend.md).

## After installation

- Verify health: Dashboard reachable, Manager ready, `/healthz` / `/readyz` for the data-plane service.
- Continue with the [Dashboard guide](../dashboard.md), then the [Manager guide](../manager-guide.md) and [Worker guide](../worker-guide.md).
- Local install details, non-interactive flags and uninstall: [install/README.md](../../../install/README.md).
- Upgrade/rollback notes: Helm `helm upgrade --install` for Kubernetes; the installer can be re-run for local upgrades.

## Troubleshooting

- [FAQ](../troubleshooting/faq.md) and [legacy FAQ](../troubleshooting/legacy-faq.md).
- Deployment-specific setup: [local](local.md) / [kubernetes](kubernetes.md) / [windows](windows.md).
