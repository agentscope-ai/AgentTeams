-- cfg.policies: quota / allowlist / approval policies.
CREATE TABLE IF NOT EXISTS policies (
  policy_id    VARCHAR(64) NOT NULL PRIMARY KEY,
  kind         VARCHAR(32) NOT NULL,
  scope        VARCHAR(191) NOT NULL,
  definition_json JSON NOT NULL,
  version      BIGINT NOT NULL DEFAULT 1,
  updated_at   DATETIME(6) NOT NULL,
  KEY idx_policies_kind_scope (kind, scope)
)
