-- cfg.model_grants: who may call which route, with an optional quota.
CREATE TABLE IF NOT EXISTS model_grants (
  grant_id      VARCHAR(64) NOT NULL PRIMARY KEY,
  subject_type  VARCHAR(16) NOT NULL,
  subject_id    VARCHAR(191) NOT NULL,
  route_id      VARCHAR(64) NOT NULL,
  quota_json    JSON NULL,
  expires_at    DATETIME(6) NULL,
  enabled       TINYINT(1) NOT NULL DEFAULT 1,
  version       BIGINT NOT NULL DEFAULT 1,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  UNIQUE KEY uk_model_grants_subject_route (subject_type, subject_id, route_id),
  KEY idx_model_grants_route (route_id)
)
