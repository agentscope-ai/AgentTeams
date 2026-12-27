# DSH Plugin Management API (headless profile)

The headless DeepSeek Harness profile (`dsh --profile headless`) has no
worker-side plugin management surface: no console API, no UI, and the
`dsh plugin` CLI is a raw pnpm forward that only covers install/remove. The
Controller therefore owns the surface, operating inside the running worker
container through the same exec capability the coding-CLI routes use.

Two mechanisms, one endpoint family:

| Action | Mechanism | Writer |
|---|---|---|
| `install` / `remove` | `dsh plugin --profile headless add|remove <spec>` | the DSH CLI (holds the `package.json` lock) |
| `enable` / `disable` | file-level rewrite of the profile `cordis.patch.yml` | the Controller (the loader patch/disable layer DSH's own plugin-manager tool manages) |

`enable`/`disable` have no CLI verb, and the profile patch file is the only
place the loader reads disable overrides from. The Controller writes it the
same way DSH's `writePluginEnabled` does, so both management paths converge on
the same state. Plugin install/remove and profile enable/disable operations
take effect at the apply-restart that follows; headless bundles disable HMR
by design, so a restart is the activation point for plugin inventory changes.
Entry-config writes are different: they only rewrite the loader patch layer,
which each new DSH process reads at start (see the next section).

## Routes

```
GET  /api/v1/workers/{name}/dsh-plugins
POST /api/v1/workers/{name}/dsh-plugins/operations
GET  /api/v1/workers/{name}/dsh-plugins/operations/{task_id}
```

`GET /dsh-plugins` returns one container exec worth of inventory: the profile
`package.json` dependency specs plus the `dsh.profile.bundles` activation
list (`plugins`, `bundles`), and the raw patch layer (`patchLayer`,
`patchLayerRaw`). `initialized: false` with an empty inventory means the worker
has never started DSH — that is a valid answer, not an error.

`POST /operations` starts one async operation and returns `202` with a
`task_id`. The body selects the action:

```json
{"action":"install","spec":"<pkg>@<version>"}
{"action":"remove","package":"<pkg>"}
{"action":"enable","plugin":"<entry-id>"}
{"action":"disable","plugin":"<entry-id>"}
```

`GET /operations/{task_id}` polls the task: `pending` / `running` / `done` /
`failed`, with `exitCode`, an output tail, and `restarted`.

## Toggle semantics (`enable` / `disable`)

The profile patch layer is a YAML sequence of loader patch entries applied
after every bundle layer. The loader's override lookup keeps the **last**
entry whose `id` matches and which is a plain mapping without an `insert` key;
that is the entry the surface addresses.

- `disable` — if the last matching entry already carries `disabled: true`, the
  operation is a **no-op** (nothing to write, no restart). Otherwise the entry
  gets `disabled: true`, or a new `{id, disabled: true}` entry is appended.
- `enable` — removes the matching disable override so the plugin's own default
  from the bundle layers applies again. No matching entry, or an entry without
  `disabled: true`, is a **no-op** (no restart).
- A no-op finishes the task `done` with `restarted: false`; DSH's own
  `setPluginEnabled` also skips the reload when the plugin is already in the
  requested state, so no restart is the correct behaviour.
- Writes are atomic inside the container (`tmp` + `rename`). The content only
  ever reaches `$1` of a fixed `sh -c` script, and the entry id is validated
  against an allow-list (`^[A-Za-z0-9@:._~-]{1,256}$`), so neither can inject
  shell text.

An unknown entry id is not an error: `disable` appends an override for it and
`enable` removes nothing. The inventory's `patchLayerRaw` shows the resulting
file, so an operator can see and correct a mistyped id. The surface does not
pre-validate against the bundle layers because the Controller does not model
them.

## Boundary discipline

- Embedded mode only: kube stacks answer a uniform `503` before touching the
  worker, so worker existence is not probed.
- W8 team scope via the team-membership predicate; unknown workers `404`
  (never `403`). Team leaders are read-only; humans see exactly their
  assigned workers.
- Runtime gate: only `deepseek-harness` workers are accepted (`400` otherwise,
  before any container access).
- Busy gate: one DSH plugin operation per worker at a time; a busy worker
  refuses to start a second operation.

## Entry configuration surface

`GET /api/v1/workers/{name}/dsh-config-surface` reads the profile's own
`dsh --profile headless --dump-config-schema` output and returns the schemaful,
non-protected entries. Each writable entry keeps the legacy fields and adds:

| Field | Meaning |
|---|---|
| `fields` / `types` / `defaults` | existing field name, plain non-null JSON type and schema default maps |
| `required` | required fields of the entry's object schema (sorted) |
| `applies` | apply kind for entry config: `next-turn` |
| `field_meta` | per-field schema metadata keyed by field name |

`field_meta` is copied from the dump schema (nothing is hand-maintained per
field):

- `type`, `nullable`, `required`, `description`, `pattern`;
- `enum` for const/enum unions (`approval.policy`, `sandbox-policy.mode`,
  `llm-deepseek.thinking`, `llm-deepseek.reasoningEffort`, and similar);
- `minimum`, `maximum`, `exclusiveMinimum`, `exclusiveMaximum`;
- `union` when a field accepts multiple forms; each branch is itself a
  metadata object (for example `tool-subagent.maxDepth` is an integer branch
  with `minimum: 0` plus a branch with `const: "provider-managed"`);
- `properties`, `items` and `additionalProperties` for nested objects/arrays
  (for example `llm-pi-ai.providers.*.api` and `.transport` enums);
- `default` (also mirrored in the legacy `defaults` map).

A field that is plain `string` in the dump (such as
`agent-default-model.reasoningEffort`) has no `enum` or `union`; the surface
does not invent choices the worker schema does not declare.

`PUT /api/v1/workers/{name}/dsh-config-surface` with
`{"id":"<entry>","config":{...}}` replaces the entry's loader-patch config.
The Controller validates the payload against the same schema-derived metadata:
key allow-list/credential exclusion, required fields, types, enum membership,
numeric bounds, nullability, union branches, and nested object/array
constraints. Credential-named keys are rejected at any depth (and hidden from
nested metadata). A rejection is `422` with a JSON body whose `message` names the
field path and reason (`field <path>: <reason>`); a rejected write never
touches `cordis.patch.yml` or its OSS copy.

### Apply contract for entry writes

The controller write updates the profile `cordis.patch.yml` in the worker
container and the OSS copy (`agents/<worker>/runtime/dsh/profile-patch.yml`).
The DSH Matrix bridge re-pulls `runtime.yaml` from shared storage per turn and
spawns a fresh `dsh --profile headless` process for every turn; the profile
loader reads `cordis.patch.yml` at process start. An entry-config write is
therefore consumed by the next DSH process: the PUT response reports
`applies: "next-turn"` and `restartRequired: false`, and the surface entry
carries `applies: "next-turn"`. No container restart is performed or needed.

Plugin package operations (`install`/`remove` and the profile
`enable`/`disable` toggle) remain apply-restart. Settings bound to the Worker
container environment (`model.maxTokens`, `model.wire`, and
`runtime.turnTimeoutSeconds` where a runtime surface declares them) remain
restart-bound; this entry surface does not write those. Pi is unchanged: its
config plane still declares restart for its fields until a separate bridge
materializer exists.

Unit proof: `TestDshEntryConfig_NextTurnVisibleToNextProcess` writes the patch
layer with no restart command, keeps the running process's loaded config
unchanged, and shows a fresh profile load observing the written value.
Remaining live proof: a real worker round trip (write an entry, do not restart
the container, make the next turn observe the value).

## Failure modes

| Status | Body | Meaning |
|---|---|---|
| `400` | `action must be "install", "remove", "enable", or "disable"` | unknown action |
| `400` | `invalid plugin entry id` | id outside the allow-list |
| `404` | `worker not found` | unknown worker, or not visible to the caller |
| `422`/`failed` task | `profile not initialized: <path>` | the headless profile directory does not exist yet |
| `422`/`failed` task | `patch_layer_unreadable: <yaml error>` | the patch file is not a YAML sequence of mappings |
| `422`/`failed` task | `write patch layer failed (exit N)` | the in-container write failed |
| `502` | `worker exec failed: <error>` | the exec backend could not reach the worker |

A failed task never restarts the worker: the write happens only after a
successful read + compute, so a failure leaves the profile state unchanged.

## Verification

- Controller unit tests (`worker_dsh_plugins_test.go`): inventory parsing,
  route discipline, embedded-only gate, leader read-only, busy gate, task
  lifecycle, and the four toggle cases (override append, override removal with
  unrelated entries preserved, no-op enable without restart, validation).
- Controller unit tests (`worker_dsh_entry_surface_test.go`): schema metadata
  extraction against a trimmed fixture and the checked-in 111-entry dump
  snapshot, plus the accept/reject validation table for enum, bounds,
  required, nullable, union and nested-object rules, and the next-turn
  writer/next-process proof.
- Live stack: a Controller-managed `deepseek-harness` worker runs a full
  disable → apply-restart → inventory round trip (the override survives the
  restart), then enable → inventory, with the no-op paths reporting
  `restarted: false`.

## Non-goals

Worker image `DSH_VERSION` management and the `runtime.yaml` configuration
surface are tracked separately; the Pi package surface is the analogous
proxy for `pi` workers (`docs/usage/integrations/pi.md`).
