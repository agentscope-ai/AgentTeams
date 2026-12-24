-- 0040-reme-agent-config.sql
-- Per-agent ReMe service manager config (1412-02: agent-private memory =
-- ReMe workspace). Durable source of the per-agent endpoint/token wiring the
-- controller replays on worker (re)creation.
--
-- status lifecycle: provisioned | running | stopped | reclaimed | degraded.
-- api_token is the per-agent REME_API_TOKEN (128-bit random hex); it is
-- written at provision time and never appears in logs.
CREATE TABLE IF NOT EXISTS reme_agent_config (
    agent_id       VARCHAR(128) NOT NULL,
    workspace_dir  VARCHAR(512) NOT NULL,
    endpoint       VARCHAR(255) NOT NULL,
    reme_port      INT          NOT NULL,
    api_token      VARCHAR(255) NOT NULL,
    status         VARCHAR(32)  NOT NULL DEFAULT 'provisioned',
    last_active_at DATETIME(6)  NULL,
    s3_generation  BIGINT       NOT NULL DEFAULT 0,
    s3_pull_gen    BIGINT       NOT NULL DEFAULT 0,
    version        BIGINT       NOT NULL DEFAULT 1,
    created_at     DATETIME(6)  NOT NULL,
    updated_at     DATETIME(6)  NOT NULL,
    PRIMARY KEY (agent_id)
);
-- Note: no ENGINE/CHARSET/COLLATE options — matches the other 39 ops
-- migrations (plain DDL) so the file applies on seekdb/OceanBase as well
-- as MySQL 5.7/8 (utf8mb4_0900_ai_ci is MySQL-8-only and unknown to
-- OceanBase).
