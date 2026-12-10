# Message read status

In a managed Worker using the shared Matrix inbox, read status is established when Core durably admits the policy-accepted message. Build the receipt from the committed room and event ID. A Matrix sync response, an in-memory history buffer, and a pending write are earlier milestones. Native execution and replies are later milestones.

Where the shared inbox is unavailable, the existing native session checkpoint path provides read evidence. Both paths use the same receipt event and deterministic delivery transaction IDs.

## Audience

New messages carry `com.agentteams.read_audience` with `version: 1` and a `members` array. Each entry has `user_id`, `display_name`, and `kind` (`agent`, `human`, or unresolved `member`). Capture joined membership before sending the message. Exclude the sender when displaying the result; later joins never expand the captured audience.

Structured `m.mentions.user_ids` restricts the display to those members. No user mentions, or `m.mentions.room: true`, uses the captured room audience. Names appearing only in message text do not count as mentions. Edits retain the original audience and require confirmation of the latest edit event.

## Exact receipts

Send an ordinary Matrix event with type and relation type `com.agentteams.session_receipt`:

```json
{
  "version": 1,
  "status": "read",
  "m.relates_to": {
    "rel_type": "com.agentteams.session_receipt",
    "event_id": "$original-message-or-latest-edit"
  }
}
```

The authenticated Matrix event sender is the acknowledging member. `received` advertises support for this message while it is still unread; `read` supersedes `received` regardless of arrival order. Missing receipt evidence from an Agent produces no status or member row. Never infer Agent reads from cumulative `m.read` markers or receipt-send timestamps.

Receipts contain identifiers and status only. Like standard Matrix receipts, they are unencrypted metadata visible to room members. They are not `m.room.message` events and must not trigger Agents, appear as conversation bubbles, advance conversation read anchors, or reorder room lists. Query the same relationship type for historical hydration, including pagination.

## Managed Worker inbox

Core queues and flushes an exact read receipt after successful intake, including accepted messages retained through history recovery. Rejected messages, control and progress events, and failed intake writes do not produce an inbox read receipt. Use the existing deterministic transaction ID when retrying receipt delivery.

The Harness keeps this intake path independent from history recovery and execution dispatch. It can start another sync after committing the previous batch and waking the dispatcher. Recovery reads the durable queue and preserves per-room ordering and deduplication.

## Native session checkpoint fallback

### QwenPaw


The Matrix plugin tracks the exact event IDs included in each input: the current message, retained history actually prepended, no-text/time-debounced inputs, and send-gate retriggers. Truncated or ignored messages are not added to that list.

The AgentScope `on_reply` middleware observes `REPLY_START`, which follows input validation and append and precedes reasoning. It saves the session with a pending-receipt list in `state.middle_context.agentteams_session_receipts`, then queues delivery. A failed checkpoint omits the receipt. Inference failure after this boundary does not undo a read.

Delivery uses a deterministic Matrix transaction ID derived from room, target event, and status. Failed sends retry in the background. Startup recovers pending reads from saved session files; the delivery loop never rewrites those files. Successful delivery removes the live pending entry so the runtime's normal session save can persist its removal. Crash recovery can resend the same transaction safely.

### Other Harnesses

OpenClaw, Hermes, DeepSeek, Codex, and OpenHuman start the shared receipt worker from their Harness entrypoint. It advertises `received` using the authenticated Matrix stream and sends `read` only after observing native committed input evidence. A durable SQLite outbox retries failed deliveries using deterministic Matrix transaction IDs. The worker never reads message bodies to infer consumption and never rewrites native session files.

| Harness | Evidence that input entered its session |
| --- | --- |
| OpenClaw | Committed user transcript entries in the native SQLite store (including compressed rows), or legacy JSONL, with native `__openclaw.transport.channel` and `messageId` metadata |
| Hermes | Committed Matrix user rows and `platform_message_id` in the native session database; retained history IDs are explicitly linked to the containing input |
| DeepSeek | Native `user/message` event followed by a successful `sessions.flush`, before recording its exact source checkpoint |
| Codex | Exact turn and `userMessage` verified through `thread/read`, followed by a successful native session snapshot and journal checkpoint |
| OpenHuman | The native user input is appended, then atomically saved with its exact Matrix room/event before model execution |

In this fallback path, an in-memory queued input, incomplete file writes, failed database transactions, failed snapshots, and truncated history do not establish read status. A later inference error does not revoke a successful input checkpoint. New outbound chat messages capture their audience before their native Matrix send; edits do not recapture membership.

Older clients remain compatible and have no Agent read status until they implement this contract. Historical messages without an audience have no new member-status entry. Human members use resolved Matrix read-event positions, separated by thread; a receipt's send time is not evidence of reading a later message.

Related: [Read status protocol #1619](https://github.com/agentscope-ai/AgentTeams/issues/1619) · [Durable inbox receipts #1833](https://github.com/agentscope-ai/AgentTeams/issues/1833)
