# AgentTeams Codebase Navigation Guide

This file helps AI Agents (and human developers) quickly understand the project structure and find relevant code.

## What is AgentTeams

AgentTeams is an open-source Agent Teams system that uses IM (Matrix protocol) for multi-Agent collaboration with human-in-the-loop oversight. It consists of a Manager Agent (coordinator) and Worker Agents (task executors), connected via an AI Gateway (Higress), Matrix Homeserver (Tuwunel), and HTTP file storage (MinIO or cloud OSS). Production-style deployments use the Kubernetes operator and Helm chart; local installs use the website-maintained installer at `https://agentteams.cloud/install.sh` or `install.ps1` to start the embedded container stack.

## Project Structure

```
AgentTeams/
├── agentteams-controller/   # Kubernetes operator (Go): reconciles Worker, Manager, Team, Human CRDs
├── helm/                # Helm chart (K8s): Higress, Tuwunel, MinIO, controller, Manager CR, defaults
├── manager/             # Manager images: OpenClaw-based (Dockerfile) and QwenPaw-based (Dockerfile.qwenpaw)
├── worker/              # Pinned submodule: agentteams-group/agentteams-harness-openclaw
├── qwenpaw/             # Pinned submodule: agentteams-group/agentteams-harness-qwenpaw
├── hermes/              # Pinned submodule: agentteams-group/agentteams-harness-hermes
├── deepseek-harness/    # Pinned submodule: agentteams-group/agentteams-harness-deepseek
├── openhuman/           # Git submodule: agentteams-group/agentteams-harness-openhuman
├── openclaw-base/       # Base image: Ubuntu + Node.js + bundled agent assets + mcporter
├── shared/lib/          # Shared shell libs copied into images (agentteams-env.sh, render-skills.sh, …)
├── install/             # Install documentation, import/upgrade helpers and tests; full installer lives in website repo
├── scripts/             # Project-level utilities (e.g. replay-task.sh)
├── tests/               # Automated integration tests
├── docs/                # User-facing documentation
│   └── design/          # Design notes and API specs under docs/design/
├── changelog/           # Archived release notes from earlier releases
├── hack/                # Maintenance helpers (e.g. image mirror scripts)
├── migrate/             # Optional migration helpers
├── blog/                # Announcement / blog source
└── .github/workflows/   # CI: build images, tests, release automation
```

Logs and local artifacts (for example replay logs) stay out of git via `.gitignore`.

## Runtime model

**Worker runtimes** (per Worker CR `spec.runtime`, registry, or install defaults):

| Runtime   | Stack | Role |
|-----------|--------|------|
| `openclaw` | Node.js / OpenClaw | Legacy compatibility Worker runtime |
| `qwenpaw` | Python / QwenPaw | Alternative shared Worker runtime |
| `openhuman` | Rust / OpenHuman | Native Matrix Worker runtime |
| `codex` | Independent Codex Harness | Default for newly created Workers; shared Manager/Worker image |
| `claudecode` | Native Claude Agent SDK / Claude Code | Shared Manager, Leader and Worker image |
| `copaw` (legacy) | Python / AgentScope via CoPaw | Legacy workers only (EOL; do not use for new workers) |
| `hermes`   | Python / `hermes-worker` package | Alternative worker runtime (Matrix bridge + policies under `hermes/src/`) |
| `deepseek-harness` | Node.js / DeepSeek Harness | Experimental headless Worker runtime pinned to a tested DSH release |
| `pi` | Node.js / Pi coding agent | Pi Harness Worker runtime (RPC-mode bridge over the Pi CLI; gateway-native model via `models.json`) |

**Manager runtimes** (container env `AGENTTEAMS_MANAGER_RUNTIME`, Manager CR / Helm `manager.runtime` where applicable):

| Runtime   | Behavior |
|-----------|-----------|
| `openclaw` | Shared OpenClaw Worker image and entrypoint; Manager role assets and credentials are projected by the controller. |
| `qwenpaw` (local installer default) | Shared QwenPaw Harness image and `qwenpaw-worker-entrypoint.sh`; `runtime.yaml` selects the Manager role, with TeamHarness communication and `agt` management tools. |
| `hermes` | Shared Hermes image; Manager instructions are bound into the native system prompt and Matrix policies remain scoped to DM/group senders. |
| `deepseek-harness` | Shared DSH image; TeamHarness selects Manager context and skills without requiring Team membership. |
| `openhuman` | Shared OpenHuman image; native Matrix receives explicitly mentioned Manager messages across joined rooms. |
| `codex` | Updated shared Codex image; consumes Manager prompts/skills and sender policy through the member contract; requires a Responses API route. |
| `claudecode` | Shared Claude Code image; Manager role uses the same native SDK and standard member approval/channel policy. |

The supported Manager Harnesses use their Worker image and entrypoint for Manager, Leader, and Worker. Manager defaults to QwenPaw and newly created Workers default to Codex; preserve explicit runtime/image selections. Helm defaults to QwenPaw; the local installer offers QwenPaw and OpenClaw. Core v1.2.7 publishes six shared Harness images with tag `v1.2.7`, including the Worker-only Codex image, and does not publish dedicated Manager images. Use an updated Codex image explicitly for the Manager role until a release containing that support is published. The controller projects role, credentials, prompts, and policy; the Manager remains a Manager API resource. The legacy Manager selector `copaw` resolves to QwenPaw without changing the CoPaw Worker runtime. `agt message` supplies cross-room messaging when a Harness lacks a native tool. OpenClaw keeps the controller compatibility projection separate from its SDK-owned native config so SDK migrations survive controller updates.

**Deployment runtime** (`AGENTTEAMS_RUNTIME`): local embedded stack, `aliyun`, or `k8s` selects infrastructure and storage integration. Controller/installer infrastructure bootstrap is separate from the shared Harness entrypoints.

## `manager/agent/` layout (legacy Manager assets and current member templates)

Shared Manager, Leader and Worker role content lives under `plugins/teamharness/prompts/` and `plugins/teamharness/skills/`. `make stage-agent-assets` assembles those role bundles for Controller images, including the native Worker Task lifecycle in each compatibility template. The embedded image reuses the assembled role bundles. Do not restore separate Leader business prompts or skills under `manager/agent/`; that tree retains compatibility templates, Leader identity and legacy installer assets.

```
manager/agent/
├── AGENTS.md                    # OpenClaw Manager — primary bootstrap instructions
├── HEARTBEAT.md                 # OpenClaw Manager — periodic duties
├── SOUL.md                      # OpenClaw Manager — personality (often filled by onboarding)
├── TOOLS.md                     # Optional; referenced where applicable
├── skills/                      # Manager skills (shared by OpenClaw and CoPaw Managers)
│   └── <name>/                  # e.g. task-management, worker-management, … (each with SKILL.md)
├── skills-alpha/                # Experimental / optional skill packages
├── copaw-manager-agent/         # CoPaw Manager overrides
│   ├── AGENTS.md                # Replaces workspace AGENTS.md for CoPaw Manager
│   └── HEARTBEAT.md             # Replaces workspace HEARTBEAT.md for CoPaw Manager
├── worker-agent/                # Builtin OpenClaw Worker workspace template
├── copaw-worker-agent/          # Builtin CoPaw Worker workspace template
├── hermes-worker-agent/         # Builtin Hermes Worker workspace template
├── openhuman-worker-agent/      # Builtin OpenHuman Worker workspace template
├── team-leader-agent/           # Leader identity template; prompts/skills assembled from TeamHarness
└── worker-skills/               # Extra worker skill templates (e.g. GitHub) pushed on demand
```

**Which files apply at startup**

- **Shared Managers**: Controller projects `runtime.yaml`, the common Manager prompt/skills, and native compatibility config where required. QwenPaw/DSH use TeamHarness adapters; OpenClaw, Hermes, and OpenHuman bind these assets into their native config/prompt inputs.
- **Legacy Managers**: `upgrade-builtins.sh` retains the old OpenClaw/CoPaw workspace migration logic; current shared Harness images use their own entrypoints.
- **Workers**: the controller (or local registry) records `runtime` per worker; init scripts materialize the matching `*-worker-agent/` tree into that worker’s storage.

**Template mirrors (skills and prompts)**: the `AGENTS.md` prompt file and the `skills/` copies inside `worker-agent/`, `hermes-worker-agent/` and `copaw-worker-agent/` are build-time mirrors of `plugins/teamharness/` (`prompts/agent/worker.md` → `AGENTS.md`; `skills/{team,agent}/*` → the communication / file-sharing / task-execution / mcporter / find-skills skill dirs). The teamharness dirs are the source of truth, and `make stage-agent-assets` re-asserts that content when staging the Controller image — legacy workspace-bootstrap text that remains in a template copy is not shipped. Keep the mirror copies in sync with the source of truth; do not edit a mirror copy alone. `openhuman-worker-agent/` keeps runtime-specific variants (its own skill home layout) and is deliberately not a mirror. `team-leader-agent/` ships no repo prompt/skill copies at all — its `AGENTS.md` / `HEARTBEAT.md` / skills are assembled from `plugins/teamharness/prompts/agent/leader*.md` + team skills purely at staging time.

**Legacy template rendering**: `shared/lib/render-skills.sh` runs from `start-manager-agent.sh`. Shared Harness adapters consume the Controller-written role contract instead.

## Key Entry Points

### To understand the architecture

- Read [docs/design/architecture.md](docs/design/architecture.md) for system overview and component diagram
- Read [TeamHarness contracts](docs/design/teamharness/boundary-and-contracts.md) for runtime boundaries
- Read the [Dashboard Guide](docs/usage/dashboard.md) for the user workspace

### Kubernetes deployment

- [helm/agentteams/](helm/agentteams/) — primary Helm chart (`Chart.yaml`, `values.yaml`): matrix, gateway, storage, controller, Manager CR, worker defaults, optional Element Web and CMS hooks

### Controller (operator) development

- [agentteams-controller/](agentteams-controller/) — Go operator: CRD definitions under `api/v1beta1/`, reconcilers, `agt` CLI baked into Manager/Worker images

### To build and run

- [Makefile](Makefile) — unified build/test/push/install/replay interface (`make help` for all targets)
- [docs/quickstart.md](docs/quickstart.md) — end-to-end guide from zero to working team
- [bash <(curl -fsSL https://agentteams.cloud/install.sh)](https://agentteams.cloud/install.sh) — local installation script
- [scripts/replay-task.sh](scripts/replay-task.sh) — send tasks to Manager via Matrix CLI

### Local full build (from source)

The image dependency chain is: `openclaw-base` → `manager` / `worker`. Hermes and DeepSeek Harness worker images and the controller image are additional build targets; see the `Makefile` for current image names.

By default, `OPENCLAW_BASE_IMAGE` points to the remote registry (`higress-registry.cn-hangzhou.cr.aliyuncs.com/agentteams/openclaw-base`). When building locally from a modified `openclaw-base`, you **must** override it to the local image name so that manager/worker actually use your local base:

```bash
# Step 1: Build openclaw-base
make build-openclaw-base

# Step 2: Build manager, worker using the LOCAL base
make build-manager build-worker \
    OPENCLAW_BASE_IMAGE=agentteams/openclaw-base \
    OPENCLAW_BASE_VERSION=latest
```

**Common pitfall**: Running `make build-manager build-worker OPENCLAW_BASE_VERSION=latest` without `OPENCLAW_BASE_IMAGE=agentteams/openclaw-base` will pull the remote registry's `:latest` tag instead of using the locally-built image. Always set both variables together for local builds.

**Proxy support**: If behind an HTTP proxy, pass proxy build args. This covers APT, PIP, NPM and all other network access — no mirror args needed:

```bash
PROXY_ARGS="--build-arg HTTP_PROXY=http://host.containers.internal:1087 \
    --build-arg HTTPS_PROXY=http://host.containers.internal:1087 \
    --build-arg http_proxy=http://host.containers.internal:1087 \
    --build-arg https_proxy=http://host.containers.internal:1087"

make build-embedded build-manager build-worker DOCKER_BUILD_ARGS="${PROXY_ARGS}"
```

Note: use `host.containers.internal` for Podman on macOS, `host.docker.internal` for Docker Desktop.

**China build acceleration (without proxy)**: All Dockerfiles default to official sources. For builds in China without proxy, pass mirror args:

```bash
# APT mirror (for Ubuntu/Debian-based images: openclaw-base, manager-qwenpaw, embedded)
make build-embedded DOCKER_BUILD_ARGS="--build-arg APT_MIRROR=mirrors.aliyun.com"

# PIP mirror (for Python-based images: manager-qwenpaw)
make build-manager-qwenpaw DOCKER_BUILD_ARGS="--build-arg APT_MIRROR=mirrors.aliyun.com --build-arg PIP_INDEX_URL=https://mirrors.aliyun.com/pypi/simple/"

# NPM mirror (for Node.js-based images: openclaw-base)
make build-openclaw-base DOCKER_BUILD_ARGS="--build-arg APT_MIRROR=mirrors.aliyun.com --build-arg NPM_REGISTRY=https://registry.npmmirror.com/"
```

### To modify the Manager container

- [worker/Dockerfile](https://github.com/agentteams-group/agentteams-harness-openclaw/blob/main/Dockerfile) and [worker/scripts/worker-entrypoint.sh](https://github.com/agentteams-group/agentteams-harness-openclaw/blob/main/scripts/worker-entrypoint.sh) — shared OpenClaw Harness; [manager/Dockerfile](manager/Dockerfile) is a compatibility wrapper
- [qwenpaw/Dockerfile](https://github.com/agentteams-group/agentteams-harness-qwenpaw/blob/main/Dockerfile) — shared QwenPaw Harness for Manager, Leader, and Worker; [manager/Dockerfile.qwenpaw](manager/Dockerfile.qwenpaw) only aliases an explicitly supplied Harness image
- [manager/supervisord.conf](manager/supervisord.conf) — process orchestration (local embedded stack)
- [hermes/](hermes/), [deepseek-harness/](deepseek-harness/), [openhuman/](openhuman/) — shared entrypoints and native Manager role bindings for the other Harnesses
- [plugins/teamharness/prompts/manager/](plugins/teamharness/prompts/manager/) and [plugins/teamharness/skills/manager/](plugins/teamharness/skills/manager/) — common role instructions and resource-management tools
- [manager/scripts/init/](manager/scripts/init/) — legacy startup and migration scripts, including `start-manager-agent.sh` and `upgrade-builtins.sh`
- [manager/scripts/lib/](manager/scripts/lib/) — shared libraries (`base.sh`, `container-api.sh`, …)
- [manager/configs/](manager/configs/) — init-time configuration templates (e.g. `manager-openclaw.json.tmpl`)

The Manager uses the selected Harness image. Higress, Tuwunel, MinIO, and Element Web are brought up by **Helm** or **install/**; embedded infrastructure runs in the Controller image.

### To modify the Worker container (OpenClaw)

- [worker/Dockerfile](https://github.com/agentteams-group/agentteams-harness-openclaw/blob/main/Dockerfile) — build definition (Node.js from build stage / openclaw-base pattern)
- [worker/scripts/worker-entrypoint.sh](https://github.com/agentteams-group/agentteams-harness-openclaw/blob/main/scripts/worker-entrypoint.sh) — startup logic

### To modify the Hermes worker runtime

- [agentteams-harness-hermes](https://github.com/agentteams-group/agentteams-harness-hermes) — canonical Hermes runtime source, tests and standalone image CI
- [hermes/](hermes/) — pinned Git submodule; run `git submodule update --init --recursive` after cloning or updating

### To modify the DeepSeek Harness worker runtime

- [deepseek-harness/](deepseek-harness/) — managed image, Matrix bridge, persisted room sessions, and runtime tests
- [deepseek-harness/plugins/teamharness/adapters/deepseek-harness/](https://github.com/agentteams-group/agentteams-harness-deepseek/tree/main/plugins/teamharness/adapters/deepseek-harness) — DSH-native TeamHarness adapter and compatibility checks

### To modify the OpenHuman worker runtime

- [agentteams-group/agentteams-harness-openhuman](https://github.com/agentteams-group/agentteams-harness-openhuman) — independent Rust runtime integration, checked out as the `openhuman/` Git submodule
- [openhuman/Dockerfile](https://github.com/agentteams-group/agentteams-harness-openhuman/blob/main/Dockerfile) — Build from the Harness directory with `--build-context agentteams=.` pointing to this Core checkout. Multi-stage build: `rust:1.93-bookworm` → `debian:bookworm-slim`
- [openhuman/scripts/openhuman-worker-entrypoint.sh](https://github.com/agentteams-group/agentteams-harness-openhuman/blob/main/scripts/openhuman-worker-entrypoint.sh) — Entrypoint: config.toml generation, MinIO sync, health check
- [manager/agent/openhuman-worker-agent/](manager/agent/openhuman-worker-agent/) — Agent template and skills

### To manage Worker containers via socket (local Docker)

- [manager/scripts/lib/container-api.sh](manager/scripts/lib/container-api.sh) — Docker/Podman REST API helpers for direct Worker creation on the Manager host

In `k8s` / `aliyun` modes, Workers are created via the controller API instead of a local socket.

### To modify Agent behavior

- [manager/agent/SOUL.md](manager/agent/SOUL.md) — OpenClaw Manager personality and rules
- [manager/agent/HEARTBEAT.md](manager/agent/HEARTBEAT.md) — OpenClaw Manager periodic check routine
- [manager/agent/skills/](manager/agent/skills/) — Manager skills (each skill directory contains `SKILL.md` and optional `scripts/` / `references/`)
- [manager/agent/copaw-manager-agent/](manager/agent/copaw-manager-agent/) — CoPaw Manager prompt overrides
- [manager/agent/worker-skills/](manager/agent/worker-skills/) — Skill definitions pushed to Workers on creation
- [manager/agent/worker-skills/github-operations/SKILL.md](manager/agent/worker-skills/github-operations/SKILL.md) — Worker GitHub skill (on-demand)

### To modify CI/CD

- [.github/workflows/](.github/workflows/) — GitHub Actions workflows
- [tests/](tests/) — integration test suite

### To modify Higress routing and initialization

- [manager/scripts/init/setup-higress.sh](manager/scripts/init/setup-higress.sh) — route, consumer, MCP server setup (local / full console mode)
- [docs/usage/higress-gateway-api.md](docs/usage/higress-gateway-api.md) — gateway management API guide

## Technology Stack

| Component | Technology | Purpose |
|-----------|-----------|---------|
| Kubernetes operator | agentteams-controller (Go) | Reconciles Worker / Manager / Team / Human CRDs; REST API; worker lifecycle |
| AI Gateway | Higress (chart or external) | LLM proxy, MCP Server hosting, consumer auth, route management |
| Matrix Server | Tuwunel (conduwuit fork) | IM between Agents and Human |
| Matrix Client | Element Web (optional) | Browser-based IM interface |
| File System | MinIO or OSS | Centralized object storage for workspaces and agent state |
| Agent Framework | OpenClaw (fork) | Legacy compatibility Manager/Worker runtime (Node.js gateway + Matrix plugin) |
| Agent Framework | QwenPaw | Default Manager runtime; alternative Worker runtime |
| Agent Framework | CoPaw (Python / AgentScope) | Legacy Workers only; Manager selector maps to QwenPaw |
| Agent Framework | Hermes (`hermes-worker`) | Alternative Python Worker runtime |
| Agent Framework | DeepSeek Harness (`@deepseek-ai/dsh`) | Experimental headless Worker runtime with room-scoped session continuation |
| Agent Framework | OpenHuman (`openhuman-core`) | Alternative Rust Worker runtime with native Matrix |
| MCP CLI | mcporter | Worker calls MCP Server tools via CLI |

## Release Notes Policy

Pull requests do not update a shared changelog file. When a release tag is published, the release workflow automatically generates the change list from pull requests merged since the previous release.

## Key Design Patterns

1. **All communication in Matrix Rooms**: Human + Manager + Worker are all in the same Room. Human sees everything, can intervene anytime.
2. **Centralized file system**: All Agent configs and state stored in MinIO (or cloud object storage). Workers are stateless — destroy and recreate freely.
3. **Unified credential management**: Worker uses one Consumer key-auth token for both LLM and MCP Server access. Manager controls permissions.
4. **Skills as documentation**: Each SKILL.md is a self-contained reference that tells the Agent how to use an API or tool.

## Defensive Guardrails

Five numbered rules. Each rule is citable by number (e.g. "guardrail 3") in
reviews and incidents; the single quota table below lists the default value
and code source for every gate. Where a limit is "no default", that is the
defensive choice: the caller must decide explicitly.

### Rule 1 — Token gate: account, never cap

Token usage in a loop is a **passive, monotonically increasing ledger**
(`tokens_used` in the project's loop budget). It is recorded for
observability and cost review but never blocks, throttles, or truncates
work — no token cap exists by design, so a loop cannot be silently
starved or silently extended on tokens.

### Rule 2 — Human-touch gate: structured requests only

Human attention is structural, not ambient:

- Task level — taskflow `request_attention`: `options` (when provided)
  is a list of `{id, label}` with **at most 10 entries** and unique
  non-empty string ids; `suggested` must be one of the provided option
  ids and is advisory only, never auto-applied; the deadline is
  `timeoutAt` (ISO 8601, `expiresAt` is a compatibility alias). Per the
  task-execution skill, decision-type requests should provide options
  so a human can answer structurally.
- Loop level — an iteration decided `ask_user` parks the loop in
  `waiting_user` until a human answers.

While a request is open the agent must not guess or resolve it itself.
Re-requesting the same kind before it is resolved is idempotent (reuses
the recorded event, no new room ping); closing requires an existing
record of that kind plus `resolved: true`, also without a new ping.

### Rule 3 — Retry gate: bounded, idempotent, loud on exhaustion

Retries are always bounded and deduplicated, and an exhausted retry is
**an error, never a silent success**:

- Matrix room sends retry at most 3 times with exponential backoff
  (base 1.0 s, doubling, plus 0–0.5 s jitter); the server's
  `retry_after_ms` is preferred over the computed delay; only 5xx, 429,
  and network errors are retryable; one `tx_id` is reused across
  attempts so a retried send cannot duplicate. Exhaustion logs an
  error and fails (raises, or returns the error response to the
  caller) — never a silent success.
- Shared-storage sync uses 3 attempts (backoffs 0.1 s, 0.25 s) for
  project sync and 3 attempts for metadata reads; project sync returns
  `False` on exhaustion, while the consistent metadata-read helper reports
  a read error. Callers must check the failure result.
- Worker task submissions retry idempotently: resubmitting the exact
  same status/summary/deliverables reuses the original submission;
  changing any digest input conflicts and blocks until a Leader
  decision.

### Rule 4 — Timeout gate: every long operation has an explicit bound

Use explicit bounds for long operations: Matrix sync defaults to 30 s
(the configured sync timeout can override it); the typing
indicator runs a 30 s server timeout with 25 s renewal and a 120 s
maximum duration; the LLM first-content and idle timeouts default to 300 s
(override with `AGENTTEAMS_LLM_STREAM_TIMEOUT_S`). A task attention
deadline (`timeoutAt`) is optional and caller-set; an omitted deadline
does not expire automatically. A loop's `maxIterations` is required and
has no default — a loop must declare its size.

### Rule 5 — Budget gate: tier defaults, flag don't truncate

Loop iteration budgets default by cost-model tier — `simple` = 3,
`standard` = 5, `full` = 10 — and an explicit `iteration_budget`
always wins over the tier mapping. A loop without a declared tier has
**no budget** (no implicit cap). Crossing the budget **flags** the
ledger (`over_budget: true`); it never truncates in-flight work.
Bounded histories keep state small: loop provenance retains the last 5
entries, task audit history the last 50.

### Quota table (single source of defaults)

| Gate | Default / limit | Behaviour at the limit | Source |
|------|-----------------|------------------------|--------|
| Token | no cap; `tokens_used` is a passive ledger | recorded only; never blocks | `plugins/teamharness/mcp/project/flow.py` |
| Human touch | `request_attention` options ≤ 10 when provided (unique string ids); `ask_user` loop decision parks the loop in `waiting_user` | malformed requests rejected; open request must not be self-resolved | `plugins/teamharness/mcp/lifecycle/taskflow.py`, `plugins/teamharness/mcp/project/flow.py` |
| Retry — Matrix room send | 3 retries; backoff 1.0 s × 2^attempt + 0–0.5 s jitter; `retry_after_ms` preferred; 5xx/429/network only; single `tx_id` | exhaustion logs an error and fails (raises or returns the error) | `qwenpaw/adapters/matrix/agentteams_matrix/channel.py` |
| Retry — shared-storage sync | 3 attempts (backoffs 0.1 s, 0.25 s); metadata read 3 attempts | project sync returns `False`; callers must handle failure | `plugins/teamharness/mcp/artifact/sync.py` |
| Timeout — Matrix sync | 30 s default; configurable | sync request uses the configured timeout | `qwenpaw/adapters/matrix/agentteams_matrix/channel.py` |
| Timeout — typing indicator | 30 s server; 25 s renewal; 120 s max duration | indicator dropped | `qwenpaw/adapters/matrix/agentteams_matrix/channel.py` |
| Timeout — LLM first content / idle | 300 s each (`AGENTTEAMS_LLM_STREAM_TIMEOUT_S`) | that wait times out; no total-stream deadline is implied | `manager/scripts/init/start-qwenpaw-manager.sh` |
| Timeout — task attention deadline | optional; no default; caller sets `timeoutAt` | attention becomes overdue only when a deadline was provided | `plugins/teamharness/mcp/lifecycle/taskflow.py` |
| Budget — loop iterations | simple 3 / standard 5 / full 10; explicit `iteration_budget` wins; no tier = no budget | `over_budget` flagged, work not truncated | `plugins/teamharness/mcp/common/constants.py`, `plugins/teamharness/mcp/project/flow.py` |
| Budget — loop provenance | last 5 entries | oldest entries dropped | `plugins/teamharness/mcp/common/constants.py` |
| Budget — task audit history | last 50 entries | oldest entries dropped | `plugins/teamharness/mcp/common/constants.py` |

## Agent-Facing Content: Writing Convention

Files under `manager/agent/` are **read by the Agent at runtime**, not by human developers. All content in these paths must be written from the Agent's own perspective using second-person voice ("you"):

- **AGENTS.md, SOUL.md, HEARTBEAT.md** — address the Agent directly: "You are the Manager...", "Your responsibilities include..."
- **SKILL.md** — instruct the Agent as the reader: "Use this script to...", "You can call...", "Run `mcporter --config ~/mcporter-servers.json list` to see..."
- **TOOLS.md** — describe tools available to the Agent: "You have access to...", "Use `mc cp` to push..."
- **Script `log` output and comments** — write from the system's perspective, but keep the Agent as the implied operator. Avoid third-person references like "the Manager does X" — instead say "Step 4: Updating your mcporter-servers.json..."

**Do NOT** use third-person descriptions like "Manager can call..." or "This skill provides..." in agent-facing files. The Agent is the reader — talk to it directly.

This convention applies to all files that end up in the Agent's workspace or are loaded as skills/prompts at runtime:

- `manager/agent/**` (Manager Agent config, skills, tools)
- `manager/agent/worker-agent/**` (OpenClaw Worker Agent config, builtin skills)
- `manager/agent/copaw-worker-agent/**` (CoPaw Worker Agent config, builtin skills)
- `manager/agent/hermes-worker-agent/**` (Hermes Worker Agent config, builtin skills)
- `manager/agent/team-leader-agent/**` (Team Leader Agent config and skills)
- `manager/agent/worker-skills/**` (on-demand skill definitions pushed to Workers)

## Environment Variables

See [manager/scripts/init/start-manager-agent.sh](manager/scripts/init/start-manager-agent.sh) for the full list of `AGENTTEAMS_*` environment variables used by the Manager container.

## Verified Technical Details

Check current implementation and the [architecture guide](docs/design/architecture.md) when changing these integrations. Key implementation details:

- Tuwunel uses `CONDUWUIT_` env prefix (not `TUWUNEL_`)
- Higress Console uses Session Cookie auth (not Basic Auth)
- MCP Server created via `PUT` (not `POST`)
- Auth plugin takes ~40s to activate after first configuration
- OpenClaw Skills auto-load from `workspace/skills/<name>/SKILL.md`
