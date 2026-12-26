# Optional Runtime Block Protocol (`org.agentteams.run` v1)

**Status**: optional cross-component contract. The dashboard-side parser and
normalizers are shipped in the dashboard repository; adoption by runtimes is
incremental and explicitly opt-in. This section is the controller/runtime-side
reference requested in #1312.

**Source of truth**: the dashboard-side field spec
(`agentteams-dashboard/docs/INTERFACES.md`, section "运行时块协议
(`org.agentteams.run` v1)"; implementation: `src/lib/a2ui/protocol.ts`,
parser: `src/lib/a2ui/parser.ts`). Where this document and the dashboard
implementation disagree, the dashboard implementation wins; the two are kept
aligned via the tracking issue (agentscope-ai/AgentTeams#1312).

## 1. What it is

Runtimes deliver a turn's streamed content to rooms as Matrix messages.
Without structure, the dashboard derives presentation (thinking folds,
tool-call cards, confirmation cards, run sentinels) from body-text
heuristics. This protocol gives a runtime an **opt-in typed alternative**:
attach a structured envelope under the message content key
`org.agentteams.run`. A **v1** message without the key — or whose envelope
yields zero valid blocks — falls back to the existing body-text heuristics,
so a v1 message is always rendered either as structured blocks or from its
body. A **legacy** envelope with no usable blocks does **not** fall back:
the legacy parser yields an empty block list in that case (see §4.1). (An
individual block that fails validation is skipped, not repaired — see §4.2.)
Adoption is therefore safe to roll out incrementally, per runtime.

## 2. Envelope

Matrix message `content['org.agentteams.run']`:

| Field | Type | Required | Notes |
|---|---|---|---|
| `version` | `"1"` \| `"0"` \| absent | no | `"0"`/absent = legacy lenient shape; `"1"` = normalized shape. Any other value = unknown version → the parser returns `undefined` and the caller falls back to the text heuristics |
| `run_id` | string | no | correlates the messages of one run, including its continuation segments |
| `step_id` | string | no | current step within a run (reserved in v1) |
| `supplement_event_id` | string | no | Matrix event ID of the accepted human input that opens this segment |
| `supplement_ack` | boolean | no | marks the public, contextual introduction of a continuation segment |
| `blocks` | Block[] | for structured blocks | omit on a plain-text final reply that only carries segment metadata |

### Continuing an active run

Start a segment when the active runtime accepts a human supplement. Keep the same
`run_id` and tag the next progress and final reply with `supplement_event_id`.
A tool keeps the segment assigned when it first started. Its completion or
later edits update that original card even when a new segment has opened.

If a contextual transition is available, emit one public `text` block with
`supplement_ack: true`, a reply relation targeting the supplement, and
`org.agentteams.progress_only: true`. Generate its content from the original
request, the latest human input, and the current progress. Use the runtime's
public commentary when available, or a text-only generation with no tools or
side effects. A timeout or missing commentary leaves the transition out and
lets the existing run proceed. Treat the transition as presentation only.
The original input receipt, task identity, and authorization stay independent.

## 3. Blocks (`type`-discriminated union)

The table below is the **v1 wire input** shape. The v1 parser hands each
block to its normalizer whole, and the normalizers read the fields at the
block's **top level** — do not nest them under a `payload` key on the wire.
A nested-`payload` tool block is rejected by the v1 normalizers; the flat
form is what the shipped parser tests exercise.

| `type` | Wire fields (top level) | Meaning |
|---|---|---|
| `text` | `text: string`; `isStreaming?` | visible text fragment |
| `thinking` | `content: string`; `isStreaming?` | reasoning fragment (rendered as a collapsible card) |
| `tool_call` | `tool_name: string` (required, non-empty); `arguments: object` (absent → `{}`); `status: 'pending' \| 'running' \| 'succeeded' \| 'failed'` (absent or other → `running`); optional `tool_call_id: string` (non-empty), `started_at` / `finished_at` (epoch ms), `result` (any value) | tool-call card; `tool_call_id` is the stable id for deduplication across revisions/replays |
| `confirmation` | `tool_name: string` (required, non-empty); `confirmation_id: string` (required, non-empty); optional `parameters: string`, `external_files: string`, `expires_at` (epoch ms), `question` / `questions`, `options`, `multi_select`, `requested_of`, `reply_format`, `status` | Ask User card and receipt; historical tool-guard cards remain readable |
| `end` | `kind` (required, one of `completed`, `quiet`, `cancelled`, `failed`) and `title: string` (required) | closes the display run |

Send one flat block such as `{"type":"end","kind":"completed","title":"已完成"}`
with the same `run_id` and `org.agentteams.progress_only: true`. Use `completed`
for a turn with an answer and `quiet` for silent completion. Neither adds a
second chat bubble. Keep existing progress, replies and individual tool results.
Use `cancelled` for a stop and `failed` for a failed run. The display event
does not acknowledge delivery, unlock a queue or settle the Task.

Readers must also accept historical `error` endings with `kind` set to
`quiet`, `cancelled` or `failed`, including Codex's `payload.kind` and
`message` variant. Other errors retain their own semantics.

**Normalized output shape** (what downstream consumers see — not wire
input): only `tool_call`, `confirmation`, `end`, and legacy `error` blocks are wrapped as
`{ type, payload }` with the normalized object in `payload`; a `text` block
keeps its top-level `text` (plus `isStreaming`) and a `thinking` block keeps
top-level `content` (plus `isStreaming`). For example, the flat v1 wire
block `{ type: 'tool_call', tool_name: 'read_file', arguments: {},
status: 'running' }` is emitted as `{ type: 'tool_call', payload:
{ tool_name: 'read_file', arguments: {}, status: 'running' } }`, while the
wire block `{ type: 'text', text: 'hi' }` stays a top-level `text` shape.

**Legacy shape** (`version: "0"` / absent): lenient pass-through — a block's
top-level `content`, `text`, `payload` (object, copied as-is), and `messages`
are copied to the output with no field validation. The nested-`payload` field
style belongs to this legacy shape and to the normalized output, not to v1
wire input.

## 4. Versioning & fallback semantics

1. `resolveProtocolVersion`: `"1"` → v1; absent / `null` / `"0"` → legacy;
   anything else → unknown. The parser returns `undefined` — the condition
   under which the caller falls back to the body-text heuristics — when the
   envelope is absent or not an object, the version is unknown, or `blocks`
   is not an array. The zero-valid-block case is **version-specific**: the
   **v1** parser returns `undefined` when no block survives validation, so a
   v1 envelope with only invalid blocks also falls back to the body
   heuristics. The **legacy** parser returns an empty array in that case
   instead; the array is truthy, so the caller renders no blocks and does
   **not** run the body heuristics — a legacy envelope whose `blocks` is
   empty or contains only unknown types renders as no structured blocks,
   not as a body fallback.
2. v1 normalization: absent optional fields get safe defaults (e.g. `status`
   defaults to `running`); unknown fields are stripped so the payload stays
   serializable. A block missing a required field (a `confirmation` without a
   non-empty `confirmation_id`, an `end` with an unknown `kind`, a `tool_call` without a non-empty
   `tool_name`) is **skipped, not repaired** — there is no per-block fallback
   to the body text. If any valid blocks remain, the caller renders exactly
   those and does **not** re-parse the body: e.g. a valid `text` block plus a
   `confirmation` without `confirmation_id` renders the text only, and any
   tool-guard approval text sitting in `body` produces no card.
3. Unknown block types are skipped silently; an unknown **envelope** version
   falls back wholesale. Forward-compatibility promise: a newer-version
   envelope renders under the body heuristics on an older dashboard — the
   message itself always renders; only structure is lost.

## 5. Adoption guide (runtime adapters)

1. Emit **only** what `version: "1"` defines; do not rely on extra fields
   (unknown fields are stripped, so any hidden dependency on them is lost).
2. Start with the block types closest to what the adapter already emits —
   typically `thinking`, `tool_call`, `error` (exactly the shapes the legacy
   heuristics approximate).
3. Keep each message's visible `body` human-readable: it is the fallback
   rendering (consulted only when the envelope yields zero valid blocks) and
   the human audit trail in clients that do not parse the envelope. When
   valid blocks exist the dashboard renders those and does not re-parse the
   body, so do not rely on body text to carry structure the blocks should
   carry.
4. Keep `tool_call_id` stable across revisions of the same call; keep
   `confirmation_id` stable across the request/reply pair.
5. Adoption is per-runtime and per-block-type; there is no all-or-nothing
   requirement.

### File activity

A native file write may include an optional `file_activity` object on its
`tool_call` block, for example
`{"path":"src/login.ts","workspace":"web-02","branch":"feat/login"}`.
For a multi-target call, put up to 31 more objects of the same shape in
`additional_files` on that block. Keep a single tool ID and status for all
targets. Adapters supply native mutation targets to `shared/lib/run_file_activity.py`
with the native working directory when available. Never infer writes from
shell text, a filename extension or a runtime name. Preserve a safe relative
path when no checkout is known.
Use the checkout-relative path and worktree directory name. Omit unknown
fields and use only a basename if the root cannot be established. Never put
file contents, absolute host paths, or remote URLs in this object.
For native edits, snapshot the target at tool start and keep it on the terminal revision.
For commands, an adapter may use `FileActivity.watch_output` on an isolated task
output directory. Bracket commands and native edits with `start` and `finish`
on the same per-run tracker. Only attach newly created or modified regular files
to the existing successful completion block. Resolve checkout metadata at completion.
Skip concurrent operations with ambiguous attribution, links, hidden directories,
incomplete scans and over-budget trees. This is an observation at command completion,
not keystroke progress. Do not start a poller or publish a separate event.
For truncated text writes, adapters may include `line_count` and `line_widths`
in `file_activity`. Count the lines in the replacement text (a final newline
terminates the last line). Report up to 24 leading line lengths, excluding
CRLF or LF and capped at 120 characters each. This describes the input,
independent of task, file format and language. It conveys no write progress.
The Matrix sender identifies the worker. Only a successful terminal revision
confirms the tool reported success. Branch labels do not establish ancestry.
Optional `base_branch` names the verified source branch at branch creation.
Omit it when creation evidence is unavailable. Never infer it from the default
branch or upstream. In a Matrix replacement, read the run from `m.new_content`
before falling back to the outer event.
After successful delivery of the start event, the terminal revision may carry
only the target in `arguments`. For input previews, retain the original
arguments keyed by sender, run and tool call. Never fetch a working copy for a preview.
A public command may be labeled as the command that wrote the file. A separate
successful task submission can provide a versioned, authorized artifact preview.

## References

Ask User and Tool Approval are distinct HITL contracts. Questions use the
confirmation blocks above and `com.agentteams.answer` with `kind=ask_user`;
new tool approvals use `org.agentteams.approval` and the same reply content key
with `kind=tool_approval`. See [HITL requests, replies and Turn lifecycle](runtime-approvals.md)
for exact fields, receipt states, compatibility and authorization rules.

- Field spec & parser: `agentteams-dashboard/docs/INTERFACES.md`
  (section "运行时块协议 (`org.agentteams.run` v1)"), `src/lib/a2ui/protocol.ts`.
- Tracking & alignment: agentscope-ai/AgentTeams#1312.
