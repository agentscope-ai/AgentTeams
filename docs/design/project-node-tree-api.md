# Project Node Tree API (work.project_nodes)

Multi-level organizational tree under a project: subprojects, phases, modules and work packages. The `work` schema is the live project authority (D141); the node model keeps D93/D94/D112 semantics — subprojects nest, the project uid is the root scope, and children inherit the project ACL (never exceeding the parent; the MVP uses project-level ACL).

## Model

- A node is one row of `work.project_nodes` (migration `0060-project-nodes.sql`): `node_id` (CHAR(26), primary key, service-generated), `project_uid`, `parent_node_id` (nullable — NULL means the node hangs directly off the project root), `node_kind` (default `subproject`, ≤32 chars), `name` (≤255 runes), `path` (slash-joined id chain from the first root-level node down to this node; top-level nodes have `path = node_id`), `metadata_json` (free-form pass-through, not validated), `created_at` / `updated_at`.
- Nesting is depth-bounded by `projectNodeMaxDepth = 16` (the parent path must contain fewer than 16 separators).
- A node is a pure organizational label: it owns no tasks, no workflow instances and no rooms, and no table in the service references `project_nodes` today.

## Endpoints (service, task module)

`{prefix}` is the task module route prefix.

### `GET {prefix}/projects/{uid}/nodes`

Returns the whole project tree in `path` order (stable for UI tree rendering).

- `200`: `{"project_id": "<uid>", "nodes": [ProjectNode, ...]}`
- `404`: unknown project — or a project the caller may not read (W4 hiding contract, see Authorization below).

### `POST {prefix}/projects/{uid}/nodes`

Body: `{"name": string (required, max 255 runes), "node_kind": string (max 32, default "subproject"), "parent_node_id": string (optional), "metadata_json": any (optional)}`.

- `201`: `{"node": ProjectNode}`
- `400` `invalid_request`: empty/over-long name; over-long kind; parent not found; parent belongs to another project; depth limit exceeded.
- `403` `forbidden`: caller lacks project write access.
- `404`: unknown project.

### `DELETE {prefix}/projects/{uid}/nodes/{nodeId}?recursive=1`

- `200`: `{"deleted": true, "node_id": "<id>", "count": <rows removed>}`
- `400` `invalid_request`: non-recursive delete of a node that still has children ("delete children first or use recursive").
- `403` `forbidden`: caller lacks project write access.
- `404`: unknown project or unknown node.

`recursive` accepts `1` or `true`.

## Authorization contract (node-level ACL closure)

Nodes carry **no per-node ACL rows**. Authorization is evaluated on the *project* ACL for all three endpoints — this is the documented MVP semantics (recorded in the migration 0060 header: "inherit the project ACL; MVP uses project-level ACL"):

- **Read** (`GET /nodes`): `ACL.Authorize(project, caller, write=false)` with the W4 hiding contract — a denied read is returned as `404 not_found`, indistinguishable from a project that does not exist.
- **Write** (`POST /nodes`, `DELETE /nodes/{nodeId}`): `ACL.Authorize(project, caller, write=true)`; a denial is `403 forbidden`.
- **Cross-project node access is structurally impossible**: every node statement is scoped by `(project_uid, node_id)`, and parent validation rejects parents from another project. A node id from another project used under a projects endpoint of this project resolves to `404`.
- Per-node permission differentiation (for example a phase readable by a subset of the project readers) is a future extension, not an MVP gap: the design decision is inheritance.

## `workflow_instances.scope_node_id` — reserved semantics

Migration `0014-workflow-instances.sql` created `scope_node_id CHAR(26) NULL` on `workflow_instances`. **No producer and no consumer exist**: nothing ever writes the column and nothing reads it, so it is always `NULL`. The reserved meaning is "the project node within whose scope this instance was created". It is deliberately unwired today — treat it as NULL-only. It becomes load-bearing when an instance-creation API gains a node context (follow-up, see Out of scope).

## Deletion cascade policy (closure)

- **Non-recursive delete** removes a leaf only. It is one conditional `DELETE ... LEFT JOIN` statement that fails (0 rows) when any child exists, so a concurrent child insert cannot slip between a check and the write.
- **Recursive delete** removes the node plus its whole subtree with `path LIKE CONCAT(<node_path>, ...)` scoped to the same project, in one statement.
- Deleting a node **never** deletes tasks, workflow instances/nodes/events, project rooms or ACL rows. Nodes own nothing, so no other table can be orphaned by a node delete (with `scope_node_id` always `NULL`, even the reserved column cannot dangle).
- Projects themselves are **non-deletable** through the service (there is no `DELETE /projects/{uid}` route), so project-scope cleanup of node rows does not exist and is not needed.

## Out of scope (future, not MVP debt)

- Per-node ACL rows (node-scoped read/write differentiation).
- Node-scoped workflow instances: a producer for `scope_node_id` on instance creation.
- Rename / move operations (the supported flow is delete + recreate).
- Validation of `metadata_json` (it is an unvalidated pass-through today).
