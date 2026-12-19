# Knowledge navigation hierarchy API

`GET /api/v1/knowledge/hierarchy` is a controller-owned, read-only endpoint
that returns the resource relationship tree used by the knowledge-base
navigation. The BFF passes it through (with a short cache) and the UI merges
it with `GET /api/v1/knowledge/scopes` to resolve indexed/stale/empty scopes.

The endpoint is deliberately **not** part of the TaskForge gateway and the
knowledge service does not own CRD relationships.

## Response

One JSON document contains the tree rooted at each supported entry point:

```json
{
  "humans": [
    {
      "id": "alice",
      "kind": "human",
      "label": "Alice",
      "scopeId": "human:alice",
      "dataPlane": "pc",
      "aggregatable": false,
      "accessibleTeams": ["deepteam"],
      "children": [
        {
          "id": "deepteam",
          "kind": "team",
          "label": "deepteam",
          "scopeId": "team:deepteam",
          "dataPlane": "pc",
          "aggregatable": true,
          "children": [
            {
              "id": "p1",
              "kind": "project",
              "label": "Project One",
              "scopeId": "project:p1",
              "teamId": "deepteam",
              "dataPlane": "pc",
              "aggregatable": true,
              "children": [
                {
                  "id": "n1",
                  "kind": "project_node",
                  "label": "Phase 1",
                  "nodeType": "phase",
                  "scopeId": null,
                  "dataPlane": "pc",
                  "aggregatable": false,
                  "children": []
                },
                {
                  "id": "w1",
                  "kind": "agent",
                  "label": "W1",
                  "scopeId": "agent:w1",
                  "role": "worker",
                  "dataPlane": "reme",
                  "aggregatable": true,
                  "children": []
                }
              ]
            }
          ]
        }
      ]
    }
  ],
  "teams": [],
  "projects": [],
  "projectNodesAvailable": true
}
```

`humans`, `teams` and `projects` are all present in the single response; each
contains the full subtree for that root kind so the UI can start from any
entry (person, team, or project) without another request. Empty collections
serialize as `[]`, never `null`. `children` is also always an array.

### Node fields

| Field | Meaning |
|---|---|
| `id` | Resource id within its kind: Human/Team/Worker CR name, project id, or service `node_id` for `project_node`. |
| `kind` | `human`, `team`, `project`, `project_node`, or `agent`. |
| `label` | Display label: human display name, team effective name, project title, worker effective name, or project-node name. |
| `scopeId` | KB scope id: `human:<id>`, `team:<id>`, `project:<uid>`, `agent:<name>`; `null` for `project_node` (display-only, no KB scope). |
| `dataPlane` | `pc` for human/team/project/project-node nodes, `reme` for agents. |
| `aggregatable` | `true` for team/project/agent nodes and their subtrees; `false` for human and project-node nodes. See “Aggregation”. |
| `children` | Ordered child nodes; mixed kinds are distinguished by `kind`. |
| `accessibleTeams` | Human nodes only: visible team ids, matching the team children. |
| `teamId` | Project nodes only: owning team id recorded on the project metadata (may be the effective storage name). |
| `nodeType` | Project-node nodes only: service `node_kind` (`subproject`, `phase`, `module`, ...). |
| `role` | Agent nodes only: `team_leader` or `worker` from the Team worker-member reference. |

The endpoint deliberately does **not** query or return `indexed_at` and does
not fabricate a scope row. Missing/dangling references (for example a Team
`workerMember` whose Worker CR no longer exists) are omitted instead of
becoming nodes with invented scope ids.

## Permissions

The route uses the existing `knowledge` read authorization (all authenticated
roles can call it); the handler applies the same team/worker visibility
helpers as the human/team/worker/project endpoints:

| Caller | Visible roots and children |
|---|---|
| L1 (`admin` / `manager`) | All humans, teams, projects, agents, and project nodes. |
| L2 human | Own human node only; teams in the resolved `accessibleTeams` set (Human CR `accessibleTeams` plus teams where the human is admin/human member); their projects and team-member agents. |
| Team leader | Own team only, with that team's projects and agents. |
| Worker | Own team only, with that team's projects and agents. |
| L3 (worker-scoped) human | Own human node only; no team/project roots (direct `accessibleWorkers` are not represented in this v1 tree). |

Non-visible resources are omitted entirely. Team/project loading uses the same
accessible-prefix boundary as `GET /api/v1/projects`; projects are read from
the controller's project metadata scan. Project-node reads additionally carry
the caller's TaskForge claims so the service project ACL remains the authority
for node content (a denied read degrades to no service nodes, not to a
fabricated subtree).

Node visibility is a resource-relationship view. The knowledge service's
scope ACL still gates the actual KB reads; in particular, the current
knowledge ACL allows L2 humans to read their own human/accessible team and
project scopes but not agent scopes. The UI must intersect this tree with the
`/knowledge/scopes` result before opening/aggregating a scope.

## Aggregation

Aggregation is a UI/BFF operation over the KB scopes represented by a
selected node and its descendants:

- **Not allowed:** the human layer. Do not aggregate multiple humans (or a
  human node's subtree) into one query; `aggregatable: false` marks human
  nodes. The human's own scope may still be viewed/selected individually and
  the UI may drill into its teams, where aggregation is allowed.
- **Allowed:** team, project, and agent nodes and their subtrees. The input
  set is the KB scope of the selected node plus the KB scopes of its
  descendants (`team` scope + project/agent scopes under the team, `project`
  scope + associated agent scopes, or a single agent scope), filtered by the
  scopes catalog and data plane. `project_node` nodes contribute no scope.

## Data sources and gaps

- Humans, Teams and Workers are read from the controller's CR client
  (one List each; L2 human lookup is a Get of the caller's own human).
- Projects come from project metadata under the same team/effective-team
  prefixes as `GET /api/v1/projects`; the project-meta scan is shared with
  that handler (bounded concurrent object reads, one per project).
- Project nodes come from the task service's `work.project_nodes` tree via
  `GET /internal/v1/projects/{uid}/nodes` (the controller's TaskForge client),
  one call per distinct project with bounded concurrency (8). When no
  TaskForge client is configured, `projectNodesAvailable` is `false` and
  projects still return with their agent children. Per-project read failures
  degrade to an empty service-node list and add one entry to `warnings`; the
  tree itself remains available.
- Project list visibility here follows the controller's team-scoped project
  metadata visibility. Direct project-ACL membership outside a caller's
  accessible teams is not added as an extra tree relation; project-node
  content is still ACL-gated by the service.
- Service-only projects that exist only in the task service database (never
  mirrored to project metadata) are not listed by this v1 endpoint.
- L3 direct worker assignments are not represented in the tree yet.
