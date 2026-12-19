-- ops.runtime_leases: single-writer leases for background workers
-- (T5 scheduler / T6 scanner share scope 'taskforge:write').
CREATE TABLE IF NOT EXISTS runtime_leases (
  scope VARCHAR(64) NOT NULL PRIMARY KEY,
  holder VARCHAR(128) NOT NULL,
  lease_until DATETIME(6) NOT NULL,
  version BIGINT NOT NULL DEFAULT 1,
  updated_at DATETIME(6) NOT NULL
)
