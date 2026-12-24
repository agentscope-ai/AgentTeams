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

## Team avatars

A Team used to reuse its Leader's Worker avatar. A Team now owns its own image
under `agentteams-config/avatars/teams/<team-name>`, with the same
ETag/`If-None-Match` contract and write policy (Controller admin, or an L2
human whose `accessibleTeams` include the Team; reads follow the Team read
scope; out-of-scope Teams are hidden as 404).

Team avatars are mirrored to Matrix as well: after the bytes are stored, the
Controller uploads the same image to Matrix media with the Controller admin
identity and writes the returned `mxc://` URI into the Team main room's
`m.room.avatar` state event (`state_key` = empty string). Only the Team main
room (`status.teamRoomID`) is updated — the Leader's personal avatar, direct
rooms and task rooms keep their own state.

```json
// PUT /api/v1/teams/{name}/avatar response
{
  "ok": true,
  "avatarUrl": "/api/v1/teams/<team>/avatar?v=<sha256>",
  "version": "<sha256>",
  "matrixSynced": true,
  "contentType": "image/png",
  "size": 1234
}
```

`DELETE /api/v1/teams/{name}/avatar` removes the stored image and resets the
Team main room avatar: the Controller writes an empty `m.room.avatar` content
(`{}`) so Matrix clients fall back to the default room avatar. It is
idempotent and reports the Matrix result in the body:

```json
{ "ok": true, "matrixSynced": true }
```

When the Team has no main room, the admin identity is unavailable, the media
upload is rejected, or the state write is refused, the image is still stored
and the response carries `matrixSynced: false` plus a non-empty `matrixError`
(PUT) / and the same fields on DELETE; clients show the shared image from the
Controller and can retry.

## Manager avatars

Manager avatars follow the same shared-OSS/ETag contract
(`/api/v1/managers/{name}/avatar`, `agentteams-config/avatars/managers/<name>`,
admin-only writes). They are not mirrored to a Matrix profile in this
increment.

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

- Manager Matrix profile mirroring (Manager avatars are shared storage only so
  far).
- Server-side preset catalog or preset-id uploads. Clients upload the preset
  image bytes; the shared store records the result.
- Image resizing; 256×256 Dashboard presets are accepted as-is and the
  Controller stores the uploaded bytes unchanged.
- Worker profile deletion: `DELETE /api/v1/workers/{name}/avatar` removes the
  stored image but does not clear the Matrix profile avatar (the profile
  pointer is managed by the harness). Team reset clears the Team main room
  `m.room.avatar` state, as described above.
