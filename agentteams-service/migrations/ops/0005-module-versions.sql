-- ops.module_versions: per-module install/activate/rollback state (55 §6).
CREATE TABLE IF NOT EXISTS module_versions (
  module_id VARCHAR(64) NOT NULL,
  version VARCHAR(64) NOT NULL,
  status VARCHAR(16) NOT NULL,                -- staged|active|failed|rolled_back
  previous_version VARCHAR(64) NULL,
  sha256 CHAR(64) NULL,
  manifest_hash CHAR(64) NULL,
  installed_at DATETIME(6) NOT NULL,
  activated_at DATETIME(6) NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (module_id, version),
  KEY idx_module_versions_status (status, updated_at)
)
