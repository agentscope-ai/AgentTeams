-- cfg.mcp_servers: MCP server registry (config integrations namespace).
CREATE TABLE IF NOT EXISTS mcp_servers (
  server_id    VARCHAR(64) NOT NULL PRIMARY KEY,
  name         VARCHAR(191) NOT NULL,
  endpoint     VARCHAR(1024) NOT NULL,
  transport    VARCHAR(32) NOT NULL DEFAULT 'http',
  auth_ref     VARCHAR(1024) NULL,
  enabled      TINYINT(1) NOT NULL DEFAULT 1,
  version      BIGINT NOT NULL DEFAULT 1,
  metadata_json JSON NULL,
  created_at   DATETIME(6) NOT NULL,
  updated_at   DATETIME(6) NOT NULL,
  UNIQUE KEY uk_mcp_servers_name (name)
)
