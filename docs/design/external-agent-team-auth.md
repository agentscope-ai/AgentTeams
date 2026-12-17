# External agent roles: owner-bound secretary vs team-owned worker (#1681)

Status: implemented controller + TaskForge core (PR #1811, base `feat/plugins-other`).

This record is the repository-side decision ADR for externally managed
agents. An external agent is **not** a container and **not** a platform Worker,
but it is a first-class platform identity that speaks the same Team/Task
protocol. It has one of two **roles**, and the role decides where its authority
comes from:

- **`assistant`** — the owner Human's **secretary**. It follows a person
  (`ownerHuman`), not a Team.
- **`worker`** — an external **worker**. It follows a Team
  (`spec.team`), and the Team follows its humans.

Both roles are worker-capable execution identities. They never approve/review,
never manage members/credentials and can never approve their own work.

## Decided identity model

An externally managed agent is an **independent agent** with its own Matrix
identity (MXID), created and owned through the controller:

- `ExternalAgent.spec.role` is **required at creation** through the controller
  API (`POST /api/v1/agents`) and must be `worker` or `assistant`; there is no
  default role. Legacy CRs with an empty role keep the worker interpretation
  (`EffectiveRole()`), but no creation path defaults it. The workbench plugin
  must make the operator choose a role before joining.
- `ExternalAgent.spec.ownerHuman` is:
  - **required for an assistant** and must reference an L1 admin or L2 team
    Human (L3 worker-scoped humans cannot own one). Its current accessible
    teams (Human CR `accessibleTeams` plus Team `humanMembers`/admin entries)
    are the assistant's authority source;
  - **optional for a worker**, retained only as registrant/audit metadata. It
    is never a permission source: a worker gets no teams, projects or tasks
    from `ownerHuman`.
- `ExternalAgent.spec.team` is:
  - **required for a worker** and is the worker's authoritative Team pointer.
    The worker must also be listed in that Team's
    `spec.externalAgentMembers` roster. The Team must have a human anchor:
    `Team.spec.admin` or at least one `Team.spec.humanMembers` entry. The
    roster and the pointer must agree; the Team reconciler and API validation
    only treat a worker as a member when both do;
  - an optional legacy room hint for an assistant and is ignored for scope.
- `ExternalAgent.spec.delegatedTeams` only narrows an **assistant's** inherited
  owner team scope. Empty inherits all of the owner's current accessible
  teams. Effective scope is always intersected with the owner's **current**
  accessible teams (fail closed when the owner loses a team). It never
  narrows or expands a worker's team scope.
- The agent's platform credentials stay separate from the human's: the opaque
  binding token (`bt-…`) is a platform API bearer, while the Matrix access
  token is only the channel identity. Neither token is substituted for the
  other.
- Both roles authenticate to the same `RoleExternalAgent` platform identity
  with no human permission level. The role decides the authority source and
  assignment rules, never human/admin/approval authority.
- `on_behalf_of` is audit attribution only. It never turns the agent into the
  human owner and never grants the owner's admin/approval rights or team ACL.
  An assistant's owner-based project inheritance uses a **separately signed**
  owner identity claim (`X-Atf-Owner-Human`), never `on_behalf_of`.

The first local-harness adapter (the workbench plugin) is outside the
controller core; the controller contains no harness-specific branches.

## Authentication and authorization

`ExternalAgentTokenAuthenticator` validates `bt-…` tokens against the
ExternalAgent binding state (bound, not revoked/deleted, not expired) and
resolves the caller live on every request:

- **assistant**: resolves the owner Human and the owner's current team scope,
  narrowed by `delegatedTeams`. The identity carries `OwnerHuman` and
  `OnBehalfOf` = owner, the signed team set (`Teams`), the voice slot, and no
  human permission level.
- **worker**: resolves the authoritative Team (exists, still lists the worker
  in `externalAgentMembers`, has a human anchor). The identity carries the
  Team as its `Teams` set, no `OwnerHuman`, and `OnBehalfOf` = the Team for
  audit (the team → human chain lives on the Team CR). An invalid pointer,
  missing roster entry, revoked Team or Team without humans fails closed.

The composite order is K8s SA token → ExternalAgent binding token → Matrix
whoami. The binding-token path never falls through to Worker enrichment, so
an agent name collision cannot borrow Worker/team-leader authority.

`RoleExternalAgent` has an explicit default-deny matrix, worker-capable for
task execution. The role changes the authority source and assignment rules;
the hard limits are identical for both roles:

| Surface | External assistant (secretary) | External worker |
| --- | --- | --- |
| Team / project / task reads | allowed inside the owner-derived effective team scope; handlers filter and hide out-of-scope records | allowed inside the authoritative Team scope (project ACL still applies); handlers filter and hide out-of-scope records |
| Task create/update/progress/claim/submit/block | allowed through TaskForge in the effective team scope, execution actions only on its own/assigned tasks | same, in the worker's Team scope |
| Task assignment/reassignment | owner H or Leaders of H's current teams | Leader of the worker's own Team only |
| Task approval/review/complete/restore/cancel/reopen | denied | denied |
| Worker/Team/Human/external-agent management | denied | denied |
| Credentials, STS, gateway, skill publish, runtime config/tools | denied | denied |
| Audit, Manager, runner-module, loops/checkpoints | denied | denied |
| Other teams | denied (effective team scope and handler hiding) | denied (team scope and handler hiding) |

No per-user Manager is created. **"L2 as Manager" remains undefined** for
this feature and must not be implemented by granting `RoleManager` to L2
humans or to an assistant. L2 humans keep their existing team-scoped
`RoleHuman` matrix.

The assistant role does not make human decisions. Human approvals, attention
resolution, approval records, ownership/admin operations and credential
management remain human (or existing Admin/Manager) actions.

### Project access "follows the person" (G1)

For an **assistant**, the TaskForge service evaluates project access as:

1. the agent's own grants (`work.project_members` row of the agent, if any,
   plus the signed effective team set's `project_teams` grants); then
2. the **owner's** access to the same project: the owner's direct
   `work.project_members` row plus the owner's team `project_teams` grants;
3. `max(own, owner)`, capped at **write**. Owner/admin/reviewer all map to
   contributor (write, no review/approval), contributor → contributor,
   reader → reader, none → none. The result is never admin, reviewer or
   approval authority.

The owner identity used for this evaluation is the controller-signed
`OwnerHuman` claim on the TaskForge claims (`X-Atf-Owner-Human`, a canonical
signed line distinct from `OnBehalfOf`). It is emitted only for assistant
external callers; worker external callers never carry it and inherit nothing
from their optional registrant. `on_behalf_of` remains audit-only and is never
consulted for ACL. Project lists, project detail/rooms reads and task ACLs all
use the same evaluation (`Evaluate`; `ListProjectsForCaller` includes the
signed owner's direct member rows), so visibility and write access have one
source.

### Project-room invitations (G2)

`ProjectRoomInviteSyncer` (the existing controller → service direct-human
project room invitation loop) now also invites bound external agents:

- the service's internal `GET /internal/v1/projects/room-access` returns each
  active primary project room with its `project_members` and `project_teams`
  identities (plus their username/team-slug aliases);
- the controller maps those grants to agent scope:
  - assistant: the owner's direct member row, the agent's own direct row, or
    a `project_teams` grant of a team in the owner-derived effective scope;
  - worker: the agent's own direct row or a `project_teams` grant of its
    authoritative Team; the optional `ownerHuman` never matches;
- invites are idempotent and retried each cycle like the human path. Room
  access removal for a revoked/lost-scope agent relies on Matrix room
  administration (the invite loop is one-way, matching the human path).

## Team ownership: roster, assignment and authority

### Assistants: owner-bound (Team CR membership optional)

- Scope = owner H's current accessible teams ∩ `delegatedTeams` (real-time,
  fail closed). `spec.team` is only a legacy hint.
- `Team.spec.externalAgentMembers` is optional display/roster metadata. An
  explicit assistant entry is valid only while H currently belongs to the
  Team; removing the roster entry does not revoke the assistant, and losing
  H's team membership does.
- Who may assign/instruct: H directly, or a Leader of a team H currently
  belongs to (restricted to that leader's own team and the effective scope).
- `Team.status.members`, the Team runtime roster and the TaskForge eligible
  assignee list include owner-team assistants and hide them from other teams.

### Workers: team-owned (roster is authoritative)

- Scope = the authoritative `spec.team`. The Team must list the worker in
  `spec.externalAgentMembers` and must have an admin or human member.
- The TeamReconciler invites bound workers listed in its roster to the Team
  room and kicks workers removed from the roster, pointing at another Team,
  unbound, revoked, expired, or whose Team lost its human anchor. The roster
  drives both eligibility and room membership.
- Who may assign/instruct: only the Leader of the worker's own Team, under
  the normal team rules. `ownerHuman` never grants assignment authority.
- A worker that is not in the Team roster (or whose Team has no humans) is
  rejected at API creation, excluded from Team membership and assignee
  lists, and denied assignment/execution claims.
- `ExternalAgent.spec.team` must name the same Team as the roster entry that
  lists it; stale or mismatched entries are not treated as membership.

Enforcement is server-side (not UI-only) in the authenticator,
`externalAgentAssignableBy` (plan validation, task meta commits, TaskForge
assignment gateway), the TeamReconciler, and the signed team set plus project
ACL in the TaskForge service.

## Rooms

The agent must join the relevant rooms to receive instructions and
collaborate; **room membership is required**, while Team CR membership is
required only for workers:

- on exchange the agent joins the Team rooms of its role-derived scope: the
  assistant's owner-derived teams, or the worker's authoritative Team;
- the TeamReconciler invites bound owner-team assistants to Team rooms and
  kicks them when the owner loses the Team, they are unbound/revoked/expired;
  for workers it invites/kicks strictly by the authoritative roster;
- project rooms receive external agents through the project-room invite sync
  (G2) based on the same role/ACL rules as project access (G1);
- the task-plan room flow invites ExternalAgent assignees (validated through
  the same role-specific authority) into the Task room, records them in
  `room.meta.externalMembers`, and keeps assignment delivery pending until
  the agent accepts the invite with its own Matrix token (the controller
  never holds or uses the agent's Matrix access token);
- the worker's own runtime accepts room invites over Matrix.

## Task execution and attribution

- Tasks remain project-scoped. External worker-capable assignees use the
  explicit assignee type `external` (controller plan nodes carry
  `assignee_type: external`; the R1 task-state creator preserves it).
- TaskForge claims carry `ActorType=external`, `ActorID=<agent>`,
  `Human=false`, the signed effective team set (`Teams`), and the
  role-specific attribution:
  - assistant: `OnBehalfOf=<owner H>` and the separately signed
    `OwnerHuman=<owner H>` used for project inheritance;
  - worker: `OnBehalfOf=<authoritative team>` and no signed owner;
  every non-external claim stays byte-identical.
- Execution: the agent may `claim`/`start`, report `progress`, `block` and
  `submit` tasks assigned to it (or unassigned tasks it created), and may not
  touch another assignee's task. Controller legacy task-meta updates are
  likewise restricted to its own assigned task and worker status lanes.
  `begin/claim, progress, submit` are therefore available through the
  TaskForge service path (and legacy task-meta execution lanes).
- Approval/review/complete/restore/cancel/reopen and assignment/reassignment
  are denied both in the controller authorizer and in the service.
- Acceptance rules for tasks assigned to an external agent:
  - a team task assigned by a Leader is accepted/rejected/closed by that
    same Leader (controller `ReviewTask` resolves the external assignee and
    keeps the assigning Leader independent; service accepts from the
    notification/creator provenance);
  - a task the owner Human assigned directly (human creator row) is accepted
    by the owner Human; L1 owners carry the signed human attestation;
  - **never self-approval**: the external assignee (and aliases/on_behalf_of)
    can never accept/reject/complete/restore its own task; unknown provenance
    fails closed.
- Task events/audit keep both actor (`external:<agent>`) and `on_behalf_of`
  (owner for an assistant, Team for a worker); no new user-owner column or
  parallel task store.

## Unbind / revoke

- The binding token is validated live (no token cache): unbound, revoked,
  expired, deleted or unknown tokens fail immediately.
- Assignment eligibility and effective team scope are recomputed from live
  role state: for an assistant, revoke/unbind or owner team loss removes
  eligibility immediately; for a worker, revoke/unbind, removal from the Team
  roster, a Team change, or loss of the Team's human anchor does.
- Team room access is removed by the Team reconciler and by the unbind/revoke
  Matrix revocation. Before revoking Matrix credentials the handler also
  discovers task rooms of non-terminal tasks assigned to the agent and kicks
  it from those rooms (where best-effort task state/Matrix mechanics allow).
- In-flight tasks assigned to the agent are flagged with
  `assignee_invalidated` (`agent`, `owner`, `reason`, `at`) through the task
  state backend; reassignment/pause remains an owner/Leader action. Assignment
  notification delivery also re-checks eligibility and stays pending/stopped
  instead of delivering to a revoked identity.

## Deferred / limits

- Legacy controller **managed-worker** execution recovery endpoints
  (`/tasks/{id}/execution`, `BeginTask`/`SubmitTask` requiring a managed
  Worker backend instance) remain worker-backend-only. External execution
  uses the TaskForge service `claim/start`, `progress`, `submit` path.
- Project-room invitations are one-way (invite) like the existing human path;
  removing an external agent from project rooms after scope loss is not yet
  automated by the controller (team/task rooms are).
- L2-as-Manager semantics (no `RoleManager` grant; no per-user Manager).
- Full `requester/owner=human` denormalization on the TaskForge task row
  (owner remains in `on_behalf_of` events/audit).
- Legacy controller main-task plan assignment for managed Workers is
  unchanged; external assignment uses the new external resolver.
- ExternalAgent deletion finalizer/controller cleanup.
- Harness-specific plugin contract/UI and live local QwenPaw E2E remain in
  the adapter repo / live environment.

## Rollout notes

- The signed `OwnerHuman` claim is an extra canonical line appended only when
  non-empty. Claims without it (all non-assistant identities and every older
  claim) keep their previous canonical bytes and signatures. The **service**
  must be upgraded before the **controller** starts emitting the owner line
  for assistant external claims; an older service would reject those
  signatures. A new service accepts both old and new claims.
- Role validation is enforced at the controller API and worker/roster rules
  are enforced at Team reconcile/authorization time. Legacy ExternalAgent CRs
  with an empty role continue to resolve as worker; operators should set an
  explicit role before relying on the new rules.
