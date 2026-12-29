<h1 align="center">
    <img src="./docs/assets/agentteams-logo.svg" alt="AgentTeams" width="290" height="290">
  <br>
</h1>

[English](./README.md) | [中文](./README.zh-CN.md) | [日本語](./README.ja-JP.md)

<p align="center">
  <a href="https://deepwiki.com/agentscope-ai/AgentTeams"><img src="https://img.shields.io/badge/DeepWiki-Ask_AI-navy.svg?logo=data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAACwAAAAyCAYAAAAnWDnqAAAAAXNSR0IArs4c6QAAA05JREFUaEPtmUtyEzEQhtWTQyQLHNak2AB7ZnyXZMEjXMGeK/AIi+QuHrMnbChYY7MIh8g01fJoopFb0uhhEqqcbWTp06/uv1saEDv4O3n3dV60RfP947Mm9/SQc0ICFQgzfc4CYZoTPAswgSJCCUJUnAAoRHOAUOcATwbmVLWdGoH//PB8mnKqScAhsD0kYP3j/Yt5LPQe2KvcXmGvRHcDnpxfL2zOYJ1mFwrryWTz0advv1Ut4CJgf5uhDuDj5eUcAUoahrdY/56ebRWeraTjMt/00Sh3UDtjgHtQNHwcRGOC98BJEAEymycmYcWwOprTgcB6VZ5JK5TAJ+fXGLBm3FDAmn6oPPjR4rKCAoJCal2eAiQp2x0vxTPB3ALO2CRkwmDy5WohzBDwSEFKRwPbknEggCPB/imwrycgxX2NzoMCHhPkDwqYMr9tRcP5qNrMZHkVnOjRMWwLCcr8ohBVb1OMjxLwGCvjTikrsBOiA6fNyCrm8V1rP93iVPpwaE+gO0SsWmPiXB+jikdf6SizrT5qKasx5j8ABbHpFTx+vFXp9EnYQmLx02h1QTTrl6eDqxLnGjporxl3NL3agEvXdT0WmEost648sQOYAeJS9Q7bfUVoMGnjo4AZdUMQku50McDcMWcBPvr0SzbTAFDfvJqwLzgxwATnCgnp4wDl6Aa+Ax283gghmj+vj7feE2KBBRMW3FzOpLOADl0Isb5587h/U4gGvkt5v60Z1VLG8BhYjbzRwyQZemwAd6cCR5/XFWLYZRIMpX39AR0tjaGGiGzLVyhse5C9RKC6ai42ppWPKiBagOvaYk8lO7DajerabOZP46Lby5wKjw1HCRx7p9sVMOWGzb/vA1hwiWc6jm3MvQDTogQkiqIhJV0nBQBTU+3okKCFDy9WwferkHjtxib7t3xIUQtHxnIwtx4mpg26/HfwVNVDb4oI9RHmx5WGelRVlrtiw43zboCLaxv46AZeB3IlTkwouebTr1y2NjSpHz68WNFjHvupy3q8TFn3Hos2IAk4Ju5dCo8B3wP7VPr/FGaKiG+T+v+TQqIrOqMTL1VdWV1DdmcbO8KXBz6esmYWYKPwDL5b5FA1a0hwapHiom0r/cKaoqr+27/XcrS5UwSMbQAAAABJRU5ErkJggg==" alt="DeepWiki"></a>
  <a href="https://discord.com/invite/NVjNA4BAVw"><img src="https://img.shields.io/badge/Discord-Join_Us-blueviolet.svg?logo=discord" alt="Discord"></a>
</p>

**AgentTeams is an open-source collaborative multi-agent runtime platform. It enables multiple Agents to collaborate in a controlled and auditable room, with full human visibility and intervention capabilities throughout the process.**

Built on a **Manager-Workers architecture**, AgentTeams features a Manager that centrally orchestrates multiple Workers, focusing on collaboration scenarios between humans and Agents, as well as among Agents within enterprise environments.

AgentTeams does not compete with other Agent runtimes. Instead of implementing Agent logic itself, it orchestrates and manages multiple Agent containers (including the Manager and numerous Workers).

## Key Features

- 🧬 **Manager-Workers Architecture**: Eliminates the need for human oversight of individual Worker Claws by enabling Agents to manage other Agents.

- 🤝 **Multi-Runtime Collaboration**: OpenClaw, QwenPaw, Hermes, and experimental DeepSeek Harness Workers coexist in the same IM room. Use the runtime that best fits each role while keeping collaboration visible in Matrix.

- 📦 **MinIO Shared File System**: Introduces a shared file system for inter-Agent information exchange, significantly reducing token consumption in multi-Agent collaboration scenarios.

- 🔐 **Higress AI Gateway**: Centralizes traffic management and mitigates credential-related risks, alleviating user concerns about security vulnerabilities in the native Lobster framework.

- ☎️ **Element IM Client + Tuwunel IM Server (both Matrix protocol-based)**: Eliminating DingTalk/Lark integration overhead and enterprise approval workflows. Enables rapid user onboarding to experience the "delight" of model services within an IM environment, while maintaining compatibility with native OpenClaw IM integration.
- 🧬 **Integrate** [AgentLoop](https://www.aliyun.com/product/agentloop?spm=at.readme.0.0.0) ：Provides capabilities such as full-stack Agent observability and auditing, Agent evaluation and experimentation, and Agent asset management and continuous optimization.

## News

- **2026-12-25**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.3.1) — AgentTeams v1.3.1 lets you inspect a stalled task and ask its Leader to retry a step with updated instructions. Teams and Workers can share avatars across clients. Dashboard adds slide and video review, and the [watchOS and Wear OS previews](https://github.com/agentteams-group/agentteams-app-client/releases/tag/v0.0.2) bring reminders and approvals to your wrist.
- **2026-12-18**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.3.0) — AgentTeams v1.3.0 introduces a new logo and the Debate Squad. You can now give one agent new instructions or stop it while others keep working. During review, rerun just the step that needs changes and the steps that depend on it. Native apps for iOS, Android, and macOS are available in preview and share conversations, tasks, and files with Dashboard v1.4.5.
- **2026-11-30**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.9) — AgentTeams v1.2.9 adds one-click deployment of an AI development squad for a GitHub repository, with roles for implementation, testing, and independent acceptance. The task state machine advances assignments, handoffs, and rework. This release also adds native Steer, proactive reminders, and unified approvals, reduces memory usage for selected runtimes, improves Trace troubleshooting, and pairs with Dashboard v1.4.4.
- **2026-11-20**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.8) — AgentTeams v1.2.8: improves Team delivery from assignment through execution, submission, and acceptance, reducing coordination overhead and context consumption; strengthens main-task/subtask coordination, task-room archival, and Worker recovery across six Harnesses; adds conversation stop/redirect controls, message read status, native approvals, and runtime diagnostics; pairs with Dashboard v1.4.3 for refreshed task boards and team management; and supports a unified Higress entry for `/api` and `/dashboard`.
- **2026-11-12**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.7) — AgentTeams v1.2.7: simplifies one-command startup and data-preserving upgrades; unifies image names and versions for six Harness runtimes, with Managers reusing OpenClaw/QwenPaw images; expands Tracing queries across agents, teams, sessions, and tasks; pairs with Dashboard v1.4.1 for unified team and Agent management, clearer tool-call progress, and fixes across models, MCP, Skills, files, and login.
- **2026-11-08**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.6) — AgentTeams v1.2.6: pairs with Dashboard v1.4.0 for a refreshed workspace, voice input, and optional QwenPaw/Hermes session tracing; adds task pause/resume controls and a team attention inbox; strengthens multi-user permissions and model grants; expands runtime configuration, human file areas, and S3-compatible storage; updates the experimental DeepSeek Harness Worker image to v0.1.1; and improves Matrix collaboration and upgrade reliability.
- **2026-10-16**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.5) — AgentTeams v1.2.5: strengthens coding-tool delegation, Worker configuration management, and in-place QwenPaw runtime upgrades; ships with Dashboard v1.3.1 by default; and fixes multiple issues in MCP registration, Matrix message collaboration, and Worker recovery.
- **2026-09-20**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.4) — AgentTeams v1.2.4: adds TeamHarness task state history, progress tracking, and completion notifications; upgrades to QwenPaw 2.2.1 and Dashboard v1.2.4.9; expands team permissions, auditing, and skill management; introduces the experimental DeepSeek Harness Worker; and improves Worker state persistence and installation reliability.
- **2026-08-22**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.3) — AgentTeams v1.2.3: makes long-running Project workflows visible and controllable through new Controller APIs, `agt` commands, and Dashboard v1.2.4; adds audited human interventions, Project history, and QwenPaw Worker checkpoints; promotes QwenPaw as the recommended local Manager and Worker runtime; and improves Skill recovery, Windows AppService startup, and runtime reliability.
- **2026-08-08**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.2) — AgentTeams v1.2.2: adds Manager-to-Worker custom Skill delivery with validation, storage upload, `Worker.spec.skills` assignment, and QwenPaw hot refresh and enablement without a restart; hardens Manager and Worker Skill loading; and ensures Team Leaders and Workers explicitly join Team Rooms after invitation.
- **2026-08-06**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.1) — AgentTeams v1.2.1: unifies the Manager and Worker runtime stack on QwenPaw 2.0.1, publishes the QwenPaw Worker multi-architecture image, strengthens atomic Matrix and TeamHarness task assignment and CoPaw-to-QwenPaw state migration, adds custom model vision and reasoning capability overrides, and improves Worker lifecycle and runtime management reliability.
- **2026-07-30**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.0) — AgentTeams v1.2.0 (stable): establishes AgentTeams naming and the final Team/Worker resource contracts end to end; adds the optional AgentTeams Dashboard; and improves Worker storage sync, Team routing and lifecycle convergence, installer support for deploying v1.1.2 with its legacy environment and storage contract (earlier releases still require the matching legacy installer), Dashboard reliability, and tooling and diagnostic safety.
- **2026-07-17**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.2.0-beta.1) — AgentTeams v1.2.0-beta.1 (prerelease): completes the public rename from the retired predecessor across images, Kubernetes APIs, Helm, Matrix, storage, and runtime contracts; adds the plugin platform, TeamHarness and WorkerFlow integrations, Matrix AppService and Human SSO, model-provider routing and LLM preflight, plus richer controller observability. Beta installation requires explicit opt-in, while the stable default remains v1.1.2.
- **2026-05-27**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.1.2) — AgentTeams v1.1.2: QwenPaw-first installer with keep-all upgrade flow, Team human coordinators and refreshed Team Leader coordination tools, Nacos remote skills with `sts-agentteams` / `ai-registry` STS scope, Worker CR-name decoupled from runtime name, controller reconcile metrics and graceful shutdown.
- **2026-05-07**: [Release Notes](https://github.com/agentscope-ai/AgentTeams/releases/tag/v1.1.1) | [Changelog](changelog/v1.1.1.md) — AgentTeams v1.1.1: declarative MCP on Worker/Manager/Team CRDs (breaking) and on Team Leader, custom `spec.env` for CRs, Token Plan + Qwen Cloud international + `qwen3.6-plus`, namespace-scoped controller RBAC, optional `SOUL.md` in Worker packages.
- **2026-04-24**: [English](blog/agentteams-1.1.0-release.md) | [中文](blog/zh-cn/agentteams-1.1.0-release.md) — AgentTeams v1.1.0: Kubernetes-native control plane, Hermes autonomous coding agent runtime, 1.7 GB image shrink, agt CLI replaces shell scripts.
- **2026-04-14**: [English](blog/agentteams-k8s-native-multi-agent-collaboration.md) | [中文](blog/zh-cn/agentteams-k8s-native-multi-agent-collaboration.zh-CN.md) — Deep dive: AgentTeams as a Kubernetes-native multi-agent collaboration orchestration system.
- **2026-04-03**: [English](docs/usage/resource-management.md) | [中文](docs/zh-cn/usage/resource-management.md) — AgentTeams 1.0.9: Kubernetes-style declarative resource management (YAML for Worker, Team, Human); Worker Template Marketplace; Manager QwenPaw runtime; Nacos Skills Registry and more.
- **2026-03-14**: [English](blog/agentteams-1.0.6-release.md) | [中文](blog/zh-cn/agentteams-1.0.6-release.md) — AgentTeams 1.0.6: enterprise-grade MCP Server management, zero credential exposure.
- **2026-03-10**: [English](blog/agentteams-1.0.4-release.md) | [中文](blog/zh-cn/agentteams-1.0.4-release.md) — AgentTeams 1.0.4: QwenPaw (formerly CoPaw) Worker support, 80% less memory.
- **2026-03-04**: [English](blog/agentteams-announcement.md) | [中文](blog/zh-cn/agentteams-announcement.md) — AgentTeams open sourced under its former name.

## Why AgentTeams

- **Enterprise-Grade Security**: Worker Agents operate with consumer tokens only. Real credentials (API keys, GitHub PATs) stay in the gateway — Workers can't see them, and neither can attackers.

- **Fully Private**: Matrix is a decentralized, open protocol. Host it yourself, federate with others if you want. No vendor lock-in, no data harvesting.

- **Human-in-the-Loop by Default**: Every Matrix room includes you, the Manager, and the relevant Workers. Watch everything. Jump in anytime. No black boxes.

- **Zero Configuration IM**: Built-in Matrix server means no bot applications, no API approvals, no waiting. Just open Element Web and start chatting.

- **One Command Setup**: `curl | bash` and you're done — AI gateway, Matrix server, file storage, web client, and Manager Agent.

- **Skills Ecosystem**: Workers pull from [skills.sh](https://skills.sh) (80,000+ community skills) on demand. Worker isolation limits what a skill can affect; it does not make third-party skills safe. Prefer known, trusted publishers and review the skill's files and commands before installing it.

## Quick Start

**Prerequisites**: OrbStack, Docker Desktop, Docker Engine, or compatible Podman. If no engine is ready, the installer guides you to install/start one and waits before continuing.

**Resources**: 2 CPU cores + 4 GB RAM minimum. For multiple Workers, 4 cores + 8 GB recommended.

### Install

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

**Windows (PowerShell 7+ recommended):**
```powershell
iwr -UseBasicParsing https://agentteams.cloud/install.ps1 | iex
```

The default command starts the local services and Dashboard without configuration questions. API keys, embedding and Worker runtimes can be configured later. For the interactive setup, add `--manual` (PowerShell: `-Manual`).

### Access

Dashboard opens automatically at http://127.0.0.1:13000 with `admin` prefilled and the generated password copied to your clipboard. Paste the password and sign in; if the browser or clipboard is unavailable, use the address and credentials printed in the terminal.

If no model is configured, use the Manager conversation's configuration link to open model management, enter your API key and choose a model. An exported `AGENTTEAMS_LLM_API_KEY` is preserved. Ask the Manager to create your first Worker and choose its runtime then; Worker images download on demand. See the [quickstart](docs/quickstart.md) for details.

**Mobile**: Use any Matrix client (Element, FluffyChat) and connect to your server address.

**That's it.** No bot applications. No external services. Your AI team runs entirely on your machine.

## Upgrade

Run the same command again and confirm once to keep the original accounts, model settings, data and workspaces. Images are prepared before services are replaced, and the original configuration is backed up. See [upgrade instructions](install/README.md#upgrade-an-existing-local-installation) for recovery and database backup/rollback options.

```bash
# Upgrade to latest (preserves all data)
bash <(curl -fsSL https://agentteams.cloud/install.sh)

# Upgrade to specific version
AGENTTEAMS_VERSION=v1.2.7 bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

## Uninstall

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) uninstall
```

**Windows (PowerShell):**
```powershell
Set-ExecutionPolicy Bypass -Scope Process -Force; $wc=New-Object Net.WebClient; $wc.Encoding=[Text.Encoding]::UTF8; $s=$wc.DownloadString('https://agentteams.cloud/install.ps1'); & ([scriptblock]::Create($s)) uninstall
```

This removes all AgentTeams containers (Manager, Workers, docker-proxy), Docker volume, network, env file, workspace directory, and install log.

## Install on Kubernetes (Helm)

For shared / production deployments you can install AgentTeams on any Kubernetes cluster via the official Helm chart. The default profile bundles the Higress AI gateway, Tuwunel (Matrix), MinIO and the AgentTeams controller — no external dependencies required.

The commands below provide a quick installation path. See the [Kubernetes Deployment Guide](docs/usage/deployment/kubernetes.md) for cluster planning, values files, model services, runtimes, persistence, Ingress, and operations.

**Prerequisites**

- Kubernetes 1.24+ (kind / minikube / k3s / managed K8s — all work)
- Helm 3.7+
- A default StorageClass (for the Tuwunel + MinIO PVCs)

**Install (OpenAI / OpenAI-compatible)**

```bash
helm repo add agentteams https://agentteams.cloud/helm-charts
helm repo update agentteams

helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<your-api-key> \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080
```

For non-OpenAI providers that expose an OpenAI-compatible API, also set `llmBaseUrl`:

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<your-api-key> \
  --set credentials.llmBaseUrl=https://your-provider.example.com/v1 \
  --set credentials.defaultModel=your-model-name \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080
```

For instance, a hosted OpenAI-compatible gateway such as MartLLM would use `credentials.llmBaseUrl=https://api.martllm.com/v1` together with `credentials.defaultModel=deepseek/deepseek-v3.2`.

<details>
<summary>Using Qwen (通义千问) instead</summary>

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --render-subchart-notes \
  --set credentials.llmApiKey=<your-qwen-api-key> \
  --set credentials.llmProvider=qwen \
  --set credentials.defaultModel=qwen3.5-plus \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080
```

</details>

| Value | Required | Description |
|---|---|---|
| `credentials.llmApiKey` | yes | API key for your LLM provider |
| `gateway.publicURL` | yes | Public URL where users will reach Element Web (e.g. `http://localhost:18080` for port-forward, or `https://agentteams.example.com` for an Ingress) |
| `credentials.adminPassword` | recommended | Matrix admin password; auto-generated if left empty (you'll have to read it back from the Secret) |
| `credentials.llmProvider` | no | LLM provider name, defaults to `openai-compat` |
| `credentials.defaultModel` | no | Default model, defaults to `gpt-5.4` |
| `credentials.llmBaseUrl` | no | OpenAI-compatible base URL (e.g. `https://api.deepseek.com/v1`). Leave empty for official OpenAI API |
| `preflight.llm.enabled` | no | Run an install/upgrade hook that validates the LLM API key, base URL, and model before the controller starts. Defaults to `true` |
| `preflight.llm.strict` | no | Fail the Helm install/upgrade when the LLM preflight fails. Defaults to `true`; set to `false` to emit a warning and continue |
| `preflight.llm.timeoutSeconds` | no | Per-request timeout for the LLM preflight HTTP probe. Defaults to `30` |
| `preflight.llm.retries` | no | Retry count for transient LLM preflight failures such as rate limits and provider 5xx responses. Defaults to `2` |
| `preflight.llm.activeDeadlineSeconds` | no | Kubernetes Job active deadline for the preflight hook. Defaults to `120` |
| `preflight.llm.resources` | no | Optional Kubernetes resource requests/limits for the preflight hook container |
| `manager.runtime` | no | Current source chart: `qwenpaw` (default), `openclaw` (legacy, not recommended), `hermes`, `deepseek-harness`, or `openhuman`; `copaw` is a QwenPaw compatibility alias. The Harness image is selected automatically unless overridden |
| `worker.defaultRuntime` | no | `codex` (chart default), `qwenpaw`, `openclaw` (legacy, not recommended), `hermes`, `deepseek-harness`, `openhuman`, or `codex`; legacy `copaw` requires an explicitly pinned old image |

Helm installs run an LLM preflight hook by default. The hook sends a minimal OpenAI-compatible `/chat/completions` request using `credentials.llmApiKey`, `credentials.llmBaseUrl`, and `credentials.defaultModel`; invalid keys, unreachable base URLs, unsupported models, quota errors, and provider outages fail the install before the controller starts. To bypass this check for restricted or offline clusters:

```bash
helm install agentteams agentteams/agentteams \
  -n agentteams-system --create-namespace \
  --set credentials.llmApiKey=<your-api-key> \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080 \
  --set preflight.llm.enabled=false
```

<details>
<summary>Using alternative runtimes (QwenPaw Manager + Hermes Workers)</summary>

Run from the root of the current source checkout:

```bash
helm dependency build helm/agentteams
helm install agentteams ./helm/agentteams \
  -n agentteams-system --create-namespace \
  --set global.imageTag=v1.2.7 \
  --set manager.runtime=qwenpaw \
  --set worker.defaultRuntime=hermes \
  --set credentials.llmApiKey=<your-api-key> \
  --set credentials.llmBaseUrl=https://your-provider.example.com/v1 \
  --set credentials.defaultModel=your-model-name \
  --set credentials.adminPassword=<your-admin-password> \
  --set gateway.publicURL=http://localhost:18080
```

The current source chart selects the QwenPaw Harness image automatically. Configure shared Harness images through `worker.defaultImage.<runtime>` and override `manager.image` only for custom images. See the [Kubernetes guide](docs/usage/deployment/kubernetes.md) for chart/image version selection.

</details>

**Multi-Region Image Registry**

Images point to the China region by default. When deploying outside China, use a nearby registry for faster pulls:

| Region | Registry |
|---|---|
| China (default) | `higress-registry.cn-hangzhou.cr.aliyuncs.com/higress` |
| North America | `higress-registry.us-west-1.cr.aliyuncs.com/higress` |
| Southeast Asia | `higress-registry.ap-southeast-7.cr.aliyuncs.com/higress` |

`global.imageRegistry` affects only subcharts that consume that global value. The Controller, Manager, Workers, Tuwunel, MinIO, and Element Web use their own complete `image.repository` values. Override every relevant image in a values file when switching regions or using a private registry. See the [Kubernetes Deployment Guide](docs/usage/deployment/kubernetes.md) and [`helm/agentteams/values.yaml`](helm/agentteams/values.yaml) for the complete configuration.

**Access**

For a temporary local admin session, forward the Higress Gateway:

```bash
kubectl port-forward -n agentteams-system svc/higress-gateway 18080:80
```

Then open http://localhost:18080 and log in to Element Web. The port-forward
ends when the command exits and is not suitable for shared access.

For company or Internet access, expose only `svc/higress-gateway` through an
HTTPS Ingress or LoadBalancer. `gateway.publicURL` is written into the Element
Web configuration as its Matrix homeserver URL, so it must exactly match the
public origin that users open (for example, `https://agentteams.example.com`).

1. Point the public DNS name at your Ingress controller or load balancer.
2. Provision a TLS certificate Secret in `agentteams-system`.
3. Set the same origin on the Helm release:

```bash
helm upgrade agentteams agentteams/agentteams \
  -n agentteams-system --reuse-values \
  --set gateway.publicURL=https://agentteams.example.com
```

4. Route that host to the Higress Gateway. This generic example assumes an
   NGINX IngressClass and an existing `agentteams-tls` Secret; replace both to
   match your cluster:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: agentteams
  namespace: agentteams-system
spec:
  ingressClassName: nginx
  tls:
    - hosts:
        - agentteams.example.com
      secretName: agentteams-tls
  rules:
    - host: agentteams.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: higress-gateway
                port:
                  number: 80
```

Verify both the web entry point and Matrix routing after DNS and TLS are ready:

```bash
curl -fsSI https://agentteams.example.com/
curl -fsS https://agentteams.example.com/_matrix/client/versions
```

Keep the controller API, Tuwunel, MinIO, and the Higress Console private unless
you apply separate authentication and network policy. Use HTTPS for shared
access because Matrix login credentials and access tokens pass through this
endpoint. A `LoadBalancer` Service can replace the Ingress, but the DNS, TLS,
and `gateway.publicURL` requirements remain the same.

**Upgrade**

From the source checkout, set `VERSION` to the published chart version without `v`. [Check prerequisites and backups](docs/usage/deployment/kubernetes.md#12-upgrade), drain tasks and review the preview before running the last command.

```bash
python3 install/k8s_upgrade.py --version "$VERSION"
python3 install/k8s_upgrade.py --version "$VERSION" --apply
```

**Uninstall**

```bash
helm uninstall agentteams -n agentteams-system
kubectl delete namespace agentteams-system
```

For the Kubernetes-native architecture (CRDs, controller, declarative `Worker` / `Team` / `Human` resources), see [docs/design/k8s-native-orchestration.md](docs/design/k8s-native-orchestration.md).

## How It Works

### Manager as Your AI Chief of Staff

```
You: Create a Worker named alice for frontend development

Manager: Done. Worker alice is ready.
         Room: Worker: Alice
         Tell alice what to build.

You: @alice implement a login page with React

Alice: On it... [a few minutes later]
       Done. PR submitted: https://github.com/xxx/pull/1
```

<p align="center">
  <img src="https://img.alicdn.com/imgextra/i4/O1CN01wHWaJQ29KV3j5vryD_!!6000000008049-0-tps-589-1280.jpg" width="240" />
  &nbsp;&nbsp;&nbsp;&nbsp;
  <img src="https://img.alicdn.com/imgextra/i2/O1CN01q9L67J245mFT0fPXH_!!6000000007340-0-tps-589-1280.jpg" width="240" />
</p>
<p align="center">
  <sub>① Manager creates a Worker and assigns tasks</sub>
  &nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;
  <sub>② You can also direct Workers directly in the room</sub>
</p>

### Security Model

```
Worker (consumer token only)
    → Higress AI Gateway (holds real API keys, GitHub PAT)
        → LLM API / GitHub API / MCP Servers
```

Workers see only their consumer token. The gateway handles all real credentials. The Manager knows what Workers are doing but never touches the actual keys.

### Human in the Loop

Every Matrix Room includes you, the Manager, and relevant Workers:

```
You: @bob wait, change the password rule to minimum 8 chars
Bob: Got it, updated.
Alice: Frontend validation updated too.
```

No hidden agent-to-agent calls. Everything is visible and intervenable.

## Multi-Runtime Collaboration

AgentTeams provides multiple Worker runtime families that can **coexist in the same IM room**, collaborating on tasks together:

- **OpenClaw** (Node.js) — General-purpose agent with rich skills ecosystem, ideal for task orchestration and tool calling
- **QwenPaw** (Python) — Lightweight runtime, suited for browser automation and quick tasks
- **Hermes** ([hermes-agent](https://github.com/NousResearch/hermes-agent)) — Autonomous coding agent with terminal sandbox, self-improving skills, and persistent memory
- **DeepSeek Harness** (experimental) — Headless coding agent with room-scoped session continuation, Matrix file exchange, and restart recovery; currently pinned to a tested DSH release candidate
- **Google Antigravity** uses the official CLI for Google sign-in and supports Managers, Leaders and Workers.
- **Qoder** uses a Qoder account subscription for Leaders and Workers.

Starting with v1.3.2, Docker installs select matching images for both runtimes. Until the images are published, see [local builds and mobile sign-in](docs/usage/integrations/subscription-harnesses.md).

The `copaw` value remains available for compatibility with existing CoPaw Workers; the current CRD accepts both `copaw` and `qwenpaw`. Each runtime excels at different tasks. A common pattern is to use deterministic agents (OpenClaw/QwenPaw) as Leaders to decompose and assign work, and Hermes Workers for autonomous code execution. All runtimes communicate through Matrix rooms—fully visible and fully intervenable.

```bash
# Switch any worker's runtime in place
agt update worker --runtime hermes
```

Harness implementations are maintained in independent `agentteams-group` repositories: [OpenClaw](https://github.com/agentteams-group/agentteams-harness-openclaw), [QwenPaw](https://github.com/agentteams-group/agentteams-harness-qwenpaw), [Hermes](https://github.com/agentteams-group/agentteams-harness-hermes), [DeepSeek](https://github.com/agentteams-group/agentteams-harness-deepseek), [OpenHuman](https://github.com/agentteams-group/agentteams-harness-openhuman), [Codex](https://github.com/agentteams-group/agentteams-harness-codex), [Google Antigravity](https://github.com/agentteams-group/agentteams-harness-antigravity), [Qoder](https://github.com/agentteams-group/agentteams-harness-qoder). Core pins their source revisions for builds.

## Architecture

```
┌───────────────────────────────────────────────┐
│            agentteams-controller                  │
│  Higress │ Tuwunel │ MinIO │ Element Web      │
└──────────────────┬────────────────────────────┘
                   │ Matrix + HTTP Files
┌──────────────────┴──────────┐
│     agentteams-manager-agent     │
│     Manager (OpenClaw/       │
│       QwenPaw)               │
└──────────────────┬──────────┘
                   │
┌──────────────────┼────────────────────────────┐
│                  │                            │
▼                  ▼                            ▼
Worker Alice    Worker Bob              Worker Charlie
(OpenClaw)      (QwenPaw)               (Hermes)
```

| Component | Role |
|-----------|------|
| agentteams-controller | Kubernetes-native control plane, reconciles Worker/Team/Manager CRs |
| Higress AI Gateway | LLM proxy, MCP Server hosting, credential management |
| Tuwunel (Matrix) | Self-hosted IM server for all Agent + Human communication |
| Element Web | Browser client, zero setup |
| MinIO | Centralized file storage, Workers are stateless |

## AgentTeams vs OpenClaw Native

| | OpenClaw Native | AgentTeams |
|---|---|---|
| Deployment | Single process | Distributed containers |
| Agent creation | Manual config + restart | Conversational |
| Credentials | Each agent holds real keys | Workers only hold consumer tokens |
| Human visibility | Optional | Built-in (Matrix Rooms) |
| Mobile access | Depends on channel setup | Any Matrix client, zero config |
| Monitoring | None | Manager heartbeat, visible in Room |

## Documentation

Start with the [Dashboard Guide](docs/usage/dashboard.md) for the v1.4.1 workspace, model setup, teams, files, and Tracing.

Browse the [documentation directory](docs/), or start with the overview and quickstart:

| | |
|---|---|
| [docs/overview.md](docs/overview.md) | Product overview, core concepts, and documentation map |
| [docs/quickstart.md](docs/quickstart.md) | Step-by-step guide |
| [docs/usage/use-cases.md](docs/usage/use-cases.md) | Software delivery, research, content, incident analysis, and long-running project collaboration examples |
| [docs/usage/deployment/local.md](docs/usage/deployment/local.md) | Local instance creation, installation options, upgrades, and uninstalling |
| [docs/design/architecture.md](docs/design/architecture.md) | System architecture deep dive (also available in [中文](docs/zh-cn/design/architecture.md)) |
| [docs/design/k8s-native-orchestration.md](docs/design/k8s-native-orchestration.md) | Kubernetes-native multi-Agent orchestration: CRDs, controller, declarative resources (also available in [中文](docs/zh-cn/design/k8s-native-orchestration.md)) |
| [docs/usage/manager-guide.md](docs/usage/manager-guide.md) | Manager configuration |
| [docs/usage/worker-guide.md](docs/usage/worker-guide.md) | Worker deployment |
| [docs/usage/single-and-multi-user.md](docs/usage/single-and-multi-user.md) | One deployment for one person or many: roles, permission levels, and what changes when you add people (also available in [中文](docs/zh-cn/usage/single-and-multi-user.md)) |
| [docs/usage/project-workflow-api.md](docs/usage/project-workflow-api.md) | Project / workflow inspection API (also available in [中文](docs/zh-cn/usage/project-workflow-api.md)) |
| [docs/usage/module-update.md](docs/usage/module-update.md) | Module update & distribution: Millforge channels, release index, and the three install planes (also available in [中文](docs/zh-cn/usage/module-update.md)) |
| [docs/usage/higress-gateway-api.md](docs/usage/higress-gateway-api.md) | Higress gateway external API reference (LLM / MCP / exposed ports / Console) (also available in [中文](docs/zh-cn/usage/higress-gateway-api.md)) |
| [docs/usage/development.md](docs/usage/development.md) | Contributing and local dev (also available in [中文](docs/zh-cn/usage/development.md)) |
| [Harness integration guide](docs/design/harness-integration-guide.md) | Runtime onboarding, Task collaboration, recovery, and acceptance criteria (中文) |

The remaining design documents (skill catalog, worker channels/chats APIs, room power levels, capability foundation, human update / audit / AI-routes APIs, L2/L3 scoped access, member runtime config contract, team skills, agent pod template, TeamHarness v0.1 boundary) are indexed in the [中文 documentation table](README.zh-CN.md) — all are also available under `docs/zh-cn/design/`, except a few (`docs/design/internal/`, part of `docs/design/teamharness/`) that are natively written in Chinese upstream.

## Troubleshooting

```bash
docker exec -it agentteams-manager cat /var/log/agentteams/manager-agent.log
```

See [docs/usage/troubleshooting/faq.md](docs/usage/troubleshooting/faq.md) for common issues (also available in [中文](docs/zh-cn/usage/troubleshooting/faq.md)).

### Reporting Bugs

Export your Matrix message logs and let an AI tool analyze them against the codebase before filing an issue — this helps us fix bugs much faster.

```bash
# Export debug logs (Matrix messages + agent sessions, PII auto-redacted)
python scripts/export-debug-log.py --range 1h
```

Then open the AgentTeams repo in Cursor, Claude Code, or similar AI tool and ask:

> "Read the JSONL files in debug-log/. Analyze the Matrix message logs and agent session logs together. Cross-reference with the AgentTeams codebase to identify the root cause of [describe your bug]."

Include the AI's analysis in your [bug report](https://github.com/agentscope-ai/AgentTeams/issues/new?template=bug_report.yml).

You can also let the AI tool submit the issue or PR directly. Install [GitHub CLI](https://cli.github.com/), run `gh auth login` to authenticate in your browser, then add the [OpenClaw GitHub skill](https://github.com/openclaw/openclaw/blob/main/skills/github/SKILL.md) to your AI coding tool (Cursor, Claude Code, etc.). After that, just ask it to file the issue or open a PR based on its analysis.

## Build & Test

```bash
make build          # Build all images
make test           # Build + run all integration tests
make test-quick     # Smoke test only
```

## Other Commands

```bash
make replay TASK="Create a Worker named alice for frontend development"
make uninstall
make help
```

## Community

- [Discord](https://discord.gg/NVjNA4BAVw)
- [GitHub Issues](https://github.com/agentscope-ai/AgentTeams/issues)

## License

Apache License 2.0
