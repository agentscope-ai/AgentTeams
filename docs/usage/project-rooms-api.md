# Project rooms API (public controller surface)

Status: implemented on the 1.2.9+ stack (controller kernel + task module). This page documents the public contract for Workbench clients, browser builds on another origin, and native mobile clients.

## Endpoints

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/v1/projects/{id}/rooms` | Authoritative rooms of one project: `project_id`, `team_id`, `rooms[]` (`room_id`, `kind`, `title`) |
| `PUT` | `/api/v1/projects/{id}/rooms` | Bind one room to the project. Body requires `room_id`; `kind`/`title` are optional projections |
| `POST` | `/api/v1/projects/{id}/rooms/unbind` | Unbind a room (`room_id` required) |

`GET` responses carry an `ETag`; conditional reads with `If-None-Match` return `304`. Writes are authorized per project (`ActionUpdate`) and do not mutate on invalid input.

## Authentication

- Send `Authorization: Bearer <token>` on every request. The controller resolves the caller role and identity from the token; there is no cookie or session login on this surface.
- Status codes: `401` missing or invalid token, `403` authenticated but not allowed, `404` unknown project, `400 invalid_request` malformed body, `409` conflicting bind.
- Native mobile clients use the same Bearer flow; they never perform a CORS preflight, so no extra browser configuration is needed.

## Browser / external Workbench (CORS)

A browser page served from a different origin than the controller must be allowed explicitly:

```
AGENTTEAMS_CORS_ALLOWED_ORIGINS=https://workbench.example,https://ops.example
```

- Comma-separated exact origins, or `*` only for deliberately public deployments. Empty or unset means CORS is disabled. Same-origin pages need nothing.
- Allowed origins receive `OPTIONS` preflight `204` with `Access-Control-Allow-Methods` and `Access-Control-Allow-Headers` (echoing the requested headers; default `Authorization, Content-Type, If-Match, If-None-Match, X-Request-Id`), plus `Access-Control-Expose-Headers: ETag, X-Workflow-Source, X-Request-Id, Location` on real responses.
- CORS never bypasses authentication; it only lets the browser deliver the request and read the response. Keep the allowed list narrow and serve over HTTPS.

## Mobile / non-browser clients

- Base URL is the controller HTTP endpoint; no `/internal/v1` path (that surface is service-internal and stays unexposed).
- Keep tokens in secure storage, send them in the `Authorization` header, never in query strings or logs.
- Treat `ETag` as opaque; do not parse it.

## Change note

Before the 1.2.9+ controller the same routes were not public (internal-only endpoint returned 405). This page describes the post-cutover stack; CORS support ships with the controller change in the same stack branch.
