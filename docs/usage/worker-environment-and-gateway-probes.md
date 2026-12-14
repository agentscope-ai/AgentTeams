# Worker environment variables and gateway verification

Administrator and Manager callers can set `env` on Worker create/update requests:

```json
{"env":{"MY_SERVICE_URL":"https://example.com","MY_FEATURE_ENABLED":"true"}}
```

For updates, omit `env` to preserve it, send `{}` to clear user variables, or send a complete object to replace them. Values remain strings, including empty strings and whitespace. Names must match `[A-Za-z_][A-Za-z0-9_]*`; values cannot contain NUL. The API rejects collisions with the configured system environment. Existing direct CR users retain the reconciler's system-wins behavior.

Environment values are administrator-level configuration, not a secret vault. Worker reads return `envEditable` and only Admin/Manager callers receive `env`. Do not include credentials in screenshots or logs. Scoped users cannot write environment variables or read their values through Worker responses.

Environment changes reuse the existing container specification reconciliation: a managed Docker container is recreated and may interrupt current tasks. Persistent workspace data is retained. An accepted API update does not prove the replacement container is ready. Remote, unmanaged workers require their operator to update the process environment separately.

## Internal npm registry for coding CLIs

Qwen Code, OpenCode, and Qoder are installed inside workers at runtime with `npm install -g`. The worker entrypoint changes `HOME`, so the image build-time `NPM_REGISTRY` argument (which only writes `/root/.npmrc`) does not apply to those runtime installs. Configure one deployment-level mirror on the controller instead:

```bash
AGENTTEAMS_NPM_REGISTRY=http://npm.internal.example/
```

For Helm, put it under the controller env map, for example
`controller.env.AGENTTEAMS_NPM_REGISTRY=http://npm.internal.example/`.

The controller injects `NPM_CONFIG_REGISTRY` into every Worker and Manager container environment. It is a system key: while this deployment-level value is set, Worker create/update requests cannot override it per worker. Both the controller Coding CLI install path and the worker-side QwenPaw qwen-code-bridge install path inherit it. Before offering a CLI version in the UI, mirror that exact version plus its dependency and platform packages (for example the OpenCode platform package and Qoder dependency closure); npm still resolves versions and optional platform packages from the mirror. Recreate the worker container after changing the value.

For a fully offline worker without an npm mirror, the qwen-code-bridge plugin additionally supports per-CLI offline bundles (a `.zip` containing a verified npm cache for the target platform, built by `qwenpaw/plugins/qwen-code-bridge/scripts/build-offline-bundle.py`) installed through its upload endpoint. This is a secondary path; the registry mirror is the primary, recommended deployment model.

Preinstalling a fixed CLI version while building a custom worker image remains a baseline alternative. It needs no runtime registry but ties CLI versions to the image; the Coding CLI probe also falls back to `PATH` for such image-global binaries.

## Gateway probes

`POST /api/v1/workers/{name}/gateway-probe` accepts one of:

```json
{"kind":"model"}
```

```json
{"kind":"mcp","server":"github"}
```

Admin/Manager access and gateway-update authorization are required. The handler resolves the saved Worker identity; the MCP diagnostic also reloads its persisted Consumer credential. It never accepts a caller-supplied URL, credential, model override, prompt or tool call. It does not modify authorization.

- Model: queues a [Harness-owned model check](../design/harness-health.md) and returns **202 pending** with `request_id`. Read `GET /api/v1/workers/{name}/health` until the result acknowledges that ID or the request expires. The Harness uses its selected binding and native protocol for a bounded, tool-free inference; this can incur a small inference charge. Missing or stale Harness reports are `unknown`.
- MCP: uses a saved Streamable HTTP endpoint on the configured gateway under `/mcp-servers/`, initializes the protocol and lists tools using the Worker credential. It never executes tools. Legacy SSE endpoints and arbitrary external MCP hosts are outside this probe's scope; upstream SSE services may be proxied behind a Streamable HTTP gateway endpoint.

MCP requests have a 20-second deadline, bounded response reads, and no redirects. Upstream error bodies and credentials are not returned. The MCP result identifies the Worker Consumer and whether this gateway request passed, not whether a running Worker task or its local networking succeeded. Provider-specific gateway endpoints are reported as unsupported rather than incorrectly testing the deployment default gateway.

For a denied call, inspect the target route's Consumer allowlist and upstream configuration. Do not disable authentication or grant every Worker access merely to make a probe pass.
