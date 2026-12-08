# TaskForge controller gateway primitives

This package implements the signed-claims side of the controller → TaskForge
internal API. It is intentionally transport-only: route registration lives in
the controller server so the gateway can stay feature-flagged.

## Claims

- fixed 9-field canonical string, empty fields included;
- HMAC-SHA256, hex encoded;
- constant-time signature comparison;
- ±60 s issued-at window;
- errors: invalid signature, expired claims.

## Client

- requires an absolute http(s) base URL;
- injects the ten actor/request/trace headers and the signature;
- wraps transport errors in ErrUnavailable;
- Health calls /internal/v1/healthz.

The configuration switch is described in the controller Config:
AGENTTEAMS_TASKFORGE_URL, AGENTTEAMS_TASKFORGE_CLAIMS_SECRET,
AGENTTEAMS_TASKFORGE_TIMEOUT.

The controller registers the gateway only when both the URL and the claims
secret are set. The controller-side check is a role gate
(task/checkpoint/loop/runner-module), not a second team-scope engine: team
scope for tasks is decided by TaskForge ACL from the signed claims, so
cross-team denials surface only after TaskForge evaluates them. With the URL
unset every TaskForge path is 404.
