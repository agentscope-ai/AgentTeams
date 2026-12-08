# TaskForge frontend contract

The browser talks to the controller, never to TaskForge directly.

## Transport

- Same-origin controller HTTP API under /api/v1.
- Bearer auth follows the existing controller session/token flow.
- The controller derives signed TaskForge claims; the browser never sees the
  claims secret, the internal token, or the upstream TaskForge URL.
- Mutations should send Idempotency-Key where the controller forwards it and
  If-Match when the screen already holds a version.

## Screens

1. Task board
   - columns by task status;
   - filters: project_uid, status, subject_type/subject_id, an updated-time
     window via the before/after cursors, and page size via limit;
   - list from /api/v1/taskforge/tasks?project_uid=... (the legacy
     /api/v1/tasks route stays on the controller compatibility projection
     unless AGENTTEAMS_TASKFORGE_TASK_LIST_CUTOVER is enabled);
   - reads use the task list/query surface, not a database export.

2. Task detail
   - state, owner/team, lease holder, version;
   - timeline from the task timeline endpoint;
   - checkpoints and artifacts as separate tabs;
   - actions claim/submit/accept/reject/cancel/restore call the fixed
     controller routes and show 403/409/503 inline.

3. Approvals
   - pending list from /api/v1/approvals?subject_type=task|project&subject_id=...;
   - detail from /api/v1/approvals/{id};
   - decide through POST /api/v1/approvals/{id} with (the registered
    route; there is no :decide-suffixed external route — the gateway maps
    this resource POST to the service-side /approvals/{id}/decide):
     approver_type/approver_id/decision/comment and expect_version when known;
   - self-approval and non-pending responses are terminal (403/409), not retried;
   - after a decision, refetch the list and append the audit event.

4. Loops
   - list and detail with status, budget, iteration history;
   - read-only in the first slice.

5. Runner status
   - /api/v1/runner-modules/taskforge/status;
   - enabled/healthy/version/protocol/checked_at (version is the controller
     build version; "devel" for an unversioned build);
   - when unhealthy, disable write actions and show Retry-After guidance.

## Error handling

| Status | UI behaviour |
|---|---|
| 401 | re-authenticate |
| 403 | hide/disable the action; do not infer permissions client-side |
| 404 | resource gone; refresh the list |
| 409 | version/idempotency conflict; refetch before retry |
| 422/400 | show validation message from the response |
| 502/503 | preserve the current draft, show retry, respect Retry-After |

Never convert a 503 into a success toast. The gateway deliberately returns
503 instead of pretending a write succeeded.

## Events

The first slice polls the list/detail endpoints. If the controller exposes a
global event feed later, the frontend should consume cursor pagination
(after/before + limit), deduplicate by event id, and keep the last known cursor
in memory rather than localStorage.

## Screen map

| Route | Data | Primary actions |
|---|---|---|
| /tasks | task list, project/status filters | open, filter, refresh |
| /tasks/:id | task, timeline, checkpoints, artifacts, approvals | claim/submit/accept/reject/cancel/restore |
| /approvals | pending approvals for one subject or assignee | approve/reject |
| /approvals/:id | approval detail + audit history | decide with comment |
| /loops | loop list | open |
| /loops/:id | loop detail, occurrences, iterations | read-only first |
| /settings/runner | runner-module/taskforge/status | refresh |

## Data flow

- One page owns one primary query plus its dependent queries.
- Refetch the detail after every successful mutation; do not patch local
  state from a request body alone.
- Task timeline and audit events are append-only: keep the last id and use
  after=<id> on refresh, deduplicate by id.
- Approval decisions invalidate both the approval list and the task detail.
- A 409 means the local version is stale: keep the user's draft, refetch, and
  ask them to reapply rather than silently overwriting.

## Permission UX

- The server is the authority; the client only hides actions it knows are
  impossible from the returned role/status.
- Unknown role/action pairs default to visible-but-disabled with a tooltip,
  then let the 403 explain.
- Never render a success state after 502/503; keep the draft and offer retry.

## Failure and empty states

- 401: redirect to login, preserve the current route.
- 403: inline forbidden panel with the attempted action.
- 404: resource removed; offer back to list.
- 409: stale version/idempotency conflict; explain and refetch.
- 503: service unavailable with Retry-After seconds; writes disabled.
- Empty list: distinguish "no data" from "filtered to zero".

## Security boundaries

- Do not call /internal/v1 from the browser.
- Do not cache task/approval data in shared browser storage.
- Do not display internal upstream hosts, claims, or database identifiers.
- Project-scoped actions must still be authorized by the server; hiding a
  button is a usability choice, not an authorization control.
