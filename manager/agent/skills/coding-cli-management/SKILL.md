---
name: coding-cli-management
description: "Execute AI coding CLI tools (Claude Code / Gemini CLI / qodercli / Qwen Code / OpenCode / stepcode) on behalf of Workers. Use when a Worker sends a coding-request: message, asking the delegating agent (Manager, team Leader, or an authorized Worker) to run coding operations in their workspace."
---

# Coding CLI Management

> Language/i18n: skill instructions and templates are **English** (agent-facing).
> Deployments may localize outbound messages at the channel layer; do not
> hardcode localized copy in this skill.

This skill enables the delegating agent (Manager, team Leader, or an authorized Worker) to execute AI coding CLI tools (claude/gemini/qodercli/qwen/opencode/stepcode) on behalf of Workers. Workers generate precise prompts; the delegating agent runs the CLI in the Worker's workspace and returns the result.

Operational guidance distilled from field operation, in two parts, both detailed in [`references/delegation-guidance.md`](references/delegation-guidance.md) — Part A (first increment, currently supported): task-spec discipline, auth and execution boundary, preflight checks (including runner placement), and a pitfalls list; Part B (later capabilities, not yet implemented, evaluated separately): supervision and steering (including the delivery and wake contract), approval expectations, and a pitfalls list.

## Config File

Path: `~/coding-cli-config.json` — this is the **delegating agent's own** config file (the agent running this skill), not a shared one.

```json
{
  "enabled": true,
  "cli": "claude",
  "confirmed_at": "2026-02-23T10:00:00Z"
}
```

| `enabled` | `cli` | Meaning |
|-----------|-------|---------|
| `false`   | any   | Admin declined; use normal task flow |
| `true`    | `"claude"` / `"gemini"` / `"qodercli"` / `"qwen"` / `"opencode"` / `"stepcode"` | Active — use this CLI (`stepcode` additionally requires the exported `AGENTTEAMS_STEP_*` contract variables; see Runner notes) |

Optional budget / execution-boundary fields (consumed by `run-coding-cli.sh` for `qwen` only — the other runners have no equivalent and ignore them):

| Field | Type / default | Meaning |
|-------|----------------|---------|
| `max_session_turns` | integer, default absent / `0` (flag not passed) | Caps the qwen run at N model turns (`--max-session-turns <N>`); a run that reaches the cap terminates at the budget |
| `sandbox` | boolean, default `false` | Adds `--sandbox` (Docker-backed) to the qwen run. Requires docker at the execution site — leave off where docker is unavailable (as in many agent containers) |
| `approval_mode` | string, default `yolo` | Approval tier for the qwen run: `yolo` → `--yolo` (the default, byte-identical to the pre-boundary wrapper); `plan` / `default` / `auto-edit` / `auto` → `--approval-mode <tier>`. In a non-interactive one-shot run only `yolo` and `plan` actually work — the ask tiers stall (see Execution boundary below). An invalid value fails the run with the valid values listed; there is no silent fallback |
| `max_wall_time` | string, default absent (flag not passed) | Native qwen wall budget → `--max-wall-time <val>` (qwen value formats: `90` / `30s` / `5m` / `1h` / `1.5h`); qwen aborts an over-budget run with exit code 55. The wrapper's `--timeout` remains the hard backstop for all runners |

Config example (tight one-shot boundary — read-only plan + 30-minute native wall budget):

```json
{
  "enabled": true,
  "cli": "qwen",
  "approval_mode": "plan",
  "max_wall_time": "30m"
}
```

The config path can be overridden with the `CODING_CLI_CONFIG` environment variable (the verify script uses this for its turn-budget case).

**Per-run governance flags (qwen).** `run-coding-cli.sh` accepts optional per-run control flags for the qwen runner (other runners warn and ignore them — they have no equivalent surface):

| Flag | Maps to | Effect |
|---|---|---|
| `--model <name>` | `-m` | per-run model override — the task-level tier of two-tier model control (platform default from the runner's settings, per-task switch here) |
| `--allowed-tools <csv>` | `--allowed-tools` | tool allowlist — a **code-level** permission boundary, independent of prompt discipline |
| `--allowed-mcp <csv>` | `--allowed-mcp-server-names` | MCP server allowlist — scenario isolation (e.g. only this task's toolchain MCP) |
| `--safe-mode` | `--safe-mode` | disable all customizations (hooks, extensions, skills, MCP, QWEN.md) — clean-environment runs |
| `--bare` | `--bare` | minimal mode |
| `--approval-mode <tier>` | `--yolo` / `--approval-mode <tier>` | execution-boundary tier for the qwen run (`plan` / `default` / `auto-edit` / `auto` / `yolo`). Precedence: per-run flag > config `approval_mode` > `yolo` default. An invalid tier fails the run with the valid values listed (no fallback) |
| `--max-wall-time <val>` | `--max-wall-time <val>` | native qwen wall budget (value formats `90` / `30s` / `5m` / `1h` / `1.5h`); an over-budget run aborts with exit code 55. Precedence: per-run flag > config `max_wall_time` > unset (flag not passed) |

Use the runner's own init frame (`-o json` prints a `tools` array and `permission_mode`) to size an allowlist from the actual capability list rather than from memory. The five governance flags were field-verified on qwen 0.25.0 (safe-mode banner, emptied MCP list, per-run model override observed in one run). `--approval-mode` / `--max-wall-time` were field-verified on qwen 0.25.1 (one-shot plan-tier read boundary, and the native exit-55 wall-budget path observed end to end through this wrapper), and the wrapper's arg assembly for all seven is covered by `manager/tests/test-run-coding-cli-exec-boundary.sh`.

**Updates.** Re-run the npm install command to upgrade in place, or use the runner's built-in `qwen update` self-update command (see `qwen update --help` for its channel behavior). Either way, re-run `verify-coding-cli.sh` afterwards (upgrade discipline above).

**Runner notes (Qwen Code / OpenCode).** Headless invocations used by `run-coding-cli.sh`: `qwen --yolo "<prompt>"` and `opencode run --auto --dir <workspace> "<prompt>"`. Config surfaces: `~/.qwen` (`settings.json` `security.auth`, or provider env) and `~/.config/opencode` plus `~/.local/share/opencode/auth.json` (credentials stored by `opencode auth login`) or provider env. Both runners were verified with a headless round trip before inclusion. Qwen Code has **no fixed pin**: deployments choose their own npm channel tag (Section below, stable by default); `0.25.1` is the most recent field-verified reference (2026-10-11, Pi arm64/node 24 LTS end-to-end), `0.25.0` the previous one. Re-run `verify-coding-cli.sh` whenever the version actually used changes. **Drift boundary note (settled 2026-10-30):** the 2026-10-19 premise that `0.25.1` and earlier kept the native `--json-file` file semantics is settled by real-CLI measurement (headless one-shot, `qwen -m qwen3.6-27b-fp8 --json-file <abs path> "Reply OK"`, isolated HOME with a working `~/.qwen/settings.json`): **no published qwen writes the native `--json-file` file** — `0.24.7`, `0.25.0`, `0.25.1` and `0.25.2` all exit 0 and produce no file (`--yolo` and `-o json` change nothing), matching the already-known `0.25.3` and `0.26.3`; `0.25.1`/`0.25.2` `--help` already describe `--json-file` as dual output (TUI renders on stdout, JSON events to the file) that never lands headless. The wrapper's capture branch (the `-o json` stdout event array) is therefore the **default for every version**, and the native pass-through is reachable **only** through an explicit `CODING_CLI_JSON_BOUNDARY` override pinning an older CLI — an escape hatch with no supported version, whose post-run assertion fails loudly (`JSON-FILE-DRIFT`) when the file does not land. The legacy cassette baseline is recorded as `unsupported` with this evidence (`tests/cassettes/qwen-json-file-legacy.meta.json`); the modern baseline replays PASS on `0.26.3` against this head. **Version behavior note (0.25.1, field-verified by request capture):** the built-in default model changed to `qwen3.7-max`; a settings file carrying only `security.auth` (plus even an explicit `model.name`) still produced requests for `qwen3.7-max`. On a custom OpenAI-compatible gateway that does not serve that model this surfaces as `API Error: 403 (no body)`. Managed deployments: pass `-m <model>` per run (or the `--model` flag of `run-coding-cli.sh`) rather than relying on a settings-level default. **Platform note (16K-page arm64, e.g. Raspberry Pi 5, kernel `PAGESIZE=16384`):** the vendored ripgrep arm64 binary crashes on startup (`jemalloc: Unsupported system page size`, core dump); `qwen` logs it and falls back to the built-in grep, so runs complete — expect the stderr noise and core files, and do not treat them as run failures. Upstream issue pending.

- --json-file <path> — optional structured output; the wrapper's contract: when the run ends, a parseable JSON audit file exists at <path>. The mechanism: **the wrapper itself captures the `-o json` stdout event array into <path> (stderr is diverted to the run log to keep the file pure JSON) — the default for every version** (measured 2026-10-30 with the real CLI: no published qwen, `0.24.7`-`0.26.3`, writes the native `--json-file` file in headless one-shot mode, so there is no version the pass-through serves); a post-run assertion proves the capture is non-empty and parseable before it is moved onto <path> (an empty or unparseable capture fails the run loudly, `JSON-FILE-DRIFT` / `JSON-CAPTURE-FAILED`, instead of recording ok). The native pass-through exists **only** behind an explicit `CODING_CLI_JSON_BOUNDARY` override (detected qwen version vs the override, `sort -V`; detection failure with the override set also lands there) pinning an older CLI — an escape hatch with no supported version, whose post-run assertion fails loudly when the file does not land. A pre-existing non-regular target (FIFO/device) is refused before the run on both branches (regular file paths only). Default off, raw stream still tees to the run log (the audit source of truth when the flag is absent); with the flag, the run log also carries the captured JSON array plus one structured branch-record line per json run.

**Runner notes (StepFun Step Code — logical runner name `stepcode`).** The product is StepFun **Step Code** (`stepfun-ai/Step-Code`); the installed binary is `step`, not `stepcode`. Detection and execution resolve the binary as `step` on PATH, then `$STEP_INSTALL_DIR/step`. `STEP_INSTALL_DIR` is the directory that **directly contains** `step` (the official installer default is `~/.stepcode/bin`, and `--install-dir <dir>` writes `<dir>/step`), not a parent of `bin/`. **The install dir, the config dir and the agent dir are three different things.** `STEP_CODING_AGENT_DIR` is only the agent-data directory (default `~/.stepcode/agent`); its **parent** is the config root that holds `auth.json`, `config.toml` and `models.json` (alternative config base: `STEPCODE_CONFIG_DIR`, default `~/.stepcode`; an absolute value is joined under `$HOME` like the official `path.join`). Headless invocation is built by the wrapper: `step -p <extra...> <approval...>` with the prompt on **stdin**. The approval group is last so no later flag can override it; there is no positional prompt and no `--`, because `--` terminates option parsing and a positional starting with `@` or `-` is re-parsed as an at-file/option. Stdin keeps every prompt byte literal. An empty or whitespace-only prompt is refused before the CLI starts: `step -p` exits 0 on empty stdin without running a model turn, so accepting it would record a no-op as ok.

**Official config/auth contract.** Auth is `STEP_API_KEY` or a parsed credential in `<config-root>/auth.json` (0600), overridable with `STEPCODE_AUTH_PATH`. The file must be valid JSON with a non-blank `step.access` / `step.key` / legacy top-level `apiKey`; `{}`, invalid text, other-provider-only files and the `<your_api_key>` placeholder are logout/empty states and do **not** count as configured. `STEPCODE_API_KEY` is not read by `step`. Official configuration surfaces are `<config-root>/config.toml` (global, TOML), `<project>/.stepcode/config.toml` (project, TOML, requires project trust), and `<config-root>/models.json` (JSON); `STEPCODE_CONFIG_PATH` is Step's own external **JSON model config** and is neither read nor written by this wrapper. This wrapper reads none of these files except `auth.json` for detection — it only passes argv and relies on `step` for config resolution.

**Unattended policy (fail-closed).** The wrapper only accepts the three approval flags (`--approval-mode`, `--non-interactive-approval`, `--non-interactive-denial`) with valid values, and computes the final **last-wins** policy the way `args.ts` does. An explicit `--approval-mode auto` **or** an explicit `--non-interactive-approval allow` yields the official auto/allow tier (allow-only is a valid official authorization; an explicit `auto` is this wrapper's recommended policy, not an official requirement). `--approval-mode confirm` or `--non-interactive-approval deny` as the last effective value is refused. Empty `[]` is refused as a **wrapper policy**: it is Step's `defaulted` policy, which headless Step downgrades to confirm/deny. `AGENTTEAMS_STEP_EXTRA_ARGS` is an **allowlist** (`--model`, `--provider`, `--thinking`, each followed by a separate value; the `=` form is refused because official `parseArgs` only takes these three with a separate value); `--`, approval flags, prompt flags, short-circuit flags (`--version`/`--help`/`--list-models`), transport/cwd/extension/skill flags, positionals and `--yolo` are all refused, because a run that never executes a model turn can still exit 0. Recommended argv: `["--approval-mode","auto","--non-interactive-approval","allow"]`; optionally add `["--non-interactive-denial","continue"]` so a blocked tool becomes a failed tool result instead of terminating the run. **Ceiling:** Approve for Me is the highest headless tier; dangerous commands still require confirmation and are blocked without a UI, and Full Access cannot be obtained from configuration alone. stepcode therefore cannot promise that every command auto-executes.

| Variable | Required | Meaning |
|---|---|---|
| `AGENTTEAMS_STEP_PROMPT_FLAG` | yes | Exactly `-p` or `--print`; any other value (including `--yolo`) is refused |
| `AGENTTEAMS_STEP_APPROVAL_ARGS` | yes | JSON array of strings; only the three approval flags are allowed. Final last-wins policy must be auto/allow (`--approval-mode auto` and/or `--non-interactive-approval allow`). `[]`, `confirm`, `deny`, `--` and unrelated tokens are refused |
| `AGENTTEAMS_STEP_EXTRA_ARGS` | no | JSON array of strings (default `[]`), placed after `-p` and before the approval group. **Allowlist:** only `--model`, `--provider` and `--thinking` (each followed by a separate value) are forwarded; every other flag, positional or `--` is refused |
| `AGENTTEAMS_STEP_KILL_AFTER` | no | Positive integer seconds (default `10`, no leading zero) for `timeout --kill-after` |

**Migration from v4:** the wrapper previously used a `STEPCODE_*` prefix. v5 reads only `AGENTTEAMS_STEP_*`; the old names are ignored (deliberately, so the wrapper never collides with Step's own `STEPCODE_CONFIG_PATH`). Rename any exported variables, and replace `--yolo` with `--approval-mode auto` and/or `--non-interactive-approval allow`.

JSON contract for the two arrays: UTF-8, top-level array of strings; spaces, tabs, quotes and non-ASCII are preserved per element; backslash escapes are JSON escapes (`\"`, `\\`, `\n`, `\uXXXX`). There is no shell evaluation and no IFS splitting — one array element is exactly one argv token, so `["--model", "name with spaces"]` works as written; an element containing a NUL (`\u0000`) is refused, because the decoder would split it into two tokens. The wrapper logs a **redacted** argv line because `coding-cli-logs/` is mirrored to shared storage. Masked forms: `--flag VALUE` / `-k VALUE` (the value), `--flag=VALUE` / `-k=VALUE` (the value), any `NAME=VALUE` (the value), and glued `--api-keyVALUE` / `-kVALUE`. The whole glued remainder is masked even when it itself starts with a sensitive word (`--api-keySECRET` → `--api-key***`, `-KSECRET` → `-K***`), and name matching is case-insensitive. The sensitive-name pattern is key/token/secret/pass/auth/credential (password/passphrase/passwd included), header/cookie (a header value can be `Authorization: Bearer <token>`), plus the short `-k`/`-K`/`-h`/`-H`, `pat` and `bearer`; the match is deliberately broad (an over-masked value is harmless). Coverage boundary: only the logged argv is filtered — a credential passed as the value of an unrelated non-sensitive flag, or text the CLI itself prints, is not covered. A sensitive flag followed by another flag keeps masking until a non-flag token, so a malformed value cannot trail into the log. The argv line is logged as `stepcode argv: ... < <prompt-file>`, and control characters in the line are escaped so argv cannot inject a line. CLI stdout/stderr is not filtered. A SIGKILL keeps its real exit code `137`. The classification clock starts before `timeout` and stops the moment the CLI (or `timeout`) exits, not when the log pipe reaches EOF: a background child that inherited stdout can keep the logging `tee` alive after the CLI died, and it no longer inflates the measurement. It is recorded as `timeout` with reason `timeout-sigkill` only when that elapsed time reaches the `--kill-after` window (`timeout_secs + kill_after`, 1s tolerance); an external/OOM/self SIGKILL is recorded as `failed` with reason `sigkill`. Detection requires the `step` binary (PATH or `$STEP_INSTALL_DIR/step`, default `~/.stepcode/bin/step`) **and** either a `STEP_API_KEY` with at least one non-whitespace character or a parsed credential in `auth.json` at the config root (or `STEPCODE_AUTH_PATH`). A non-empty `~/.stepcode` directory alone is not evidence (the installer always creates `bin/` and `logs/`), auth inside the agent dir is not read, and the `<your_api_key>` placeholder is not a credential. `verify-coding-cli.sh` runs the contract matrix with a stub (fail-closed gates, approval policy incl. last-wins and `--` injection, parsed-auth detection, redaction including glued/header values, extra-arg allowlist, empty-prompt rejection, stdin prompt order with a `-`/`@` prompt, 137 attribution with and without an orphan, and `$STEP_INSTALL_DIR/step` fallback with the non-official parent layout refused) and, when both required variables are exported and the binary is present, the standard cases. Governance flags (`--model`, `--allowed-tools`, …) remain qwen-only and are ignored with a note for stepcode — pass stepcode-specific argv through `AGENTTEAMS_STEP_EXTRA_ARGS`. Pin/report the tested `step --version` and run a headless smoke before relying on this runner; permission tiers are documented from v0.1.4 and the argv above is confirmed against the current CLI reference, but this repo does not pin a version.

**Version channels and upgrades (Qwen Code).** qwen-code iterates fast (several hundred npm versions published) and ships three channels as dist-tags: `latest` (stable), `nightly` (dated + commit, published daily), and `preview`. Install or upgrade with npm (Node.js **24 LTS** — floor 22.20+ / 24.5+, OpenSSL 3.5 generation; see the Node-generation note in the install matrix), choosing the channel per the user's preference — stable by default, nightly only when the user explicitly wants newer behavior:

```bash
npm install -g @qwen-code/qwen-code@latest    # stable
npm install -g @qwen-code/qwen-code@nightly   # nightly
```

Re-running the same command upgrades in place; `qwen --version` confirms the result. **Upgrade discipline: after any version change — including a channel switch — re-run `scripts/verify-coding-cli.sh`; a channel switch is a pin promotion and needs the same verification.** The official standalone installer and Homebrew are fine for interactive use; the verify discipline above is defined for the npm channel.

**Install matrix and network environment.** Three official installers; pick by what the execution site has (a Node.js generation requirement applies to the npm channel, below):

| Installer | Requires | Version selection |
|---|---|---|
| npm: `npm install -g @qwen-code/qwen-code@<tag>` | Node.js **24 LTS** (floor 22.20+ / 24.5+, OpenSSL 3.5 generation — see note) | channel tag (`latest` / `nightly` / `preview`) — the route this skill's verify discipline is defined for |
| official standalone script: `curl -fsSL https://qwen-code-assets.oss-cn-hangzhou.aliyuncs.com/installation/install-qwen-standalone.sh \| bash` (Windows: `irm …install-qwen-standalone.ps1 \| iex`) | bash, no Node | the build the script ships; re-run to refresh |
| Homebrew: `brew install qwen-code` | brew | brew's current release |

npm and the release assets cover Linux x64/arm64, macOS x64/arm64, and Windows. Restart the terminal after a standalone install so the PATH entry takes effect.

**Node generation matters on restrictive links.** The npm package runs on Node.js; early Node 22.x (22.0–22.19) bundles OpenSSL 3.0, whose TLS client fingerprint is reset by some middle boxes, while Node 22.20+, 24.5+ and 26 bundle OpenSSL 3.5 and pass. **Use Node 24 LTS as the target** — Node 25 is EOL (2026-06), do not provision it; the 22-series needs 22.20+, the 24-series 24.5+. Field-verified 2026-10 (the cctechstudio WAN line RSTs the 3.0 generation but not 3.5). The filter matches the full ClientHello fingerprint (stack + ALPN + extensions), not the OpenSSL version alone: in the same environment an h2-enabled curl was reset while a Node runtime — and even a plain `openssl s_client` — connected. If in doubt, verify with the runtime that will actually make the connection, and check the Node/OpenSSL generation first (`node -p "process.versions.openssl"`).

**Model configuration.** `qwen` authenticates from `~/.qwen/settings.json` — `security.auth` with `selectedType` (`openai` / `openai-responses` / `anthropic` / `qwen-oauth` / `gemini` / `vertex-ai`) plus `apiKey` and, for OpenAI-compatible endpoints, `baseUrl` — the form headless delegation uses on self-hosted or gateway-backed deployments (or the `OPENAI_API_KEY` environment variable). The interactive `qwen auth` flow was removed in 0.25.0, so file/env configuration is the only path; `--auth-type <type>` selects the scheme per run. Any OpenAI-compatible endpoint is a valid `baseUrl` — including a **transparent local proxy**, which is the standard lever for keeping the model plane working behind a restrictive link. Per-run overrides: `-m <model>` to pick a model and `-o text|json|stream-json` for machine-readable output. Note (measured 2026-10-30): no published qwen (`0.24.7`-`0.26.3`, headless one-shot) writes the native `--json-file` file, so the wrapper no longer passes it through at all by default (it captures the `-o json` stdout instead; the pass-through exists only behind an explicit `CODING_CLI_JSON_BOUNDARY` override — see the `--json-file` flag row above).

**Restricted-network note.** If installing or reaching the model endpoint fails with connection resets while plain `curl` from the same machine succeeds, suspect middle-box filtering by TLS-stack fingerprint rather than a plain outage; running a current Node (OpenSSL 3.5 generation) or routing the model plane through the local proxy above is the working fix. (Field-verified 2026-10; see #1340 notes 4/5 for the full deployment matrix.)

**OpenCode is a Bun binary, not Node.** Its TLS client is Bun's (a BoringSSL-lineage stack), not Node's OpenSSL, so on the restrictive lines above OpenCode's *own* connection can be reset by the middle box even where a Node/OpenSSL-3.5 runner (Qwen Code) on the same machine passes. Field-verified 2026-10-10 on the cctechstudio WAN line: `qwen` (Node 24) reached the endpoint and completed a task while `opencode 1.18.35` was RST ("socket connection closed unexpectedly") on the identical link, at the same moment — the only variable being the client's TLS stack. For OpenCode the "use a current Node" advice does not apply (it is not Node, and its TLS stack is not user-selectable); the working lever is the **transparent local relay/proxy** in front of the model endpoint — point OpenCode's `baseURL` (or `OPENAI_BASE_URL`) at the same-machine proxy that holds a working TLS stack. Re-verified 2026-10-11 with `opencode 1.19.0` inside an arm64 worker container (node 24 LTS): Bun binary RSTs the WAN link, same-container loopback relay (node 24) → gateway → full coding task green. **Config location (1.19.0, field-verified):** provider config is loaded from the **project-level** `<workspace>/.config/opencode/opencode.json` (or `.jsonc`); a global `~/.config/opencode/opencode.json` is not picked up by `opencode run --dir <workspace>` (log shows only the project paths loaded) — an unrecognized provider then fails as `ProviderModelNotFoundError`. For headless delegation, keep the provider config project-level next to the workspace.

**Unattended semantics — read before enabling.**
- `qwen --yolo` automatically approves **all** tool calls — file edits and shell commands included, with no further prompts.
- `opencode run --auto` auto-approves permissions, but **explicit deny rules are still enforced**.
- `qodercli --yolo` bypasses prompts **only in a trusted directory**: in an untrusted workspace it silently falls back to `default` mode, where every would-ask operation is **auto-denied in headless** — the run degrades to read-only with no error. Org policy `security.disableYoloMode` disables `--yolo` entirely.
- `stepcode` is fail-closed: the wrapper refuses to start (blocked, exit 125) unless `AGENTTEAMS_STEP_APPROVAL_ARGS` yields an effective auto/allow policy. `--approval-mode auto` **or** `--non-interactive-approval allow` is sufficient (allow-only is valid official authorization; explicit `auto` is the wrapper's recommended policy). `[]`, an effective `confirm`/`deny`, `--`, approval flags in extra argv, and `--yolo` are refused. Without an explicit policy, `step` uses its `defaulted` policy, which headless Step downgrades to `confirm`+`deny` and blocks every would-ask tool. Approve for Me is the ceiling; dangerous commands still require confirmation and stay blocked headless.
- **Neither changing the working directory nor adding a timeout establishes a permission boundary.** The workspace and the timeout shape scope and duration only; the runner keeps every capability of the delegating agent's process.

---

## Execution boundary

The CLI process runs **as the delegating agent** (Manager, team Leader, or an authorized Worker). It therefore inherits that agent's filesystem visibility and its environment — including any credentials present as environment variables — and nothing in this skill changes that.

When deciding whether to enable CLI delegation, assess at least:

- **Workspace access scope** — the run is pinned to the task workspace, but a runner in auto-approve mode can reach anything the delegating agent's account can.
- **Other teams' files** — anything on the shared filesystem the delegating agent can read or write (e.g. other tasks' directories).
- **Delegating agent's credentials** — API keys and tokens in the agent's environment are visible to the CLI process.
- **Mounted container sockets** — a mounted `docker.sock` (or equivalent) gives the CLI effective host-control capability.
- **Admin-plane capability** — any orchestration/admin CLI or API the delegating agent can use is equally available to the runner.

Mitigations, in three tiers:

1. **Approval tiers (native).** Qwen Code: `--approval-mode` levels (plan / default / auto-edit / auto / yolo); lower tiers keep prompts on destructive shell and outbound calls. Configurable from this wrapper: `run-coding-cli.sh --approval-mode <tier>` per run, or `approval_mode` in the config (per-run wins; default `yolo`, so an unchanged caller gets a byte-identical qwen argv). **One-shot usability boundary:** a non-interactive run has no approver, so only two tiers are usable there — `yolo` (approve everything, the default) and `plan` (the genuinely usable read-only tier: the run produces a plan and does not execute; field-verified on qwen 0.25.1 — and note the read scope stays pinned to the run's workspace: non-interactive reads of files outside `--workspace` are declined by the permission policy rather than prompted, so the prompt must reference workspace-relative paths or place inputs inside the workspace). `default` / `auto-edit` / `auto` route would-ask calls to an approver that never answers headless, so the run stalls; they are documented for interactive or supervised use and are deliberately **not** a wrapper default. The `plan` tier also satisfies the wrapper's UNGOVERNED detection: a read-only run is treated as governed even without a turn budget, sandbox, or tool allowlist. OpenCode: permission rules with `allow` / `ask` / `deny` actions, including command-prefix granularity (e.g. deny `rm ` while allowing `git ` / `npm `); `opencode agent create` can produce a scoped agent whose frontmatter denies everything not allowed.
2. **Native sandbox (opt-in).** Qwen Code ships a Docker-backed sandbox (`--sandbox` / `QWEN_SANDBOX=1`) that runs shell/write/edit tools inside a sandbox image — **it is NOT auto-enabled by `--yolo`**; an un-sandboxed yolo run prints a warning to stderr, which lands in the run log. It requires docker at the execution site; where there is none (as in many agent containers) the flag must stay off. OpenCode has no native sandbox — its boundary is tier 1 plus tier 3.
3. **Isolated execution environment (the baseline for skip-permissions-class flags).** Industry practice (Anthropic's own guidance for `--dangerously-skip-permissions`, and public incident reports from unsandboxed auto runs) is to run such sessions only in isolated environments — a dedicated container/VM/ephemeral runner — with budgets (`--max-session-turns` / wall time) so a stuck run cannot burn the host. In that case the delegating agent's ambient credentials and sockets should not be mounted into the environment at all.

Both budget levers are configurable from this wrapper: the turn cap via `max_session_turns` (Config File above), and the wall budget via `max_wall_time` in the config or `--max-wall-time <val>` per run (qwen value formats `90` / `30s` / `5m` / `1h` / `1.5h`). qwen enforces the wall budget natively and aborts an over-budget run with **exit code 55**; the wrapper's outer `--timeout` (default 3600 s) remains the hard backstop for every runner, while the native budget is a tighter, runner-aware bound for qwen.

No new approval subsystem is introduced by this skill.

Note: the pre-existing claude/gemini cases already run skip-permissions-class flags; per vendor guidance those are only sound inside an isolated environment, and headless runs should carry a turn cap (claude `--max-turns`).

---

## Workflow visibility (TeamHarness)

**Default ownership: the Worker manages the coding CLI.** The Worker has the
`coding-cli` skill and runs/stops the CLI itself; a Manager/Leader runs it on
the Worker's behalf only as a fallback (return the `run_id`/status to the
Worker). The CLI is an **execution tool**, not a TeamHarness client. When a CLI
run serves a TeamHarness task (the task id is in the assignment/spec), the
**Worker** owns the run lifecycle and records it in the existing workflow task —
no separate CLI task is created:

1. **Dispatch**: the Worker calls
   `taskflow report_progress` with a short note, e.g.
   `coding-cli:<cli> run=<run_id> dispatched` (worker/remote-member role;
   note ≤ 200 chars; it lands in the task audit history, state unchanged).
2. **Terminal**: When the CLI finishes, that is **not** the task result —
   the Worker reviews the generated changes, then checks them against the
   task's acceptance criteria:
   - whole task complete and criteria pass → `taskflow submit_task` with
     `SUCCESS` / `SUCCESS_WITH_NOTES` (+ summary/deliverables; put the run
     id in the summary);
   - more work remains → keep reporting progress
     (`coding-cli:<cli> run=<run_id> completed; remaining: <...>`) and
     continue;
   - blocked or interrupted → `BLOCKED` / `INTERRUPTED`.
3. **Cancellation**: stopping the CLI process is **Worker-managed**; the
   workflow task's `cancel_task` is **Leader-only** by TeamHarness contract.
   The Worker reports the stopped run, and the Leader cancels the task when
   appropriate. Do not invent a second task or a parallel state.

If a Manager/Leader runs the CLI **on behalf of** a Worker, it must return the
`run_id` and terminal status to that Worker; only the Worker can call
`report_progress` / `submit_task` for its own task. This keeps the workflow
view = the existing task's status + history (dispatch/completed/blocked/cancelled).

## Persistence: installs go to the runtime's persisted home

Coding CLIs are **not installed by default** and the worker image does not bake
them in. The management tab / API installs on demand:

```
POST /api/v1/workers/{name}/coding-cli/{cli}/install   {"action":"install","version":"latest"}
```

`npm install -g --prefix "$CLI_HOME/.coding-cli"` — no version pin: the tab/API
passes a dist-tag (`latest`, `beta`, …) or an explicit version; upgrades use the
same route.

**What is `CLI_HOME`?** It is the runtime's *persisted* home:

| runtime | CLI_HOME | why |
|---|---|---|
| **QwenPaw** | `$QWENPAW_WORKING_DIR` (default `/app/working`) | QwenPaw only persists its three mounted dirs: `/app/working` (data), `/app/working.backups`, `/app/working.secret`; `$HOME` (`/root/...`) is wiped on recreation. |
| **OpenClaw / Hermes** | `$HOME` (`/root/agentteams-fs/agents/<name>`) | the worker entrypoint mirrors HOME to MinIO; `.coding-cli` is not excluded, so it survives recreation. |

`run-coding-cli.sh` and `detect-available-cli.sh` resolve the same home
(`QWENPAW_WORKING_DIR` first, then `$HOME`), prepend
`${AGENTTEAMS_CODING_CLI_PREFIX:-$CLI_HOME/.coding-cli}/bin` to PATH, and set
HOME to `QWENPAW_WORKING_DIR` for the CLI on QwenPaw (with `GIT_CONFIG_GLOBAL`
preserved). The controller probe/settings use the same effective home. A missing
binary still exits `125` with an actionable message.
---

## Step 1: First-Time Detection and Explicit Enablement

Run this in the **delegating agent's own environment** (Manager, team Leader, or
authorized Worker running this skill) when `~/coding-cli-config.json` is missing,
after that agent's home was recreated/restored, or when the available CLI set may
have changed. It is **not** the Worker install surface: installing a CLI through
the management tab / `POST /api/v1/workers/{name}/coding-cli/{cli}/install`
puts the binary in a **Worker** container; it does not create this file and does
not enable delegation for the agent running this skill.

```bash
bash /opt/agentteams/agent/skills/coding-cli-management/scripts/detect-available-cli.sh
```

**If no CLIs are available** (`available` array is empty), record an explicit
decline and continue with normal task assignment (the Worker codes on its own):

```bash
tmp="$(mktemp)"
printf '%s\n' '{"enabled":false,"cli":null,"confirmed_at":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'"}' > "$tmp"
mv "$tmp" ~/coding-cli-config.json
```

**If CLIs are available**, ask the admin through the primary channel or Matrix
DM — in the language the admin used — and wait for an explicit choice:

> I found these AI coding CLI tools available in my environment: [list]. Do you
> want CLI delegation enabled? Workers will generate coding prompts and I will
> run the CLI to make the changes. The CLI runs unattended: `qwen --yolo`
> approves all tool calls, `opencode --auto` still enforces explicit deny rules,
> and `qodercli --yolo` becomes read-only unless the workspace is trusted; the
> workspace and timeout are not permission boundaries. `stepcode` is fail-closed:
> it needs an effective auto/allow approval policy supplied through its wrapper
> variables (`--approval-mode auto` and/or `--non-interactive-approval allow`),
> and even then Approve for Me still blocks dangerous commands
> headless. See the Execution boundary section for sandbox,
> approval-tier and budget options. Reply with the tool name
> (claude/gemini/qodercli/qwen/opencode/stepcode) to enable, or "no" to have
> Workers code on their own.

On an explicit reply:

- Tool name (`claude` / `gemini` / `qodercli` / `qwen` / `opencode` / `stepcode`):

  ```bash
  tmp="$(mktemp)"
  printf '%s\n' '{"enabled":true,"cli":"<chosen-tool>","confirmed_at":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'"}' > "$tmp"
  mv "$tmp" ~/coding-cli-config.json
  ```

  Choosing `stepcode` also requires exporting `AGENTTEAMS_STEP_PROMPT_FLAG` and
  `AGENTTEAMS_STEP_APPROVAL_ARGS` in the delegating agent's environment; the
  approval array must yield effective auto/allow (`--approval-mode auto` and/or
  `--non-interactive-approval allow`; see Runner notes).
  Without them every stepcode run is refused as blocked. Availability alone
  never enables it.

- `"no"` or any decline:

  ```bash
  tmp="$(mktemp)"
  printf '%s\n' '{"enabled":false,"cli":null,"confirmed_at":"'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'"}' > "$tmp"
  mv "$tmp" ~/coding-cli-config.json
  ```

**No automatic enablement.** Availability or a successful Worker-side install is
not consent; only the admin's explicit choice above writes `enabled: true`.
Any future UI/API that enables delegation must write this same file
(`enabled`, `cli`, `confirmed_at`) in the delegating agent's home; installing a
CLI in a Worker is a different operation and is not a substitute.

**Delegating-agent scope.** The managed
`/api/v1/workers/{name}/coding-cli/...` endpoints (install / settings / probe)
manage CLIs **inside Worker containers only**. When this skill runs in a Manager
or team Leader, the CLI must already be present in that agent's own container
(platform image or a manual install by the operator); there is no managed
install surface for non-Worker agents yet. Worker-side delegation through the
endpoints above is unaffected.

**Re-run detection** when the file is missing, after the delegating agent's home
is recreated/restored, or when the CLI set changes. Worker recreation no longer
wipes an install made through the persisted-home flow, but the delegation config
still lives in the delegating agent's own home and must exist before Step 2.

---

## Step 2: Assigning a Coding Task (CLI mode enabled)

When `coding-cli-config.json` has `enabled: true`:

1. **Ensure the Worker has the `coding-cli` skill.** Query its Worker CR:
   ```bash
   agt get workers <worker> -o json | jq '.skills'
   ```
   If `coding-cli` is missing, distribute it:
   ```bash
   bash /opt/agentteams/agent/skills/worker-management/scripts/push-worker-skills.sh \
     --worker <worker-name> --skill coding-cli
   ```

2. **Add a "Coding CLI Mode" section to spec.md** (see template below).

---

## Step 3: Handling a `coding-request:` Message

When a Worker sends a message containing `coding-request:` (in their Worker Room or a Project Room):

**Parse the message:**
```
task-{task-id} coding-request:
workspace: /root/agentteams-fs/shared/tasks/{task-id}/workspace
---PROMPT---
{prompt content}
---END---
```

**Execute:**

```bash
# 1. Sync workspace from MinIO
task_id="task-YYYYMMDD-HHMMSS"
workspace="/root/agentteams-fs/shared/tasks/${task_id}/workspace"
# The worker this coding task serves (the sender of the coding-request) —
# recorded in the run metadata so a reader sees whose task this run was.
target_worker="worker-name"
mc mirror "${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/${task_id}/" "/root/agentteams-fs/shared/tasks/${task_id}/"

# 2. Check for processing marker (task coordination)
bash /opt/agentteams/agent/skills/task-coordination/scripts/check-processing-marker.sh "$task_id"
if [ $? -ne 0 ]; then
    # Another process is working on this task
    echo "Task ${task_id} is being processed by another operation. Retry later."
    exit 1
fi

# 3. Create processing marker (TTL in minutes; must outlive the longest
#    in-flight run or a second actor can enter the workspace mid-run —
#    75 = 60-min run + sync/review slack)
# Generate a fresh ID for this operation; never reuse an ID from another marker.
run_id="$(python3 -c 'import uuid; print(uuid.uuid4())')"
bash /opt/agentteams/agent/skills/task-coordination/scripts/create-processing-marker.sh "$task_id" "manager" 75 "$run_id"

# 4. Save prompt to file
timestamp=$(date +%Y%m%d-%H%M%S)
prompt_dir="/root/agentteams-fs/shared/tasks/${task_id}/coding-prompts"
mkdir -p "$prompt_dir"
prompt_file="$prompt_dir/${timestamp}.txt"
cat > "$prompt_file" << 'PROMPT_EOF'
{extracted prompt content}
PROMPT_EOF

# 5. Get configured CLI
cli=$(jq -r '.cli' ~/coding-cli-config.json)
# stepcode runs fail closed: export AGENTTEAMS_STEP_PROMPT_FLAG and
# AGENTTEAMS_STEP_APPROVAL_ARGS='["--approval-mode","auto",...]' (or allow-only)
# first, or the run exits 125 (blocked).

# 6. Run CLI
# --timeout is the wall-clock bound for the run. Delegated coding runs are
# routinely hour-plus (field data), so size for the long tail, not the common
# case. Keep the .processing marker TTL above (step 3) longer than this.
# --task-dir locates your marker. Pass the same processor and unique run ID
# used in step 3 so the wrapper can identify your own operation.
task_dir="/root/agentteams-fs/shared/tasks/${task_id}"
bash /opt/agentteams/agent/skills/coding-cli-management/scripts/run-coding-cli.sh \
  --cli "$cli" \
  --workspace "$workspace" \
  --prompt-file "$prompt_file" \
  --task-dir "$task_dir" \
  --processor "manager" \
  --run-id "$run_id" \
  --worker "$target_worker" \
  --timeout 3600
exit_code=$?

# 7. Remove processing marker
bash /opt/agentteams/agent/skills/task-coordination/scripts/remove-processing-marker.sh "$task_id" "$run_id"

# 8. Push records to MinIO.
#    The run transcript + outcome metadata (coding-cli-logs/) and the prompt
#    (coding-prompts/) are mirrored on EVERY outcome — a failed, timed-out or
#    blocked run must stay diagnosable from storage, and runs.jsonl is the
#    metadata source the read API enriches from. The full workspace/ (the code
#    changes) is success-only: never push a failed run's code.
mc mirror "/root/agentteams-fs/shared/tasks/${task_id}/workspace/coding-cli-logs/" \
  "${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/${task_id}/workspace/coding-cli-logs/" --overwrite
mc mirror "/root/agentteams-fs/shared/tasks/${task_id}/coding-prompts/" \
  "${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/${task_id}/coding-prompts/" --overwrite
if [ "$exit_code" -eq 0 ]; then
    mc mirror "/root/agentteams-fs/shared/tasks/${task_id}/workspace/" \
      "${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/${task_id}/workspace/" --overwrite
fi
```

**On success** — send to Worker in the same Room:
```
@{worker}:DOMAIN task-{task-id} coding-result:
The CLI finished the coding task. Sync the workspace and review the changes:
  agentteams-sync
Run logs: /root/agentteams-fs/shared/tasks/{task-id}/workspace/coding-cli-logs/
```

**On failure** (exit ≠ 0 or timeout) — see Step 4.

---

## Step 4: Handling Failure

**Notify Worker** in the task Room:
```
@{worker}:DOMAIN task-{task-id} coding-failed:
The CLI failed (exit code: {code}). Please complete the coding work yourself.
Your prompt was saved at: /root/agentteams-fs/shared/tasks/{task-id}/coding-prompts/
```

**Notify Human Admin** via primary channel (see channel-management skill "Sending Messages to Primary Channel"):
```
Worker {worker-name}'s coding delegation task {task-id}: the {cli} CLI failed.

Error: {last lines from log file}

Suggested checks:
- Is the credential under ~/.{cli}/ valid (token expired?)
- Is the /host-share/.{cli}/ symlink healthy (ls -la /root/.{cli})?
- Is the {cli} binary available in the container (which {cli})?
- qwen credentials live in ~/.qwen (settings.json security.auth or model env vars); opencode credentials live in ~/.config/opencode or ~/.local/share/opencode/auth.json (opencode auth login / provider config).
- opencode: `ProviderModelNotFoundError` / requests not reaching the custom gateway → provider config not loaded: 1.19.0 only reads the **project-level** `<workspace>/.config/opencode/opencode.json`; the global `~/.config/opencode/` is ignored (headless `--dir`: use project-level).
- qwen: `API Error: 403 (no body)` while curl/fetch with the same key/endpoint returns 200 → the **default model name** is likely not routed by the custom gateway (0.25.1 defaults to `qwen3.7-max`): rerun with an explicit `-m <model>`.
- stepcode: exit 125 (blocked) → the fail-closed contract is unmet: set/export `AGENTTEAMS_STEP_PROMPT_FLAG` (`-p` or `--print`) and `AGENTTEAMS_STEP_APPROVAL_ARGS` (JSON array yielding effective auto/allow: `--approval-mode auto` and/or `--non-interactive-approval allow`) and check the `step` binary is on PATH or directly under `$STEP_INSTALL_DIR` (default `~/.stepcode/bin/step`); `AGENTTEAMS_STEP_EXTRA_ARGS` is an allowlist (`--model`/`--provider`/`--thinking` only); an empty prompt is refused (`stepcode-prompt-empty`); the transcript names the missing or refused variable. Auth needs `STEP_API_KEY` (non-blank) or a parsed credential in `<config-root>/auth.json` (parent of `STEP_CODING_AGENT_DIR`; override `STEPCODE_AUTH_PATH`) — `{}`, invalid JSON, other-provider-only files and `<your_api_key>` do not count.
```

**Record in config** (optional, for heartbeat diagnostics):
```bash
jq --arg ts "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --arg tid "$task_id" \
   '.last_failure = {task_id: $tid, failed_at: $ts}' \
   ~/coding-cli-config.json > /tmp/cfg.json && \
mv /tmp/cfg.json ~/coding-cli-config.json
```

---

## Spec.md Coding CLI Mode Template

Append to the end of spec.md when CLI mode is enabled. The template depends
on the execution path — choose by who runs the CLI:

- **Worker-owned (default)** — the Worker runs the CLI itself with the
  `coding-cli` skill. Do **not** use the delegated template; use the
  **Worker-owned** template below.
- **Delegated execution** — a delegating agent (Manager, team Leader, or an
  authorized Worker) runs the CLI on the Worker's behalf. Use the
  **Delegated execution only** template below.

### Delegated execution only

Use this template only when a delegating agent runs the CLI for the Worker:

```markdown
## Coding CLI Mode

This task involves code changes. Complete it using **Coding CLI delegation mode**:

1. Clone/prepare the code in the work directory: `/root/agentteams-fs/shared/tasks/{task-id}/workspace/`
2. Push to MinIO: `mc mirror /root/agentteams-fs/shared/tasks/{task-id}/workspace/ ${AGENTTEAMS_STORAGE_PREFIX}/shared/tasks/{task-id}/workspace/`
3. Based on your understanding and the `coding-cli` skill, generate the coding prompt and send it to me.
4. Wait for me to run the CLI and return the result.
5. Pull changes: `agentteams-sync`
6. Review the changes and check them against the task's acceptance criteria;
   report completion only when the whole task is done and the criteria pass.

If you receive `coding-failed:`, complete the coding work yourself.
```

### Worker-owned (default)

Use this template when the Worker owns the CLI run:

```markdown
## Coding CLI Mode
This task involves code changes. You own the CLI run:
1. Prepare the code in `/root/agentteams-fs/shared/tasks/{task-id}/workspace/`.
2. Run the CLI yourself via the `coding-cli` skill (record `report_progress`
   before dispatch: `coding-cli:<cli> run=<run_id> dispatched`).
3. When it finishes, review the changes and check the task's acceptance
   criteria; report progress if the task is not complete.
4. Submit only when the whole task is done and the criteria pass.
```
