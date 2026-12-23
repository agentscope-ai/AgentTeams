# Shared Worker avatars

Worker avatars used to live only in the Dashboard's local config directory
(`avatars/sha256("agent:<name>").png`). That kept the image invisible to the
workbench and to Matrix clients, and made separate Dashboard replicas disagree.

The Controller now owns the selected Worker avatar and mirrors it to the
Worker's Matrix profile.

## API

All endpoints require the normal Controller bearer authentication.

### `GET /api/v1/workers/{name}/avatar`

Returns the stored image bytes with the detected `image/png`, `image/jpeg`,
`image/gif` or `image/webp` content type.

- `200` + `Content-Type` + `ETag` when a custom avatar exists.
- `304` when `If-None-Match` matches the current sha256 ETag.
- `404` when the Worker has no custom avatar (`avatar not set`) or when a
  scoped reader cannot read that Worker. This matches `GET /api/v1/workers/{name}`:
  team-leader/L2 callers see out-of-scope workers as not found.
- `401` / `403` / `5xx` follow the existing Controller conventions.

### `PUT /api/v1/workers/{name}/avatar`

The body is the raw image (not multipart, not base64 JSON). PNG, JPEG, GIF and
WebP are accepted by magic-byte validation; the upload size limit is 2 MiB.

- Platform/L1 admins (`RoleAdmin`) may change any Worker. L2 humans may change
  a Worker only when it is a member of one of their accessible teams (the same
  scope as `UpdateWorker`; out-of-scope Workers are hidden as 404). Team
  leaders, Workers and read-only L3 humans cannot write.
- A human may always change their own Matrix avatar through the existing
  Matrix profile endpoint; this Worker avatar endpoint is not involved.
- The image is stored under
  `agentteams-config/avatars/workers/<worker-name>` in the shared OSS bucket.
  Any Controller replica can therefore serve it after the write.
- After a successful store the Controller uploads the same bytes to the
  homeserver with the Worker's own Matrix access token and sets
  `/_matrix/client/v3/profile/<worker-mxid>/avatar_url`. The response reports
  the mirror result:

```json
{
  "ok": true,
  "avatarUrl": "/api/v1/workers/worker-a/avatar?v=<sha256>",
  "version": "<sha256>",
  "matrixSynced": true,
  "contentType": "image/png",
  "size": 1234
}
```

If Matrix credentials are unavailable, the Worker has no `matrixUserID`, the
homeserver is unreachable, or the profile update is rejected, the image is
still stored and the request returns `200` with `matrixSynced: false` and a
non-empty `matrixError`. Clients should display the stored image from the
Controller endpoint and surface the mirror warning. Re-uploading retries the
mirror.

## Why Controller + Matrix profile

- OSS gives all Dashboard/workbench replicas one source of truth; the
  Controller API is the read/write surface.
- Matrix profile mirroring (phase B) lets Element and other Matrix clients
  show the same Worker avatar. The workbench already renders Matrix member
  avatars, so it benefits once the next sync cycle observes the profile.
- The Worker's own access token is used for the media upload + profile update;
  the Controller does not need to impersonate the Worker via appservice for
  this path.

## Out of scope (first increment)

- Manager avatars (same API shape can be added when the Dashboard exposes the
  control).
- Server-side preset catalog or preset-id uploads. Clients upload the preset
  image bytes; the shared store records the result.
- Avatar deletion/reset. The stored image can be replaced, not removed.
- Image resizing; 256×256 Dashboard presets are accepted as-is and the
  Controller stores the uploaded bytes unchanged.
