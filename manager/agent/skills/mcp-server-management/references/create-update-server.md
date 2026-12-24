# Create / Update MCP Server

> **Deployment note:** You can use `setup-mcp-server.sh` with self-hosted Higress, including a separate Console container. Set `HIGRESS_CONSOLE_URL` to its reachable address and supply an existing `HIGRESS_COOKIE_FILE` or your Console admin credentials. In cloud mode (`AGENTTEAMS_RUNTIME=aliyun`), direct admin to the Alibaba Cloud AI Gateway console.

## Private Dashboard chat

Follow `gateway-management` first. For a new GitHub MCP connection, check existing assets and use `agt gateway secure-input github` with the authenticated admin's Matrix ID. Relay only the returned marker in your private room. After a save, read back and verify the connection. If secure input is unavailable, direct your admin to Dashboard settings. Never use the legacy script as a fallback.

## Legacy self-hosted setup

For approved legacy automation, use a private file mounted by your admin outside shared storage. Use only its path. Verify the approved service, template and upstream before using the file. Never request, inspect, paste or log the token. If a secret appears in chat, ask your admin to rotate it and supply the replacement through the file.

```bash
bash /opt/agentteams/agent/skills/mcp-server-management/scripts/setup-mcp-server.sh \
  <server-name> --credential-file <path> [--yaml-file <path>] [--api-domain <domain>]
```

| Argument | Required | Description |
|---|---|---|
| `server-name` | yes | Without `mcp-` prefix (e.g., `github`, `weather`) |
| `--credential-file` | yes | Private file containing a single token, or `-` for redirected stdin |
| `--yaml-file` | no | User-provided YAML config. Required when no built-in template exists |
| `--api-domain` | no | Use `[http://\|https://]host[:port]`. Required when your YAML URLs use variables instead of literal domains |

### Examples

```bash
# Built-in template: GitHub — domain auto-extracted
bash .../setup-mcp-server.sh github --credential-file /run/secrets/github

# Built-in template: MiniMax image generation
bash .../setup-mcp-server.sh minimax-image "your-api-key"

# Built-in template: MiniMax image generation (China endpoint)
bash .../setup-mcp-server.sh minimax-image-cn "your-api-key"

# User-provided YAML: custom service
bash .../setup-mcp-server.sh weather --credential-file /run/secrets/weather \
    --yaml-file /tmp/mcp-weather.yaml --api-domain "api.weather.com"
```

### Docker-internal HTTP services

Use an explicit HTTP scheme and your service's listening port:

```bash
bash .../setup-mcp-server.sh security-tool --credential-file /run/secrets/security-tool \
    --yaml-file /tmp/mcp-security-tool.yaml \
    --api-domain "http://security-tool.example.local:8080"
```

The scheme prefix is optional. When you omit it, the script keeps the HTTPS
default for a bare `host` (port 443) and for the TLS convention ports 443/8443,
and assumes plain HTTP for any other explicit port — Docker-internal tool
services almost always listen on plain HTTP. It prints the scheme it picked, so
you can re-run with `https://host:port` if your service does speak TLS. An
explicit `http://`/`https://` prefix is always honored, with a warning when the
scheme/port pair looks like a mistake (for example `https://host:8080`).

Attach your tool container to `agentteams-net` with a dotted network alias such as
`security-tool.example.local`; Higress DNS service-source validation rejects
single-label names. Use the same reachable address in your YAML request URLs.
Do not include a path, query, or credentials in `--api-domain`.

When you omit `--api-domain`, you continue to use the scheme and port extracted
from the first YAML request URL.

### What the script does

1. Registers DNS service source (auto-extracted from YAML or `--api-domain`)
2. Substitutes `accessToken: ""` with real credential
3. Creates/updates MCP Server via `PUT /v1/mcpServer` (upsert)
4. Updates Manager's `config/mcporter.json`
5. Authorizes all existing Workers and updates their `config/mcporter.json` (pushed to MinIO)

Fully idempotent — safe to re-run for credential rotation or updates.

### YAML resolution order

1. `--yaml-file` flag (highest priority)
2. Built-in template at `references/mcp-<server-name>.yaml`
3. Error with list of available templates

### When to use legacy automation

- Your admin provides the path to a private credential file
- User asks to enable a new integration or rotate a credential
- User provides a custom YAML config
- `AGENTTEAMS_GITHUB_TOKEN` was empty during install and your admin later provides a credential file

## After running

1. Wait ~10s for auth plugin to activate
2. Verify with mcporter skill before notifying Workers:
   - `mcporter list` — confirm server appears
   - `mcporter list <server-name> --schema` — review tools
   - Call at least one tool to verify end-to-end
   - If any test fails, debug before proceeding
3. Confirm to user
4. Notify only relevant Workers (not all):
   ```
   @{worker}:{domain} New MCP server `{name}` configured with tools: {tool list from YAML}.
   Please file-sync to pull updated config, then use mcporter to discover the new tools.
   ```

## Built-in templates

| Template | Server Name | Description |
|---|---|---|
| `mcp-github.yaml` | `mcp-github` | GitHub: repos, issues, PRs, code search |
| `mcp-minimax-image.yaml` | `mcp-minimax-image` | MiniMax: text-to-image and image-to-image generation (global endpoint) |
| `mcp-minimax-image-cn.yaml` | `mcp-minimax-image-cn` | MiniMax: text-to-image and image-to-image generation (China endpoint) |

All other services require user-provided YAML via `--yaml-file`.
