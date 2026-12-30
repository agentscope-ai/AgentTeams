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
| `AGENTS.md` | Authorized user, Manager, or Leader acting for an authorized human | Yes |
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

Controller pilot API:

- `GET /api/v1/workers/{name}/prompt` returns `{content, etag}` and the caller's editor permissions.
- `PUT /api/v1/workers/{name}/prompt`: `{content, etag}` with a concrete validator
  from the read operation. A saved write returns 204 and a stale version returns 412.
- Equivalent Manager read/write endpoint resolves the Manager's existing
  storage identity, rather than inventing an independent workspace.

The pilot uses the `agentteams.io/prompt-source: workspace-v1` annotation after
the canonical prompt has been initialized. Codex, Claude Code, DeepSeek Harness,
QwenPaw, Hermes and OpenHuman can load this source. The Controller projects only
`desired.promptSource` and omits the legacy `desired.inlineConfig`. The Manager
endpoint uses the installation's `default` Manager CR and its `manager` storage
identity. Production migration must first restrict direct writes to the prompt
object and retire legacy writers before selecting this mode for existing Agents.
Embedded MinIO policies deny replacement and deletion of canonical prompts in
workspace mode, including through the Manager's workspace credentials. Read
access and direct writes to legacy workspaces remain available. The cloud OSS
credential provider must enforce the same restriction before migration.

### Direct edit policy

The Controller resolves the target from the authenticated identity and CR.
Workers and Leaders can read their own saved prompt for inference. Their service
accounts have no direct prompt-write permission. Managers can edit prompts in
their management scope using the shared CLI, including in response to a
conversation. Dashboard access follows the caller's existing admin/team scope
and explicit workspace-file write permission.
Cross-scope access must not reveal the target's content. Every prompt write
requires a concrete ETag regardless of actor; system instructions and the
TeamHarness role contract remain outside this editable asset.

### Team Leader delegation policy

Add a separate Team-level boolean `allowLeaderPromptEdit` (default `false`).
Display it in Dashboard Team settings as “Allow prompt edits through the
Leader”. Persist the flag in `Team.spec.allowLeaderPromptEdit`, never the
prompt text. Existing Team update authority (admin/L1 and Manager) controls the
switch. Leader and Worker service accounts cannot enable it themselves.

The Team CRUD API and `agt create/update team --allow-leader-prompt-edit=true`
or `=false` carry the flag. Omission on update preserves the previous setting.
The current Leader can request an `AGENTS.md` write for its own prompt or
an actual Worker member of the same Team when the switch is on and the
originating human is authorized.

| Human initiating a request through the current Leader | Team switch off | Team switch on |
| --- | --- | --- |
| Installation system admin | Deny delegated write | Allow |
| L1 human | Deny delegated write | Allow |
| TeamAdmin of this exact Team | Deny delegated write | Allow |
| Ordinary L2/L3, other Team's TeamAdmin, or a user with chat access only | Deny | Deny |
| Unknown origin, autonomous Leader action, or untrusted sender claim | Deny | Deny |

Leader delegation applies to its own prompt and its Team's Worker prompts.
Direct Manager and human edits follow the caller's existing permissions.

**Chat access is not write authority.** Checking the Leader service account
alone creates a confused-deputy path: a person who can message the Leader
could induce it to act on their behalf. The Controller must bind the edit to
the actual, verified human authorization for the current operation. Resolve
the originating sender through trusted Harness execution metadata.
Do not trust a model-provided username, a claimed role in message text, an
arbitrary event ID supplied by the Agent, or authorization from a previous turn.
Any authorization must be scoped to the current operation and target, with
short validity and replay protection; it must not grant reusable edit authority.

On each write, read current Team and Human records rather than accepting a
cached grant. Validate the authenticated Leader's actual membership/role and
target's Worker membership; resolve the human from the verified sender's full
Matrix ID (`Human.status.matrixUserID`). Installation admin is the system-admin
Human, L1 is `Human.spec.permissionLevel == 1`, and TeamAdmin is the Human
identified by the target Team's `spec.admin.name` with the Matrix ID matching
the authoritative Human binding (and `spec.admin.matrixUserId` when populated).
Reject missing/deleted/ambiguous identities, revoked settings, or membership
changes. Record initiating Human, acting Leader, target Worker, decision and
prompt version in audit metadata, without logging the prompt body.

The Leader uses the native shell and `agt prompt set`. The Harness obtains the
optional `sourceEventId` from the Matrix input that started the current turn.
The Harness gives its shell a turn-scoped relay socket. For a delegated access,
`agt` sends the operation and target to that socket, with the ETag and content
hash on writes. The relay signs those fields together with the source event,
Leader, nonce and a validity window of at most one minute. The signing key stays
in the trusted execution process. The CLI has no source flag or environment
override. The Controller verifies the signature with the deployment's public
key (`AGENTTEAMS_PROMPT_ORIGIN_PUBLIC_KEY`, raw URL-safe Base64 Ed25519 public
key). It consumes each write nonce once before the conditional prompt write.
It resolves the room from the target Worker's Team and verifies the event's
sender using the Matrix room-event API. The request credential always identifies
the acting caller. A Dashboard request authenticated with a user's Matrix token
uses that user's direct permissions. Direct CLI requests can also omit source
metadata. Missing, unverified, or stale source metadata denies Leader
delegation, including edits to the Leader's own prompt.

Delegate edits require a protected runtime launcher. The Matrix bridge owns the
signing key and opens the relay socket before starting the native tool
processes. Reserve one unprivileged Linux user for the entire turn, including
its tools, and give only that user access to the socket. The launcher destroys
the turn's execution scope before that identity can be reused.

Obtain the source from the live Matrix sync response. Keep it in bridge memory
and match the current event's room, sender, and message body before opening
the relay. Pending input or task recovery records cannot supply an edit's
origin. Run these checks alongside the normal Matrix and tool entry points
before enabling delegation for a Harness. Deployments without a relay public
key keep direct edits available.

Use the shared CLI to read the saved revision and submit an explicit edit:

```sh
agt prompt get --worker <name> --output json
agt prompt set --worker <name> --file ./updated-AGENTS.md --etag <read-etag>
```

The CLI uses the existing
Controller client and identity token. Authentication is server-side; no generic
storage credential or permission expansion is needed. A stale edit is not
silently retried: re-read, merge intentionally, and submit the new version.

## Synchronization and visibility

- Read the current Markdown and its ETag before loading it for a new turn. Only
  apply a complete version at a turn boundary; do not mutate an active prompt
  midway through a model/tool call.
- Exclude the canonical `AGENTS.md` from generic workspace mirrors and direct
  Worker storage writes. Load the Controller's saved revision for each turn.
- On successful publish, update the cache and its validator. Subsequent turns
  see the new prompt, including when resuming an existing native session.
- If the remote store is unavailable, do not treat that as a missing file or
  as permission to overwrite it. Preserve the last known version and report
  synchronization failure. Display the applied version in the UI when possible.

## Upgrade and migration

Before migrating an Agent, the Controller must resolve the target Harness
image for the Agent update. The AgentTeams release build writes its shared
version into `io.agentteams.harness.version` on each Harness image. This label
must be a stable release strictly greater than `1.3.0`. The local Docker
migration fixture may also opt in to `1.3.0-DV` or `1.3.0-DV-<build>` in this
label. Verify that the resolved image also declares
`io.agentteams.harness.prompt-source=workspace-v1`. Bind the check to the
image digest or the local image ID that the Controller will launch. A missing
declaration or a failed inspection leaves a legacy Agent on its existing
prompt format. For a migrated Agent, require the same capability before
changing its image or Harness. Docker replacements of existing workspace
Agents also accept a version above the same minimum with the prerelease
suffix `preview` or `preview-<8–40 lowercase hexadecimal digits>`. This exception
does not enable initial migration. A workspace Leader can keep its protected
startup and signer socket on a preview only when the operator has pinned the
Harness by digest and the inspected local image ID matches that exact digest.
The existing custom environment and package restrictions still apply.

When refreshing legacy Markdown, replace only paired managed sections.
Keep custom text on either side and literal marker examples in code fences.
Preserve unmarked Manager text unless it matches a known bundled template.
With workspace prompts the Harness supplies the current builtins separately
and the editable prompt remains user-owned.

Docker Worker and Manager replacement checks the target release and prompt
capability before removing the previous instance. Container creation supplies
the image ID from the successful check.

Roll out the new prompt composition and sync paths across Harnesses before
activating migration. First snapshot the existing files and legacy inline
configuration. Prefer the actual workspace user text; require explicit conflict
resolution when differing legacy inline and workspace user text cannot be
reconciled. Preserve source backups so migration is reversible.

Merge `IDENTITY.md`, `SOUL.md`, and user-authored portions of `AGENTS.md`. Remove
only paired, known generated sections (not arbitrary prose); unmarked legacy
system text must be reviewed rather than guessed. A malformed marker structure
stops migration without altering storage. Write the merged file conditionally
against the captured source version after quiescing the legacy writers. Verify
the canonical object by reading it back before selecting `workspace-v1`. Keep the
legacy files and backup until migration validation is complete. Routine reconcile
must preserve the canonical object and subsequent Agent edits.

`agentconfig.UserPromptStore` provides strict conditional storage operations.
`PreviewLegacyMigration` returns the merged Markdown and a revision covering the
source files and inline values. `ApplyLegacyMigration` stores the original values
under `prompt-migrations/{runtimeName}/{revision}.json` with a conditional create
before writing the canonical object. A retry reuses the backup and checks for
changes to the source files. Production activation still requires a caller that
can guarantee legacy writers are quiesced and enforce object write protection.

| Component | Remaining change |
| --- | --- |
| Controller | Coordinate one-time production migration, retire legacy CR inputs, and block direct Agent writes to the canonical prompt object in MinIO and OSS |
| Harness packaging | Distribute a root-only trusted signer through normal deployments and test those deployment artifacts |
| Cloud OSS | Apply the canonical object write restriction and supply the atomic replay check before enabling delegation |

OpenClaw stays on its existing prompt file mechanism in this rollout.

## Acceptance criteria

For each supported Harness, verify create, user edit, existing
conversation reuse, restart, migration and upgrade. Confirm the next turn uses
the saved prompt once, preserving all role and collaboration instructions. Run
the full development squad flow with Manager/Leader/Worker prompts after migration.
Check that concurrent edits reject stale revisions, empty prompts remain
empty, and no unauthorized cross-Agent writes or privilege changes are possible.
Verify that Workers can read their own saved prompt and cannot write it through
the CLI, Controller API, or generic synchronization. Verify Manager and
authorized human edits via CLI and Dashboard.
For Leader delegation, exercise requests from system admin, L1, TeamAdmin,
ordinary L2/L3 and a different team's TeamAdmin with both switch states, including
forged sender claims, stale origin authorization, revoked privileges, reassigned
Leader and moved/deleted Worker. Run the same authorization matrix for edits to
the Leader's own prompt and to a Worker member's prompt. Verify that an ordinary
conversation grants neither permission.
