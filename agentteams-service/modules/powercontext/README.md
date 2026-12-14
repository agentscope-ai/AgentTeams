# PowerContext module

This directory carries the service-side PowerContext module. It does **not**
vendor the upstream PowerContext source; the default service image installs
the pinned wheel (1.6.3) and copies `adapter.py`/the manifest here.

- manifest: module id/schema/socket/capabilities;
- allowlist: kernel-proxied routes;
- adapter.py: launcher that starts the pinned PC bundle on a UDS.

The kernel supervisor, claims/ACL adapter, anchor registry and bundle build
are separate work; the module itself (adapter + proxy) ships in the default
service image.

## Smoke status

- adapter launcher starts the pinned PC bundle on a private UDS directory;
- PC health is `/health/ready` (not `/healthz`);
- verified with the pinned PC 1.6.3 wheel against the shared seekdb/OceanBase
  `mem` database (UDS socket + health 200; see docs/POWERCONTEXT-MODULE.md);
- socket directory is 0700, owned by the adapter user; shared dirs fail closed;
- the child runs in its own process group; SIGTERM/SIGINT are forwarded and
  the child is reaped;
- the child receives only PATH/basic runtime/PC env keys, not the kernel DB/token env;
- the manifest allowlist exposes only `/health/ready` as the health route.

## Go Module wrapper

`Go Module` implements the kernel lifecycle:

- Init validates absolute Python/socket and `adapter.py`;
- Start runs `adapter.py` with the configured env;
- Stop sends SIGTERM to the process group and reaps it;
- Health checks the UDS `/health/ready`.

The module is registered by the service kernel by default
(`AGENTTEAMS_SERVICE_POWERCONTEXT_ENABLED=true`); set it to false only when
running an image that does not ship the PC runtime.

`AGENTTEAMS_SERVICE_POWERCONTEXT_PROXY_ENABLED=true` (default) mounts the
exact proxy at `/internal/v1/mem/` behind the service internal token. This
does **not** yet resolve actor ACL or anchor scopes; callers are trusted
controller-side. Do not expose it to agents or the browser.

## Proxy routes

The Go proxy is exact-match, not prefix-based:

| Internal | PC |
|---|---|
| GET/POST /internal/v1/mem/scopes | /v1/scopes |
| POST /internal/v1/mem/search | /v1/atomic-memory/search |
| POST /internal/v1/mem/context/prepare | /v1/context/prepare |
| POST /internal/v1/mem/context/bootstrap | /v1/context/bootstrap |
| POST /internal/v1/mem/work/handoffs/prepare-current | /v1/work/handoffs/prepare-current |
| POST /internal/v1/mem/work/handoffs/acknowledge | /v1/work/handoffs/acknowledge |
| POST /internal/v1/mem/work/handoffs/continue | /v1/handoff/continue |

Unknown paths, traversal and unlisted methods return 404. Inbound bodies are
capped at 1 MiB (kernel limitBody; the proxy re-checks and answers 413) and
upstream responses are truncated beyond 8 MiB (502). Timeout is bounded. The
proxy is mounted fail-closed: without the anchor registry (ops schema) the
route is not mounted at all. Non-2xx upstream bodies are replaced with the
unified error envelope (58 §2) so PC tracebacks never cross the service face.
Artifacts and other PC operations are not proxied yet.

## Security

- Trust boundary: the adapter process is kernel-supervised infrastructure and
  is spawned with the service's full environment; the PowerContext child it
  launches only sees the allowlisted `child_env` (adapter.py: `ENV_EXACT` plus
  `POWERCONTEXT_`/`AGENTTEAMS_POWERCONTEXT_` prefixes), never the kernel DB
  DSNs or the internal token;
- UDS only; no TCP;
- no Dashboard/Code/access routes;
- PC scope is a data partition, not an authorization token;
- kernel writes Context References; an agent cannot self-report a scope.
