# External agent identity, delegated Teams and worker-capable secretary (#1681)

Status: implemented controller + TaskForge core (PR #1811, base `feat/plugins-other`).

This record is the repository-side decision ADR for externally managed
agents. The agent is **not** a container and **not** a platform Worker, but it
is a first-class, owner-bound, **worker-capable** platform identity with the
same Team/Task protocol. An externally managed local assistant is the human
owner's **secretary** and, at the same time, an **external worker** that can
be assigned and execute tasks.

## Decided identity model

An externally managed agent is an **independent agent** with its own Matrix
identity (MXID), created and owned by a human:

- `ExternalAgent.spec.ownerHuman` is required and must reference an L1 admin
  or L2 team Human. L3 (worker-scoped) humans cannot own an external agent.
- The agent's platform credentials stay separate from the human's: the opaque
  binding token (`bt-…`) is a platform API bearer, while the Matrix access
  token is only the channel identity. Neither token is substituted for the
  other.
- `ExternalAgent.spec.role` is the voice slot: `worker` (default) or
  `assistant` (the owner's secretary). **Both slots are worker-capable** and
  authenticate to the same `RoleExternalAgent` platform identity. The normal
  local QwenPaw onboarding defaults to `worker`; `assistant` is preserved for
  the secretary voice. The voice slot never grants admin/approval authority.
- `ExternalAgent.spec.team` is only an optional legacy display/room hint. It
  is **not** an authority source and does not grant Team membership.
- `ExternalAgent.spec.delegatedTeams` optionally narrows which of the owner's
  accessible teams the agent may use. Empty inherits all of the owner's
  accessible teams at that moment. Effective scope is always the intersection
  with the owner's **current** accessible teams (from the Human CR's
  `accessibleTeams` plus Team `humanMembers`/admin entries), so revoking a
  human's team access immediately narrows the agent too (fail closed).
- `on_behalf_of` is audit attribution only. It never turns the agent into the
  human owner and never grants the owner's admin/approval rights or team ACL.

The first local-harness adapter (the workbench plugin) is outside the
controller core; the controller contains no harness-specific branches.

## Authentication and authorization

`ExternalAgentTokenAuthenticator` validates `bt-…` tokens against the
ExternalAgent binding state (bound, not revoked/deleted, not expired),
resolves the owner Human and the owner's current team scope, and returns a
`RoleExternalAgent` identity carrying:

- agent name (`Username`/`WorkerName`) and Matrix MXID;
- `OwnerHuman` and `OnBehalfOf` (the owner Human name);
- the delegated team set (`Teams`), never more than the owner has;
- the voice slot (`ExternalAgentRole`: `worker` or `assistant`);
- no human permission level (`HumanPermissionLevel == 0`).

The composite order is K8s SA token → ExternalAgent binding token → Matrix
whoami. The binding-token path never falls through to Worker enrichment, so
an agent name collision cannot borrow Worker/team-leader authority.

`RoleExternalAgent` has an explicit default-deny matrix, worker-capable for
task execution:

| Surface | External agent |
| --- | --- |
| Team / project / task reads | allowed inside the delegated owner teams (handlers filter and hide out-of-scope records) |
| Task create/update/progress/claim/submit/block | allowed through TaskForge in the owner team scope, execution actions only on its own/assigned tasks |
| Task assignment/reassignment | denied (owner H or Leaders of H's teams assign) |
| Task approval/review/complete/restore/cancel/reopen | denied (`ActionTaskApprove` / delete; service defense in depth) |
| Worker/Team/Human/external-agent management | denied |
| Credentials, STS, gateway, skill publish, runtime config/tools | denied |
| Audit, Manager, runner-module, loops/checkpoints | denied |
| Other teams | denied (owner/team intersection and handler hiding) |

No per-user Manager is created. **"L2 as Manager" remains undefined** for
this feature and must not be implemented by granting `RoleManager` to L2
humans or to an assistant. L2 humans keep their existing team-scoped
`RoleHuman` matrix.

The assistant voice does not make human decisions. Human approvals,
attention resolution, approval records, ownership/admin operations and
credential management remain human (or existing Admin/Manager) actions.

## Owner-team authority, assignment and roster

Who may assign or instruct an external worker/secretary:

1. the owner Human **H** directly; or
2. a **Team Leader of a team H currently belongs to**, restricted to that
   leader's own team and by `ExternalAgent.spec.delegatedTeams` when set.

Enforced server-side (not UI-only) by `externalAgentAssignableBy` in the
controller (plan validation, task meta commits, TaskForge assignment
gateway) and by the signed team set + acceptance rules in the TaskForge
service. Team CR membership is **not** consulted:

- an ExternalAgent owned by a member of a Team is assignable/visible to that
  Team's Leader even when `Team.spec.workerMembers` and
  `Team.spec.externalAgentMembers` do not list it;
- other teams' Leaders, other humans, unrelated admins and external agents
  themselves may not assign/instruct it;
- `Team.spec.externalAgentMembers` remains an optional roster/display list.
  Explicit entries are valid for the API edge only while the owner Human
  currently belongs to that Team; they never gate assignment or room access;
- `Team.status.members`, the Team runtime roster and the TaskForge eligible
  assignee list include owner-team ExternalAgents (bound for assignment,
  owner-derived for display), and hide them from non-owner teams.

## Rooms, Team membership optional

The agent must join the relevant rooms to receive Leader instructions and
collaborate; **room membership is required** for that communication, while
Team CR membership is optional:

- on exchange the agent joins the Team rooms of every team in its effective
  owner-team scope (not just `spec.team`);
- the TeamReconciler invites bound owner-team ExternalAgents to the Team
  room and kicks members whose owner loses the team, who are unbound, revoked
  or expired, even without a `Team.spec.externalAgentMembers` entry;
- the task-plan room flow invites ExternalAgent assignees (validated through
  the same owner/leader authority) into the Task room, records them in
  `room.meta.externalMembers`, and keeps assignment delivery pending until
  the agent accepts the invite with its own Matrix token (the controller
  never holds or uses the agent's Matrix access token);
- the external agent's own runtime accepts room invites over Matrix.

## Task execution and attribution

- Tasks remain project-scoped. External worker-capable assignees use the
  explicit assignee type `external` (controller plan nodes carry
  `assignee_type: external`; the R1 task-state creator preserves it).
- TaskForge claims carry `ActorType=external`, `ActorID=<agent>`,
  `OnBehalfOf=<owner H>`, `Human=false`, and the signed effective team set
  (`Teams`, an extra canonical line only when non-empty; every
  non-external claim stays byte-identical). Service project ACLs consult the
  signed team set's `project_teams` grants for the owner's teams; they never
  consult `on_behalf_of` and cap external access at write (never admin).
- Execution: the agent may `claim`/`start`, report `progress`, `block` and
  `submit` tasks assigned to it (or unassigned tasks it created), and may not
  touch another assignee's task. Controller legacy task-meta updates are
  likewise restricted to its own assigned task and worker status lanes.
  `begin/claim, progress, submit` are therefore available through the
  TaskForge service path (and legacy task-meta execution lanes).
- Approval/review/complete/restore/cancel/reopen and assignment/reassignment
  are denied both in the controller authorizer and in the service.
- Acceptance rules for tasks assigned to an external worker:
  - a team task assigned by a Leader is accepted/rejected/closed by that
    same Leader (controller `ReviewTask` resolves the external assignee and
    keeps the assigning Leader independent; service accepts from the
    notification/creator provenance);
  - a task the owner assigns directly (human creator row) is accepted by the
    owner Human; L1 owners carry the signed human attestation;
  - **never self-approval**: the external assignee (and aliases/on_behalf_of)
    can never accept/reject/complete/restore its own task; unknown provenance
    fails closed.
- Task events/audit keep both actor (`external:<agent>`) and
  `on_behalf_of=<owner H>`; no new user-owner column or parallel task store.

## Unbind / revoke

- The binding token is validated live (no token cache): unbound, revoked,
  expired, deleted or unknown tokens fail immediately.
- Assignment eligibility and effective team scope are recomputed from the
  owner/agent state, so revoke/unbind or owner team loss removes eligibility
  and roster visibility immediately.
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
- Automatic project-room invitation (project rooms are created outside the
  controller task-plan flow) is not wired into the controller; Team and Task
  rooms are. Room access removal covers team rooms and known task rooms.
- L2-as-Manager semantics (no `RoleManager` grant; no per-user Manager).
- Full `requester/owner=human` denormalization on the TaskForge task row
  (owner remains in `on_behalf_of` events/audit).
- Legacy controller main-task plan assignment for managed Workers is
  unchanged; external assignment uses the new external resolver.
- ExternalAgent deletion finalizer/controller cleanup.
- Harness-specific plugin contract/UI and live local QwenPaw E2E remain in
  the adapter repo / live environment.
