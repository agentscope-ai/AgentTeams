# AgentTeams Agent prompt workspace contract (proposed)

## Scope and ownership

Manager, Leader, standalone Worker and team Worker use a single user-owned
Markdown prompt asset: `agents/{runtimeName}/AGENTS.md` in the deployment's
existing MinIO/OSS workspace. Identity, persona, business context, duties and
working conventions are sections of that file, not separate asset types.

The prompt text must not be persisted in the Worker/Manager CR or projected into
`runtime/runtime.yaml`. The existing `identity`, `soul`, `agents` and
`desired.inlineConfig` fields are legacy inputs and must be retired after the
compatible migration. Model, tool and execution configuration are unaffected.

The object is the sole persisted user-prompt authority. Harness-local copies are
caches. The AgentTeams Controller, installer, package refresh and role changes
must never reseed or replace an existing user prompt during normal reconcile.
An intentionally empty file is valid and is not a request to restore defaults.

## Prompt assembly

| Source | Owner | Editable through prompt management |
| --- | --- | --- |
| Native system instructions | Harness | No |
| AgentTeams collaboration protocol and role contract | TeamHarness | No |
| `AGENTS.md` | Authorized user, Manager, and the owning Worker when self-edit is enabled | Yes |
| Team/room/task context, active Skills and memory | Runtime | No, through this prompt API |

Harness adapters must include the user prompt once, in addition to the role
contract, using the native prompt composition mechanism. Do not write generated
role or team sections back into the editable file. Editing the file cannot grant
additional permissions, change a role, disable approvals or redefine Task
authority; those remain enforced by the implementation. Repository-level
instruction files used by coding Harnesses are distinct from this workspace
asset. The native SDK determines how to combine its own instructions.

## User and Agent edits

Dashboard provides a **Prompt** section for every Agent, including Manager and
Leader, with a single Markdown editor. The storage-backed endpoint does not
depend on a running container or a QwenPaw HTTP API, so the editor also works for
stopped Agents and Kubernetes deployments. Any effective-prompt preview is a
separate read-only view with access control, source labels, and redaction.

Proposed public API:

- `GET /api/v1/workers/{name}/prompt`: `{content, etag}`.
- `PUT /api/v1/workers/{name}/prompt`: `{content, etag}` with a concrete validator
  from the read operation. Stale validators return 409/412; no blind write.
- Equivalent Manager read/write endpoint resolves the Manager's existing
  storage identity, rather than inventing an independent workspace.

### Worker self-edit policy

Add an Agent-level boolean, `allowSelfPromptEdit`, defaulting to `false` for
existing and newly created Workers, including Leaders. It is a runtime behavior
setting, not prompt content, and may be persisted in the Worker CR and projected
into `runtime.yaml`. An authorized administrator or Manager can configure it;
the Worker cannot change its own switch. Dashboard exposes it alongside the
prompt editor as “Allow this Agent to edit its own prompt”.

The switch restricts only Worker/Leader self-edit. It is **not** a read-only
lock on the prompt file and must never prevent a Manager or an authorized
human from editing a Worker prompt within their existing management scope.

| Authenticated actor and target | Self-edit off | Self-edit on |
| --- | --- | --- |
| Authorized human editing a managed Agent | Allow | Allow |
| Manager editing its own prompt or a Worker in its management scope | Allow | Allow |
| Worker/Leader editing its own prompt | Deny | Allow |
| Worker/Leader editing another Agent's prompt | Deny | Deny |
| Worker/Leader changing its own self-edit switch | Deny | Deny |

The Controller resolves the target from the authenticated resource identity and
must not accept an arbitrary storage path. A Worker or Leader service account
may edit only its own `AGENTS.md` when enabled; this does not grant generic
Worker updates, access to other Agents, arbitrary workspace file writes or role
changes. The Manager retains existing management authority, independent of the
target's self-edit flag, and may also use the shared CLI. Console access follows
the existing admin/team scope and explicit workspace-file write permission.
Cross-scope access must not reveal the target's content. Every prompt write
requires a concrete ETag regardless of actor; system instructions and the
TeamHarness role contract remain outside this editable asset.

Workers may improve their own business instructions when self-edit is enabled,
for example by persisting a learned testing convention. No separate
prompt-specific tool is required if the Harness can synchronize native file
edits with conflict detection. A shared CLI
provides an explicit, portable alternative, particularly in coding Harnesses
whose current directory is a repository rather than their Agent workspace:

```sh
agt prompt get --worker <own-name> --output json
agt prompt set --worker <own-name> --file ./updated-AGENTS.md --etag <read-etag>
```

These are proposed commands, not currently shipped. The CLI uses the existing
Controller client and identity token. Authentication is server-side; no generic
storage credential or permission expansion is needed. A stale edit is not
silently retried: re-read, merge intentionally, and submit the new version.

## Synchronization and visibility

- Read the current Markdown and its ETag before loading it for a new turn. Only
  apply a complete version at a turn boundary; do not mutate an active prompt
  midway through a model/tool call.
- For a native local edit, remember the base ETag, publish using the same strict
  conditional-write protocol and current actor authorization, and retain a
  conflicting local draft separately. Exclude `AGENTS.md` from all generic
  workspace mirrors and direct Worker storage writes: a Worker must not evade
  the disabled switch via a file sync, a cached token, a stale configuration,
  a bundled package refresh, or direct object-storage writes. Do not load an
  uncommitted local edit as an authoritative prompt when self-edit is disabled.
  Controller-side checks use the current setting on every Worker write;
  a Manager's authorized edit remains permitted with either setting.
- On successful publish, update the cache and its validator. Subsequent turns
  see the new prompt, including when resuming an existing native session.
- If the remote store is unavailable, do not treat that as a missing file or
  as permission to overwrite it. Preserve the last known version and report
  synchronization failure. Display the applied version in the UI when possible.

## Upgrade and migration

Roll out the new prompt composition and sync paths across Harnesses before
activating migration. First snapshot the existing files and legacy inline
configuration. Prefer the actual workspace user text; require explicit conflict
resolution when differing legacy inline and workspace user text cannot be
reconciled. Preserve source backups so migration is reversible.

Merge `IDENTITY.md`, `SOUL.md`, and user-authored portions of `AGENTS.md`. Remove
only paired, known generated sections (not arbitrary prose); unmarked legacy
system text must be reviewed rather than guessed. A malformed marker structure
stops migration without altering storage. Write the merged file conditionally
against the captured source version, record migration completion, then disable
the legacy writers and remove the inline projection. Do not delete legacy files
until successful readback and validation. Migration must not run again during
routine reconcile or overwrite post-migration Agent edits.

The first core change introduces `agentconfig.UserPromptStore`, which provides
strict conditional storage operations, and `MergeLegacyUserPrompt`, a pure
candidate builder that strips known generated sections and preserves user text.
It deliberately does not yet wire an active migration, expose the HTTP endpoint,
or modify live Agent files. The following changes must land together before the
feature is declared available:

| Component | Remaining change |
| --- | --- |
| Controller | Authorize prompt endpoints and self-edit switch, retire CR/inline prompt projection, coordinate one-time migration and stop legacy writers |
| `agt` | Add self-scoped prompt read and conditional update commands for Workers and management-scoped commands for Manager |
| QwenPaw | Read single workspace prompt, keep TeamHarness middleware role contract separate; remove legacy inline overwrites |
| Codex / Claude Code | Load workspace `AGENTS.md` into native instructions on every new/resumed turn, avoiding duplicate repository prompt injection |
| Hermes / DeepSeek | Bind the user asset to native prompt builder; keep Task/role sections separate |
| OpenClaw / OpenHuman | Verify native file inputs and migrate legacy generated files without weakening system contract |
| Dashboard | One shared editor for Manager, Leader and Worker, including version conflict UX and Worker self-edit switch |

## Acceptance criteria

For each supported Harness, verify create, user edit, Agent self-edit, existing
conversation reuse, restart, migration and upgrade. Confirm the next turn uses
the saved prompt once, preserving all role and collaboration instructions. Run
the full development squad flow with Manager/Leader/Worker prompts after migration.
Check that concurrent user/Agent edits reject stale revisions, empty prompts remain
empty, and no Worker/Leader cross-Agent writes or privilege changes are possible.
Verify that the self-edit switch defaults off, that a Worker cannot change it,
that disabling it invalidates previously authorized Worker write attempts, and
that Manager plus authorized human edits still succeed for the same Worker with
the switch off. Exercise both CLI and local-file synchronization paths as well
as the Dashboard control; do not accept a UI-only restriction as enforcement.
