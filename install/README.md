> The installation scripts are maintained in the [website repository](https://github.com/agentteams-group/agentteams-group.github.io).
> Choosing between the local installer and Kubernetes Helm? Start with the [deployment entry index](../docs/usage/deployment/README.md). Use `https://agentteams.cloud/install.sh` or `https://agentteams.cloud/install.ps1`; no installer implementation is shipped in this repository.

# AgentTeams Installation

One-click installation script for AgentTeams Manager and Worker Agents.

## Requirements

- A running **OrbStack**, **Docker Desktop**, **Docker Engine**, or **Podman**. If no engine is ready, the installer opens the recommended installation guide and waits for you to install/start it before continuing. macOS recommends OrbStack; Windows recommends Docker Desktop.
- **PowerShell 7+** (Windows only)

## Quick Start

### macOS / Linux

```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

### Windows (PowerShell 7+)

```powershell
Set-ExecutionPolicy Bypass -Scope Process -Force; $wc=New-Object Net.WebClient; $wc.Encoding=[Text.Encoding]::UTF8; iex $wc.DownloadString('https://agentteams.cloud/install.ps1')
```

## Installation Modes

### Quick Start (Recommended)

The default command starts the local services and Dashboard without configuration questions. Once Dashboard is ready, the installer copies your generated password to the clipboard and opens the browser. The username is prefilled as `admin`; paste the password and sign in. If the desktop cannot be opened or the clipboard is unavailable, use the address and credentials printed in the terminal.

No model API key is required to install. The Manager conversation guides you to model management when configuration is missing. You can select Worker runtimes and models when creating Workers, and configure embedding when you need it. Worker images are pulled on demand.

To start with a model already configured, export `AGENTTEAMS_LLM_API_KEY` before running the command. Custom endpoints can also set `AGENTTEAMS_LLM_PROVIDER=openai-compat`, `AGENTTEAMS_OPENAI_BASE_URL` and `AGENTTEAMS_DEFAULT_MODEL`. These values are preserved. For unattended automation, set `AGENTTEAMS_NON_INTERACTIVE=1` to suppress browser, clipboard and environment-installation guidance.

### Manual

Customize each option:

Run `bash <(curl -fsSL https://agentteams.cloud/install.sh) --manual` or `& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) -Manual` to use the interactive configuration flow.
- LLM Provider (Alibaba Cloud Bailian or OpenAI-compatible)
- Admin credentials
- Port configuration
- Domain names
- GitHub PAT (optional)
- Data persistence options

## Usage

### Install Manager

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) manager
# or simply
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

**Windows:**
```powershell
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) manager
# or simply
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content))
```

With `--manual` / `-Manual`, interactive prompts ask for:
- LLM Provider and API Key
- Admin credentials
- Domain names (optional, defaults to `*-local.agentteams.io`)
- GitHub PAT (optional)

### Install Worker

Workers are created by the Manager Agent through conversation. The Manager provides the exact command to run:

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) worker \
  --name alice \
  --fs http://fs-local.agentteams.io:18080 \
  --fs-key <ACCESS_KEY> \
  --fs-secret <SECRET_KEY>
```

**Windows:**
```powershell
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) worker `
  -Name alice `
  -Fs http://fs-local.agentteams.io:18080 `
  -FsKey <ACCESS_KEY> `
  -FsSecret <SECRET_KEY>
```

### Reset Worker

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) worker --reset --name alice \
  --fs http://fs-local.agentteams.io:18080 \
  --fs-key <ACCESS_KEY> \
  --fs-secret <SECRET_KEY>
```

**Windows:**
```powershell
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) worker -Reset `
  -Name alice `
  -Fs http://fs-local.agentteams.io:18080 `
  -FsKey <ACCESS_KEY> `
  -FsSecret <SECRET_KEY>
```

### Uninstall

**macOS / Linux:**
```bash
bash <(curl -fsSL https://agentteams.cloud/install.sh) uninstall
```

**Windows:**
```powershell
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) uninstall
```

### Upgrade an existing local installation

Run the same installation command again. It detects the saved configuration and asks once whether to upgrade while keeping data. Press Enter to continue; enter `n` to cancel. Accounts, passwords, model settings, chat history, workspaces and data mounts are retained. Core services briefly restart; normal embedded-stack upgrades leave existing Worker containers in place.

Service images are prepared before replacing services or saving the new configuration. The original configuration is copied to `agentteams-manager.env.before-upgrade-<timestamp>`. This is a configuration backup; use the separate upgrade tool below when you need a database backup and rollback workflow.

Older installations without a Dashboard setting now enable it by default. An explicit `AGENTTEAMS_DASHBOARD=0` stays disabled. Standard Dashboard images at the previously shipped default versions (`v1.2.4`, `v1.3.1`, `v1.4.0`) advance to the recommended `v1.4.1`; custom images and other versions stay unchanged. Export `AGENTTEAMS_DASHBOARD_VERSION` or `AGENTTEAMS_DASHBOARD_IMAGE` when running the installer to explicitly pin a version, including an old default.

If the configuration file is missing, the installer attempts to recover the original mounts and credentials from the existing container. Incomplete recovery, conflicting data mounts or orphaned data stop installation without deleting data. Restore the original configuration and retry.

Destructive reinstallation is a separate command, `bash <(curl -fsSL https://agentteams.cloud/install.sh) reinstall` or `& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content)) reinstall`, and still requires typing the workspace path. It is never the default upgrade action.

### Controller upgrade with backup and rollback

`install/agentteams-upgrade.sh` upgrades the **controller as a separate step**,
with a cold kine backup, a health gate and a rollback path. It does not use the
big-bang in-place flow of `agentteams-install.sh`.

```bash
# 1. inspect (read-only, JSON)
./install/agentteams-upgrade.sh preflight --json

# 2. back up kine + env + image IDs (stop/start the controller)
./install/agentteams-upgrade.sh backup --yes

# 3. upgrade the controller only; the old container is kept for rollback
./install/agentteams-upgrade.sh controller --yes --controller-image <image>

# 4. inspect the last state
./install/agentteams-upgrade.sh status
```

`backup` copies kine only after the controller is confirmed stopped; a failed stop, a container that is still running, a failed cp, a failed restart, or a failed post-backup health gate all exit nonzero and write `status: failed` (with a `detail`), and the failure path still attempts to bring the controller back whenever it was stopped.

No remote mount is required: Docker volumes work out of the box. Bind and remote mounts are detected and preserved as-is; remote filesystems are reported as warnings, not failures.
The preflight also detects the storage backend (embedded MinIO vs external S3/RustFS) from the endpoint, bucket and `/data/minio` mount, and compares the **live** `AGENTTEAMS_FS_ENDPOINT` / `AGENTTEAMS_STORAGE_PROVIDER` / bucket reported by the controller, Manager and Workers. A split — for example, the controller on RustFS while a Manager or Worker still points at MinIO — fails closed with `storage split-brain`; `--allow-storage-split` is an explicit migration-window override, not a normal upgrade flag. Storage migration itself is a separate runbook; do not combine it with a controller upgrade.

> **Gateway note:** if the controller embeds the Higress gateway, a controller upgrade can leave `healthz` green while the data plane is down (Wasm plugin version mismatch). Verify `http://127.0.0.1:8080/v1/models` after the controller step; plugin files are container-layer and may need a backfill after each rebuild.
> If plugin files were added to the running container at runtime, a fresh container from the same image fails the default 8080 gate and the controller step rolls back (live-validated on a single-node aarch64 host: same image, no backfill → rollback; with `--higress-backfill-dir` → `8080/v1/models=401`, `state=done`). Pass `--higress-backfill-dir <dir>` on upgrade in that case.

### Legacy project / room / ACL migration (explicit mode)

Normal upgrades and the existing `preflight` / `plan` / `backup` / `controller` /
`status` commands never run legacy data migration. The separate, explicit
`install/agentteams-upgrade.sh migrate` command orchestrates the 1.2.8 ->
1.2.9+ project-room and ACL backfill inside a maintenance window:

```bash
# read-only preflight + project-room-migrate dry-run + project-acl-migrate dry-run
./install/agentteams-upgrade.sh migrate --report-dir /var/backups/at-migration-preview

# skip Matrix/rooms when the service container has no Matrix URL/token env
./install/agentteams-upgrade.sh migrate --skip-rooms

# after reviewing the reports, taking backups and freezing writers:
./install/agentteams-upgrade.sh migrate --apply --yes \
  --maintenance-ack --backup-ack --backup-path /var/backups/at-20261215 \
  --report-dir /var/backups/at-migration-preview
```

The command execs `project-room-migrate` / `project-acl-migrate` from the running
service image (default container `agentteams-service`) so the DSNs and Matrix
settings come from that container's environment; no env value is printed or
stored in the host reports. `--service-container`, `--controller-name`,
`--owner-map`, `--exclude-projects`, `--create-rooms`, `--accept-needs-owner`
and `--allow-cutover` are documented by `migrate --help`.

Preflight fails closed unless the service image contains the required migration
binaries, the service env has `AGENTTEAMS_SERVICE_WORK_DSN` /
`AGENTTEAMS_SERVICE_RES_DSN` (plus `AGENTTEAMS_MATRIX_URL` /
`AGENTTEAMS_MATRIX_ADMIN_TOKEN` unless `--skip-rooms`), the service and
controller point at each other via `AGENTTEAMS_SERVICE_CONTROLLER_URL` /
`AGENTTEAMS_SERVICE_URL`, and `AGENTTEAMS_TASKFORGE_ROUTES_CUTOVER` is off on
both. `--allow-cutover` is only for a documented emergency. Apply additionally
requires `--apply --yes --maintenance-ack --backup-ack --backup-path DIR`;
`--create-rooms` is never implied.

Apply order is room dry-run -> room apply -> ACL dry-run -> ACL apply. ACL apply
requires `needs_team=0`; `needs_owner` must be resolved with `--owner-map` or
explicitly accepted with `--accept-needs-owner`. Reports (`preflight.json`,
`room-dryrun.json`, `room-apply.json`, `acl-dryrun.json`, `acl-apply.json`) and
`state.json` (phase status, report SHA-256, run/attempt ids, summary counts) are
written to the host `--report-dir` (default
`$HOME/agentteams-migration-runs/<UTC>-<pid>`). Reruns with the same inputs are
add-only/idempotent and update the state; changed inputs or a dry-run after an
apply in the same directory are refused. `--json` prints the final state JSON.

Limitations: the command does **not** create S3, Controller, Matrix or Service-DB
backups and does **not** run `legacy-corpus-merge` (that import remains a
manual runbook step; it has no dry-run). Because it uses `docker exec` against
the running service, the service process is not stopped — the operator must
freeze Manager/Workers/legacy writers and acknowledge the maintenance window.
For a fully quiesced offline run, follow the manual runbook. There is no
automatic rollback; ACL/room writes are add-only. The upstream room report
records created-room counts, not the new Matrix room ids.

### Boundary preservation

A controller rebuilt from the image would silently lose any security or
resource boundary applied to the running container (`--user`, read-only
rootfs, memory caps, dropped capabilities, ...). The `controller` step
therefore carries the current container's boundary over into the new one:

- **Preserved and re-applied:** `user`, `workdir`, read-only rootfs,
  `memory`, `memory-swap`, `cpus`, `cpu-shares`, `cpuset-cpus`, `pids-limit`,
  `init`, `privileged`, `group-add`, `security-opt`, `cap-add`, `cap-drop`,
  `tmpfs`, `ulimit`, `devices`, **`shm-size`**, `domainname`, `stop-signal`,
  `stop-timeout`, `oom-kill-disable`, `cgroupns`. The shared-memory size is
  always passed explicitly (`--shm-size <old value>`): daemons differ in
  their default (64 MiB vs several GiB), so relying on the default silently
  changes the runtime configuration.
- **Not representable in `docker create`** and **refused while non-default:**
  `ipc-mode`, `pid-mode`, `uts-mode`, `userns-mode`, `cgroup-parent`,
  `sysctls`, `extra-hosts`, `dns*`, non-default log driver, `oom-score-adj`,
  `runtime`, `blkio-weight`, `memory-reservation`, `cpu-quota`,
  `cpu-period`, an explicitly set `mac-address` (it would collide with the
  retained old container) and a custom `hostname` (the default is the
  container id and cannot be compared across a rebuild). Preflight reports them (and fails the gate) before anything
  is stopped; the controller step refuses to rename the container while any
  of them is set.
- After the new container is created, the preserved fields are compared
  key by key (`boundary verify`); a mismatch discards the new container and
  restores the old one before it is ever stopped. Empty/default values are
  treated as "not set".
- `--prepare-only` runs exactly that cycle — create, verify, discard the new
  container, restore the old one — and exits 0 with `boundary preserved: ...`
  without starting anything. Use it as a pre-check before a real upgrade.

- `OomKillDisable` is a `*bool`: an unset value renders `<nil>` on an ordinary
  `docker run` container, while `docker create` stores `false`. The verifier
  normalizes unset/false to the same default but keeps explicit `true`
  distinct; the real-engine regression is
  `bash install/tests/test-upgrade-boundary-real.sh` (skips without a
  daemon/cached image, or when the daemon rejects `--oom-kill-disable`).- `--controller-name <name>` targets a controller container with a
  non-default name; the preserved-boundary logic applies identically.

This is the same failure mode class as the gateway note above: the health
gate would pass while the security posture silently regressed. `--dry-run`
shows the exact `docker create` line including every preserved flag.

Add `--dry-run` to any mutating command to print the exact steps first. P1
covers `preflight`/`backup`/`controller`/`status`; workers (canary), manager,
dashboard and memory are follow-ups. See the upgrade design issue for the full design.

## Non-Interactive Mode (Automation)

Set environment variables to skip prompts:

**macOS / Linux:**
```bash
export AGENTTEAMS_NON_INTERACTIVE=1
export AGENTTEAMS_LLM_API_KEY="your-api-key"
bash <(curl -fsSL https://agentteams.cloud/install.sh)
```

**Windows:**
```powershell
$env:AGENTTEAMS_NON_INTERACTIVE = "1"
$env:AGENTTEAMS_LLM_API_KEY = "your-api-key"
& ([scriptblock]::Create((iwr -UseBasicParsing https://agentteams.cloud/install.ps1).Content))
```

## Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `AGENTTEAMS_INSTALL_NAMESPACE` | Prefix for controller/network/data names (disposable e2e) | `agentteams` |
| `AGENTTEAMS_NON_INTERACTIVE` | Skip all prompts | `0` |
| `AGENTTEAMS_LLM_PROVIDER` | LLM provider (`qwen` or `openai-compat`) | `qwen` |
| `AGENTTEAMS_DEFAULT_MODEL` | Default model ID | `qwen3.5-plus` |
| `AGENTTEAMS_LLM_API_KEY` | LLM API key | *(required)* |
| `AGENTTEAMS_ADMIN_USER` | Admin username | `admin` |
| `AGENTTEAMS_ADMIN_PASSWORD` | Admin password | *(auto-generated)* |
| `AGENTTEAMS_PORT_GATEWAY` | Gateway port | `18080` |
| `AGENTTEAMS_PORT_CONSOLE` | Higress console port | `18001` |
| `AGENTTEAMS_MATRIX_DOMAIN` | Matrix domain | `matrix-local.agentteams.io:18080` |
| `AGENTTEAMS_DATA_DIR` | Data directory | Docker volume |
| `AGENTTEAMS_WORKSPACE_DIR` | Manager workspace | `~/agentteams-manager` |
| `AGENTTEAMS_VERSION` | Image tag | `latest` |
| `AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_VERSION` | DeepSeek Harness image tag override; defaults to the unified Harness release | `v1.2.7` |
| `AGENTTEAMS_CODEX_WORKER_VERSION` | Codex Harness image tag override; defaults to the unified Harness release | `v1.2.7` |
| `AGENTTEAMS_REGISTRY` | Image registry | *(auto-detected by timezone)* |
| `AGENTTEAMS_HIGRESS_WASM_PLUGIN_REGISTRY` | Higress WASM plugin registry (independent of AgentTeams images; saved for upgrades) | `higress-registry.cn-hangzhou.cr.aliyuncs.com` |
| `AGENTTEAMS_SEEKDB_IMAGE` | Embedded seekdb image | `oceanbase/seekdb:latest` |
| `AGENTTEAMS_SEEKDB_DATA_VOLUME` | seekdb data volume | `agentteams-seekdb-data` |
| `AGENTTEAMS_SERVICE_ENABLED` | Run the embedded data-plane service | `1` |
| `AGENTTEAMS_INSTALL_SERVICE_IMAGE` | agentteams-service image | registry service image at `AGENTTEAMS_VERSION` |
| `AGENTTEAMS_KEEP_SEEKDB_DATA` | Keep seekdb data on uninstall | `0` (removed) |

## Embedded Database (seekdb)

Embedded mode **requires seekdb**; MySQL is CI-only and is not installed by
AgentTeams.

The installer starts a container named `agentteams-seekdb` on
`agentteams-net`, persists data in `agentteams-seekdb-data`, waits for
SQL readiness, and creates the `res`, `ops`, `work` and `mem` schemas.
Changing `AGENTTEAMS_SEEKDB_IMAGE` recreates the container against the same
volume. `uninstall` stops/removes the container and its volume; set
`AGENTTEAMS_KEEP_SEEKDB_DATA=1` to keep the data.

The installer then starts `agentteams-service` on `agentteams-net` with
res/ops DSNs, the controller internal URL and a generated
`AGENTTEAMS_INTERNAL_TOKEN`; `/healthz` must pass before installation
continues. Set `AGENTTEAMS_SERVICE_ENABLED=0` only for diagnostics.

Kubernetes mode uses OceanBase instead; the Helm chart must configure an
OceanBase instance and the same schemas. OceanBase installation is a separate
deployment step and is not provided by this embedded installer.

### Disposable install e2e

For isolated verification, set a unique namespace and non-default ports:

~~~bash
AGENTTEAMS_E2E_RUN=1 tests/e2e/install-disposable.sh
~~~

The script namespaces the controller, network and data volume, and snapshots
the default `agentteams-*` resources before/after. Default installs are
unchanged.

## Platform Notes

### Windows

- Requires **PowerShell 7+** (PowerShell Core)
- Docker Desktop must be running with WSL 2 backend
- The script uses named pipe (`//var/run/docker.sock`) for Docker socket mount

### macOS

- Docker Desktop must be running
- Supports both Intel (amd64) and Apple Silicon (arm64)

### Linux

- Docker Engine or Docker Desktop required
- Supports both amd64 and arm64 architectures

## Post-Installation

After successful installation:

1. Open the Element Web URL in your browser
2. Login with your admin credentials
3. Start chatting with the Manager agent

### Mobile Access

You can also access AgentTeams from mobile devices using FluffyChat or Element Mobile:

1. Download FluffyChat or Element on your phone
2. Set homeserver to: `http://<your-lan-ip>:18080`
3. Login with your admin credentials
