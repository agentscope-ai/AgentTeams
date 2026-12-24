# Project organization (workbench groups) API

Status: service DB-backed, per-human workbench organization. The work schema
is the authority for project groups, assignment overrides, archive, sort mode,
the global custom order and per-group order.

## Storage

- `work.project_org_state(owner_type, owner_id, version, sort_mode,
  custom_order_json, group_orders_json, created_at, updated_at)` — one row per
  owner; missing row is the empty version-0 document (`sort=recent`).
- `work.project_org_groups(owner_type, owner_id, group_id, name, pinned,
  sort_order, created_at, updated_at)` — unique `(owner_type, owner_id,
  group_id)` and unique `(owner_type, owner_id, name)`.
- `work.project_org_items(owner_type, owner_id, project_uid, group_override,
  group_id, archived, created_at, updated_at)` — one row per project the owner
  has an override and/or archive flag for. `group_override=1` with
  `group_id=NULL` is the explicit ungrouped assignment; `group_override=0`
  means no assignment override is stored.

Migration `0063-project-org.sql` is forward-only, MySQL 8 / seekdb compatible
and adds no cross-schema FK. `owner_type` is currently always `human`.

## Owner

The owner comes only from the signed claims:

- `ActorType=="human"`, or
- `ActorType=="system"` with the privileged-human attestation
  (`X-Atf-Human: 1`; the controller derives this for L1 human admins).

Every other actor gets `403 forbidden`; the body, path, team and
`on_behalf_of` never select an owner. The actor id is canonicalized to the
stable `human_uid` through the resources Human projection when available
(matching username or human_uid), falling back to the claim id.

The controller independently restricts the route to the `project-org` resource
kind: admin and L2 human may GET/PUT, while manager, team-leader, worker,
external agent and the worker-scoped L3 human are denied before forwarding.

## API

- Service internal: `GET /internal/v1/project-org`,
  `PUT /internal/v1/project-org`.
- Controller external: `GET /api/v1/project-org`,
  `PUT /api/v1/project-org` (generic gateway forward).

GET returns `ETag: org-<version>` and:

```json
{
  "version": 3,
  "etag": "org-3",
  "groups": [{"id": "g-abc", "name": "work", "pinned": true, "sort_order": 0}],
  "assignments": {"01ABC...": "g-abc", "01DEF...": ""},
  "archived": ["01DEF..."],
  "sort": "recent|name|custom",
  "custom_order": ["01ABC..."],
  "group_orders": {"g-abc": ["01ABC..."], "__src:cron": ["..."], "__none__": ["..."]}
}
```

An `assignments` value of `""` is an explicit ungrouped choice and is
distinct from the project being absent from `assignments`. The pseudo buckets
`__src:*` and `__none__` are valid only as `group_orders` keys, never as a
project uid in any other field.

PUT is a full replace of the document body, which contains only `groups`,
`assignments`, `archived`, `sort`, `custom_order` and `group_orders` (not
`version`/`etag`; unknown fields are `400 invalid_request`). It must carry
`If-Match: org-<version>`:

- missing header -> `428 precondition_required`;
- stale ETag -> `409 conflict_version` with the current `ETag` header;
- matching ETag -> one transaction locks the state row `FOR UPDATE`, bumps
  `version` by one and replaces groups/items, then returns the same document
  shape with the new `ETag`.

ETag comparison tolerates a `W/` prefix and surrounding quotes. The request
body stays within the task module's 1 MiB cap.

### Validation

Limits: at most 500 groups, group name at most 255 characters and non-empty,
group id at most 64 characters and non-empty (unique per owner), at most 5000
project reference entries across `assignments`, `archived`, `custom_order` and
`group_orders`, and each project uid must be 1-26 characters. `sort` is
`recent`, `name` or `custom` (empty defaults to `recent`).

Duplicate group names (case-insensitive) or duplicate group ids are
`400 invalid_request`; this is enforced before and, for database-collation
collisions, during the group insert.

### Visibility

GET keeps only project references visible to the caller: all projects for the
system admin, otherwise the union of direct `project_members` rows (human
username/human_uid aliases expanded) and `project_teams` grants (team
uid/slug aliases expanded), with no status or result-limit filter. Invisible
projects are dropped from `assignments`, `archived`, `custom_order` and the
lists inside `group_orders`; the `group_orders` bucket keys (including
`__src:*` and `__none__`) remain even when the filtered list is empty.

PUT rejects any body reference to an invisible or nonexistent project with
the ACL-hidden public `404 not_found` (no partial write). Because PUT is a
full replace, a caller can only persist references among the projects visible
to that caller.
