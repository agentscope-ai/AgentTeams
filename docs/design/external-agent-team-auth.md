# External agent identity, Team membership and delegated authority (#1681)

Status: implemented controller core (PR #1811, base `feat/plugins-other`).

This record is the repository-side decision ADR for externally managed
agents. It replaces the open-question wording of the earlier Phase-1 audit:
the agent is not a container and not a platform Worker, but it is a
first-class, owner-bound **assistant** platform identity with the same
Team/Task protocol.

## Decided identity model

An externally managed agent is an **independent agent** with its own Matrix
identity (MXID), created and owned by a human:

- `ExternalAgent.spec.ownerHuman` is required and must reference an L1 admin
  or L2 team Human. L3 (worker-scoped) humans cannot own an external agent.
- The agent's platform credentials stay separate from the human's: the
  opaque binding token (`bt-…`) is a platform API bearer, while the Matrix
  access token is only the channel identity. Neither token is substituted
  for the other.
- `ExternalAgent.spec.delegatedTeams` optionally narrows which of the
  owner's accessible teams the assistant may use. Empty inherits all of the
  owner's accessible teams at that moment. Effective scope is always the
  intersection with the owner's **current** accessible teams, so revoking a
  human's team access immediately narrows the assistant too (fail closed).
- `on_behalf_of` is audit attribution only. It never turns the assistant
  into the human owner and never grants the owner's admin/approval rights.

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
- no human permission level (`HumanPermissionLevel == 0`).

The composite order is K8s SA token → ExternalAgent binding token → Matrix
whoami. The binding-token path never falls through to Worker enrichment, so
an agent name collision cannot borrow Worker/team-leader authority.

`RoleExternalAgent` has an explicit default-deny matrix:

| Surface | External assistant |
| --- | --- |
| Team / project / task reads | allowed inside the delegated owner teams (handlers filter and hide out-of-scope records) |
| Task create/update/progress/submit | allowed through TaskForge in the owner team scope |
| Task approval/review/complete/restore/cancel | denied (`ActionTaskApprove` / `ActionDelete`) |
| Worker/Team/Human/external-agent management | denied |
| Credentials, STS, gateway, skill publish, runtime config/tools | denied |
| Audit, Manager, runner-module, loops/checkpoints | denied |
| Other teams | denied (owner/team intersection and handler hiding) |

No per-user Manager is created. **"L2 as Manager" remains undefined** for
this feature and must not be implemented by granting `RoleManager` to L2
humans or to an assistant. L2 humans keep their existing team-scoped
`RoleHuman` matrix; any future L2-manager decision needs its own product
ruling.

The assistant voice does not make human decisions. Human approvals,
attention resolution, approval records, ownership/admin operations and
credential management remain human (or existing Admin/Manager) actions.

## Team membership

`Team.spec.externalAgentMembers` references ExternalAgent CRs:

- names are unique, must not collide with `workerMembers`, and the
  referenced ExternalAgent must declare `spec.team` equal to this Team;
- the referenced agent must exist, not be deleting or revoked, and must
  have a valid owner Human binding (L1/L2);
- no Worker/Pod/container is created for an external member;
- `Team.status.members` records `kind=external`, the voice role, owner
  Human and binding status; `Team.status` keeps worker counts unchanged;
- the runtime roster includes the external member with `kind=external` and
  its MXID so Team context, task assignment and local work views can see it;
- the TeamReconciler watches ExternalAgent changes, invites bound members
  to the Team room, kicks removed/unbound/revoked/expired members, and
  re-derives membership status. The agent's Matrix channel accepts the
  invite; the controller never needs the agent's Matrix access token.

Unbind/revoke remains idempotent and keeps the Matrix identity for rebind;
the Team is re-reconciled from the binding state.

## Task attribution

The future local assistant creates tasks for its human owner through the
same TaskForge/Task protocol:

- TaskForge claims carry `ActorType=external`, `ActorID=<agent>`,
  `OnBehalfOf=<owner human>` and the owner team scope; `Human` is always
  false, so human-only TaskForge gates stay closed;
- TaskForge records the assistant as the initiator in task events/audit and
  the owner human in `on_behalf_of` attribution; the owner remains the
  requester/authority for the work;
- audit events always retain both actor and `on_behalf_of` for delegated
  actions; join/revoke audit rows carry the same owner attribution;
- TaskForge's existing project/task ACLs enforce access to the owner's team
  scope. Narrowing updates to literally assigned tasks, and extending the
  legacy main-task/plan assignee resolver beyond Worker CRs, remain
  follow-up TaskForge/service work (not bypassed with a parallel task
  store).

## Deferred / not granted

- L2-as-Manager semantics (no `RoleManager` grant; no per-user Manager).
- Full `requester/owner=human` denormalization on the TaskForge task row
  (currently audit/event attribution plus owner ACL).
- Legacy controller main-task plan assignment to an external agent; those
  paths still resolve Worker CRs only.
- Per-assignee task-write narrowing inside the TaskForge service; the
  assistant gets the owner's team project scope today.
- ExternalAgent deletion finalizer and controller cleanup.
- Harness-specific plugin contract and UI; those stay in the adapter repo.
