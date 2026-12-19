# PowerContext module boundary

PowerContext (PC) is an upstream Python service. AgentTeams does not vendor
its source tree.

## Packaging

- pin an upstream commit;
- build a wheel in CI;
- install it into a Python 3.11 venv bundle with the adapter;
- publish tar + manifest + sha256;
- the service starts the bundle, never a host-installed PC.

## Runtime

- module id: `powercontext`;
- schema: `mem`;
- UDS only: `/run/agentteams/modules/powercontext.sock`;
- no public TCP port;
- kernel injects claims/auth and proxies only allowlisted routes.

## Allowlist

- `/internal/v1/mem/scopes`
- `/internal/v1/mem/entries`
- `/internal/v1/mem/search`
- `/internal/v1/mem/artifacts`
- `/internal/v1/mem/context/prepare`
- `/internal/v1/mem/context/bootstrap`
- `/internal/v1/mem/work/handoffs`
- handoff continue/commit/acknowledge
- exact artifact reads

Do not proxy PC Dashboard, Code, source-management, or access routes.

## Scope model

Four anchors, one PC scope per anchor:

- `human:<human_uid>`
- `agent:<agent_uid>`
- `team:<team_uid>`
- `project:<project_uid>`

The kernel owns the anchor→scope registry and Context References; an agent
cannot self-report a scope. Writes land in the current scope; promotion to a
team/project scope is explicit and audited.

## Authority split

- TaskForge: task/workflow state;
- PC: memory, handoff, prepared context, work contract;
- ReMe: Markdown agent KB only;
- MFGraph: file versions/snapshots (not implemented here).

PC scope is a data partition, not an authorization token.
