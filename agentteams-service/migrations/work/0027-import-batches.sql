-- work.import_batches: one legacy import run (idempotent by source+path+sha).
CREATE TABLE IF NOT EXISTS import_batches (
  id CHAR(26) NOT NULL PRIMARY KEY,
  source VARCHAR(32) NOT NULL,
  scope VARCHAR(16) NOT NULL,
  path VARCHAR(512) NULL,
  content_sha256 CHAR(64) NULL,
  status VARCHAR(16) NOT NULL,
  stats_json JSON NULL,
  errors_json JSON NULL,
  started_at DATETIME(6) NOT NULL,
  finished_at DATETIME(6) NULL,
  rolled_back_at DATETIME(6) NULL,
  KEY idx_import_batches_status (status, started_at)
)
