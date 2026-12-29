# Chat context usage and optimization

A client queries the Controller for one joined Matrix room and one agent at a time. The Harness resolves the native session. TeamHarness and periodic usage uploads are not required.

## Client contract

Send the user's Matrix bearer token. Use full Matrix IDs, including the domain. URL-encode both query values.

| Method | Controller path | Input |
| --- | --- | --- |
| GET | `/api/v1/chat/context` | `room_id` and `agent_id` query parameters |
| POST | `/api/v1/chat/context/compact` | JSON body with `room_id` and `agent_id` |
| POST | `/api/v1/chat/context/cancel` | Same body, cancel queued work only |

Dashboard proxies these paths under `/api/agentteams/chat/context`. Apps use the Controller directly. A successful response can look like this.

```json
{"status":"ready","used_tokens":33172,"window_tokens":258400}
```

- Both caller and agent must currently belong to the room. Manager access requires an admin. Worker access follows the caller's worker scope. Worker-scoped and L3 callers can only query.
- Optional `read_only: true` also covers runtimes that cannot safely compact the session. Never enable actions on these rows.
- Counts are the last available native window sample or runtime estimate. They exclude cumulative billing totals. Missing counts mean unknown. Only `ready` requires both counts. An optional `run_id` links to the active run.
- The Controller rejects invalid requests (400), denied access (403), unknown agents (404), invalid upstream responses (502) and unreachable dependencies (503). Treat errors as unavailable and allow refresh. A timed-out POST may already have taken effect. Check status before retrying.

| Status | Action |
| --- | --- |
| ready | Show usage. Confirm before optimizing. Explain that a summary may omit details and Matrix history is retained. |
| busy | Allow queuing for the end of this turn when writable. |
| queued | Offer cancellation. Refresh while visible. |
| compacting | Disable duplicate actions. Refresh while visible. |
| failed | Offer retry when writable. |
| unsupported | Explain the capability is unsupported. |
| unavailable | No reliable sample or binding. Allow refresh. |

Put the ring on the left of the composer. For group chats, use the greatest known ratio and a people glyph. Show individual agents in the popover. The ring needs no numeric label. Use green below 50%, yellow from 50%, orange from 65% and red from 80%, with no rounding before comparison. Refresh on room display, completed replies, manual refresh and pending optimization. Do not poll idle sessions.

## Runtime contract

The Controller resolves container names or Pod IPs from trusted agent resources. The private HTTP endpoints use the same paths but accept only the room ID. The default console port is 8088. QwenPaw/CoPaw Managers use 18799. Keep these endpoints internal. The bearer credential is the hex HMAC-SHA256 of the literal `agentteams:chat-context:v1` keyed by the agent's Matrix token. The caller's token stays with the Controller and Matrix.

Only compact an unambiguous, reusable session. Serialize native writes with turns, coalesce concurrent requests, and recheck the session binding before processing a queue. Never issue a chat message to simulate a command. Do not clear a transcript as a fallback. Queues are process-local. Cancellation cannot interrupt an active compaction.

Where native events are available, report automatic optimization inside the existing Matrix `org.agentteams.run` using a `tool_call` block named `context_compaction`. Keep the same `run_id` and `tool_call_id` for running and terminal updates. Omit conversation text and summaries. Native execution owns continuation. Do not replay the user's request. Manual maintenance outside a run uses the endpoint status.

## Runtime coverage and rollout

| Harness | Boundary |
| --- | --- |
| Codex | Reads native rollout usage and compacts the bound thread through App Server. |
| Claude Code | Native session usage and compact. Existing sessions need a new completed turn for a sample. |
| DeepSeek | Native session meter and compact. Existing sessions need a new sample. Managed event-scoped deliveries are read-only. |
| QwenPaw | Native context estimate and compact command for a shared room session. Managed delivery allows inspecting the active session only. Sender-isolated groups are unsupported. Automatic folding reports the result. |
| Hermes | Native context figures and compress command for a unique room session. Managed checkpoint-backed sessions are read-only. |
| OpenClaw | Requires exact Matrix channel key, fresh counters and native Gateway support. Shared main sessions are excluded. |
| Antigravity | Read-only ACP `usage_update` sample from a completed room turn. Sessions created before the upgrade need a new sample. No manual compaction or cancellation. |
| OpenHuman | Last room usage sample only. No manual rewrite of sender sessions. |
| OpenCode, Qoder | No reusable room thread in the current bridges. Return unsupported. |

Build the Controller and supply the updated AgentTeams shared library to Harness images using `chat_context_http.py`. When publishing, update pinned Core references and Harness gitlinks to the corresponding released commits. Build and roll out those images before enabling clients. Codex and QwenPaw implement their own HTTP handlers. Check a dedicated room with GET, compact, GET until terminal, and a follow-up on the same session. Verify a second room is unchanged and a non-member is rejected.
