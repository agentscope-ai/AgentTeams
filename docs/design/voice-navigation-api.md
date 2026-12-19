# Voice navigation API

All AgentTeams clients use `POST /api/v1/navigation/resolve` to turn a text command into a product action. The client handles speech recognition and sends the final transcript. The Controller matches it to the shared action catalog and validates the result. Each client maps the action to its own navigation and uses its own visible task and assistant data to resolve the target.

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
| `page` | String, required | Semantic location in the product. Use `assistants`, `teams`, `workbench`, `chat`, `team`, `task`, or `artifacts`. |
| `hasCurrentTask` | Boolean, optional, defaults to `false` | The client can identify one current task. Keep that task's ID on the client and use it if the result includes `scope: "current_task"`. |

## Response

HTTP `200` returns one action. `action` is required. `target` and `scope` are optional strings and are omitted when they do not apply. A `target` has at most 240 Unicode code points after trimming.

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
| `clarify_task` | Ask which task the user wants. | Omit `target` and `scope`. |
| `clarify_assistant` | Ask which assistant or team the user wants. | Omit `target` and `scope`. |
| `unsupported` | The command does not match the Controller's action catalog. | Omit `target` and `scope`. |

`current_task` requires `hasCurrentTask: true`. If a command refers to the current task without one in context, the Controller returns `clarify_task`.

For request failures, the response contains a `message`. `400` means invalid input, `401` means a signed-in Human identity is required, `429` means the upstream model is rate-limited, `502` means a model request or result failed, `503` means the model service is unavailable, and `504` means the model request timed out.

## Client compatibility

- Decode `action` as a string and dispatch through a local handler. If the client has no handler for a returned action, keep the current page and show “当前版本暂不支持该项能力” or its localization. `unsupported` is a separate Controller result and means it could not match the command to its catalog.
- Resolve task and assistant references using data visible to the current user. For multiple matches, let the user choose. For a missing target, keep the current page and explain how to identify it. Use the normal resource APIs and access checks when opening the result.
- Keep action names tied to product functions. For example, `open_task_board` can select a tab on mobile and a sidebar item on desktop. A layout change updates only that client's handler.
- Add product capabilities by adding action names to the shared catalog. Document the parameters, register the action in the [Controller resolver and validation](../../agentteams-controller/internal/server/voice_navigation.go), and add a handler to each client when it supports the feature. Preserve the meaning and parameter types of existing actions. Clients use the same request and response fields as the catalog grows.
