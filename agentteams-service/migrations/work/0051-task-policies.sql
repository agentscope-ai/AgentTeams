-- work.task_policies: per-scope task automation/policy defaults (U5).
-- Folded in 2026-11-18 from the retired R3-1 parallel bundle (modules/taskforge/migrations/0015_task_policies.sql).
CREATE TABLE IF NOT EXISTS task_policies (
  policy_id CHAR(26) NOT NULL PRIMARY KEY,
  scope_type VARCHAR(16) NOT NULL,
  scope_id VARCHAR(128) NOT NULL,
  task_type VARCHAR(32) NOT NULL DEFAULT '*',
  auto_prepare TINYINT NOT NULL DEFAULT 1,
  auto_assign TINYINT NOT NULL DEFAULT 1,
  auto_accept TINYINT NOT NULL DEFAULT 0,
  max_attempts INT NOT NULL DEFAULT 3,
  lease_ttl_seconds INT NOT NULL DEFAULT 900,
  acceptance_timeout_seconds INT NOT NULL DEFAULT 86400,
  retry_backoff_seconds INT NOT NULL DEFAULT 60,
  escalation_role VARCHAR(32) NULL,
  notification_json JSON NULL,
  approval_json JSON NULL,
  version BIGINT NOT NULL DEFAULT 1,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_task_policy_scope (scope_type, scope_id, task_type)
);
