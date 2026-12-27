# Voice navigation API

AgentTeams clients resolve familiar page commands locally and use `POST /api/v1/navigation/resolve` to turn a text command into a product action. The client handles speech recognition and sends the final transcript for unresolved requests. The Controller matches it to the shared action catalog and validates the result. Each client maps the action to its own navigation and uses its own visible task and assistant data to resolve the target.

See the [iOS navigation and search inventory](voice-navigation-coverage.md) for the current client coverage and example phrases.

## Navigation model

In Dashboard, open **平台助手设置 → 语音导航**. An administrator can follow the default Manager or choose an existing gateway connection and model alias. This changes intent classification for the instance. It leaves speech recognition and agent chat models unchanged.

* `GET /api/v1/navigation/model` returns `provider`, `model`, `effectiveModel` and `revision`.
* `PUT /api/v1/navigation/model` accepts the selected `provider`, `model` and the revision from the last read. Send both names as empty strings to resume following the default Manager. Reload after a 409 conflict.
* Saving a specific model checks its route and sends a short navigation test through the gateway. A failed check leaves the prior selection intact. The Controller stores the selection in the namespace ConfigMap `agentteams-navigation-model`. No credentials are copied. The next resolution uses the saved setting without restarting the service.
* Before the first save, existing deployments retain their optional environment override. Without an override, the default Manager model takes precedence over the installation default.

## Continuous speech in the message composer

Long-pressing the composer microphone uses the same voice model setting and endpoint as navigation. Send `mode: "composer"`, `page: "chat"`, the original transcript in `text` and the current execution state in `running`. Keep explicit draft commands local. The global navigation microphone continues to use `mode: "continuous"`.

Set `conversation` from the active destination. Use `task` for task rooms and workbenches, where the model should ignore unrelated conversation while accepting short feedback and relevant questions. Use `assistant` for direct assistant conversations and their topics. Greetings, everyday questions and changes of subject are valid messages there. Both modes distinguish a withdrawn request from an unfinished sentence, a correction or a request to stop work already in progress. Clients without the field use the general classifier. The field affects classification only and grants no access to a room.

The composer classifier evaluates transcript quality and intent in one request. Keep unfinished speech for the next utterance (`hold`), discard background speech and navigation (`ignore`), and ask for review on uncertain transcripts or invalid model output (`confirm`). A clear request can be sent (`send`), added to an active execution (`supplement`), or queued as a separate task (`queue`). On API failure, pause without sending. Upgrade the Controller first because older versions reject the new mode.

For Chinese composer speech, clients can include `"context":{"language":"zh","task":"产品介绍","focus":"PPT 第3页","recent":["缩短标题"]}`. Build this brief from the active room on each turn. Limit the title to 160 characters, the active location to 80, and recent messages to two short excerpts of the speaker's own sent text (80 characters each). Exclude encrypted conversations, threads and drafts. The configured voice model receives this brief alongside the transcript. The Controller keeps no conversation history.

For these requests only, an automatic delivery action may include `correctedText`. The Controller limits edits to same-sounding Chinese character substitutions and checks both versions for sensitive commands. Dotted numeric identifiers with three or more parts require review unless the exact identifier appears in the brief. If review is needed, always show the original transcript. Without a correction, use the original transcript as before.

## Request

Send JSON with the signed-in user's Matrix bearer token in `Authorization`.

```json
{
  "text": "查看这个任务的产物",
  "page": "task",
  "hasCurrentTask": true
}
```

| Field | Type | Meaning |
| --- | --- | --- |
| `text` | String, required | Final transcript or typed command. Limit it to 1–300 Unicode code points after trimming. |
| `page` | String, required | Semantic location in the product. Use `home`, `assistants`, `teams`, `workbench`, `chat`, `team`, `task`, or `artifacts`. |
| `hasCurrentTask` | Boolean, optional, defaults to `false` | The client can identify one current task. Keep that task's ID on the client and use it if the result includes `scope: "current_task"`. |

## Response

HTTP `200` returns one action. `action` is required. `target` and `scope` are optional strings and are omitted when they do not apply. Each of `target` and `scope` has at most 240 Unicode code points after trimming.

```json
{"action":"open_task_artifacts","scope":"current_task"}
```

```json
{"action":"open_task","target":"发布任务"}
```

| `action` | Product behavior | Parameters |
| --- | --- | --- |
| `open_task_board` | Open the task board. | Omit `target` and `scope`. |
| `open_task` | Open a task's details. | `target` is a task title or ID, or use `scope: "current_task"` with no `target`. |
| `open_assistant` | Open a platform or team assistant conversation. | `target` is the assistant or team name. Omit `scope`. |
| `open_artifacts` | Open the artifacts overview. | Omit `target` and `scope`. |
| `open_task_artifacts` | Open one task's artifacts. | `target` is a task title or ID, or use `scope: "current_task"` with no `target`. |
| `open_page` | Open a product page by its stable key. | `target` is one of the keys below. Omit `scope`. |
| `locate` | Find a read-only destination in the current client context. | Require a registered `scope`. Supply a nonempty `target` only for `team_tasks`, `project_tasks`, `topic`, `all_messages`, `folder`, `artifact_type`, `team_members` and `mention`. |
| `open_team` | Open a team's detail page. | `target` is the team name. Omit `scope`. |
| `open_team_chat` | Open a team's group conversation. | `target` is the team name. Omit `scope`. |
| `open_room` | Open an accessible room, its members in context, or its files. | `target` names the room. Omit it only for the active chat. Optional `scope` is `context` or `files`. Open the room itself for activity, threads, read status and pending sends. |
| `open_team_files` | Open the team's file area. | `target` is the team name. Omit `scope`. Folder requests open the corresponding file area. |
| `open_subtask` | Open a unique child within the parent task or show its topology. | `target` is the child name or ID. Supply the parent name in `scope` or omit it when `hasCurrentTask` is true. |
| `preview_file` | Open a unique file, leaving multiple matches in search results. | `target` is the filename. Supply the team name in `scope` for team files. Omit it for personal files. |
| `open_task_chat`, `open_task_source` | Open the collaboration room or the original request. | Same parameters as `open_task`. Use the explicit room relationship. If the original message is unavailable, open its source room. If the requested room is unavailable, open the task. |
| `filter_tasks` | Filter the task board. | Use `scope` of `active`, `blocked`, or `review` without a target. For `assignee` supply the owner name in `target`. Review means all visible submitted tasks. |
| `search_room`, `search_team_files` | Search a named conversation or team file area. | `scope` is the room or team name. `target` is the search text. Resolve the scope before searching and keep results inside it. |
| `open_task_view` | Open a tab within a task's details. | `scope` is `overview`, `topology`, or `events`. Use `target` for a named task or omit it when `hasCurrentTask` is true. |
| `search` | Open and populate the client's search UI. | `target` is the search text. `scope` is `tasks`, `files` for personal files, or `current_chat` for messages in the active conversation. |
| `clarify_task` | Ask which task the user wants. | Omit `target` and `scope`. |
| `clarify_assistant` | Ask which assistant or team the user wants. | Omit `target` and `scope`. |
| `unsupported` | The command does not match the Controller's action catalog. | Omit `target` and `scope`. |

The [coverage inventory](voice-navigation-coverage.md) groups the 46 location scopes. A queue request displays pending messages. Opening a new chat, reply, attachment picker or mention must never submit a message or upload a file. Only the client can extract explicit draft text from the original transcript. It must consume draft commands before navigation or continuous chat delivery.

`current_task` requires `hasCurrentTask: true`. If a command refers to the current task without one in context, the Controller returns `clarify_task`.

| `open_page.target` | Product destination |
| --- | --- |
| `home`, `assistants`, `teams`, `workbench` | Home, assistant list, teams, workbench. Task home uses `open_task_board`. |
| `recent_chat`, `archived_chats` | Resume the conversation offered on Home, or browse archived assistant conversations. Never restore or archive automatically. |
| `chat_topics`, `reminder_settings` | Show the active assistant’s conversation switcher or the panel containing reminder settings. Require an assistant conversation. |
| `files`, `account`, `archived_tasks` | Personal files, account and connections, archived task rooms |
| `inbox`, `approvals`, `reminders`, `mentions` | Pending items and reminders, pending approvals, reminders, mentions |
| `questions`, `expiring` | Pending questions and approvals with deadlines ordered earliest first, within synchronized messages |
| `unread`, `failed_messages` | Conversations with unread notifications or locally failed sends |
| `chat_tasks`, `chat_files`, `chat_context` | Tasks, files, and context of the active conversation |

For example, `{"action":"search","target":"发布","scope":"tasks"}` opens task search with the keyword populated. The client leaves the results open for the user to choose.

For request failures, the response contains a `message`. `400` means invalid input, `401` means a signed-in Human identity is required, `429` means the upstream model is rate-limited, `502` means a model request or result failed, `503` means the model service is unavailable, and `504` means the model request timed out.

## Client compatibility

- Decode `action` as a string and dispatch through a local handler. If the client has no handler for a returned action, keep the current page and show “当前版本暂不支持该项能力” or its localization. `unsupported` is a separate Controller result and means it could not match the command to its catalog.
- Resolve task and assistant references using data visible to the current user. For multiple matches, let the user choose. For a missing target, keep the current page and explain how to identify it. Use the normal resource APIs and access checks when opening the result.
- Keep action names tied to product functions. For example, `open_task_board` can select a tab on mobile and a sidebar item on desktop. A layout change updates only that client's handler.
- Add product capabilities by adding action names to the shared catalog. Document the parameters, register the action in the [Controller resolver and validation](../../agentteams-controller/internal/server/voice_navigation.go), and add a handler to each client when it supports the feature. Preserve the meaning and parameter types of existing actions. Clients use the same request and response fields as the catalog grows.
