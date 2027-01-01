---
name: mcp-server-management
description: Use when admin asks to configure an MCP tool server (e.g., GitHub, weather API), rotate credentials, grant/revoke worker access to MCP tools, or add a custom API integration via YAML.
---

# MCP Server Management

**Use `gateway-management` first when available.** For a new GitHub MCP connection in private Dashboard chat, check existing assets and follow the `agt gateway secure-input github` flow. If the card is unavailable, direct your admin to Dashboard settings. Never fall back to the scripts below for that flow. They may authorize all Workers.

For legacy self-hosted deployments, MCP Servers expose REST APIs as tools on the Higress AI Gateway, or proxy existing MCP servers (SSE/StreamableHTTP). Use `setup-mcp-server.sh` to create/update from YAML templates, or `setup-mcp-proxy.sh` to proxy existing MCP servers. Built-in templates are at `references/mcp-*.yaml`.

## Gotchas

- **Self-hosted Console in another container:** set `HIGRESS_CONSOLE_URL` (or `AGENTTEAMS_HIGRESS_CONSOLE_URL`) to its reachable address. You can reuse `HIGRESS_COOKIE_FILE` or let the scripts log in with `AGENTTEAMS_ADMIN_USER` / `AGENTTEAMS_ADMIN_PASSWORD`. If Controller-local Worker credentials are unavailable, the scripts save your Worker MCP assignments through `agt apply`; wait for reconciliation and file-sync before verifying tools.
- **Cloud mode (`AGENTTEAMS_RUNTIME=aliyun`) does not support script-based MCP management** — direct admin to the Alibaba Cloud AI Gateway console instead
- **Auth plugin takes ~10s to activate** after server creation/update — always wait and verify with mcporter before notifying Workers
- **Always verify end-to-end before notifying Workers** — call at least one tool via mcporter to confirm connectivity. Do not push broken tools
- **Never echo credentials in chat messages** or ask for their values. For legacy setup, pass only a pre-provisioned private file path to `--credential-file` without reading its contents into your context or logs.
- **Consumer authorization is a REPLACE operation** — when calling the API manually, include ALL consumers (manager + all workers), not just the new one
- **All YAML configs must use `accessToken: ""` as the credential key** — the setup script substitutes the real value
- **Only notify relevant Workers** — do not broadcast to all Workers, only those whose role/task needs the new tool
- **MCP Server SSE endpoint always returns 200** — auth is checked on `POST /mcp/<name>/message`, not on SSE connect
- **mcp-proxy only supports `http` and `sse` transport** — `stdio` servers cannot be proxied through the gateway

## Operation Reference

Read the relevant doc **before** executing. Do not load all of them.

| Situation | Read |
|---|---|
| Create/update an MCP server or rotate credentials | `references/create-update-server.md` |
| Generate YAML for a custom API integration | `references/custom-yaml-guide.md` |
| List, inspect, delete servers, or manage consumer access manually | `references/api-commands.md` |
| Proxy an existing MCP server (SSE/HTTP) | `references/setup-mcp-proxy.md` |
| Need the GitHub MCP tool definitions | `references/mcp-github.yaml` |
| Need the MiniMax image generation tool definitions for the global endpoint | `references/mcp-minimax-image.yaml` |
| Need the MiniMax image generation tool definitions for the China endpoint | `references/mcp-minimax-image-cn.yaml` |
