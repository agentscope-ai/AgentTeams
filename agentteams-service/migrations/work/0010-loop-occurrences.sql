-- work.loop_occurrences: one row per trigger window (window idempotency).
CREATE TABLE IF NOT EXISTS loop_occurrences (
  id            VARCHAR(64) NOT NULL PRIMARY KEY,
  loop_id       VARCHAR(64) NOT NULL,
  trigger_kind  VARCHAR(32) NOT NULL,
  window_start  DATETIME(6) NOT NULL,
  window_end    DATETIME(6) NULL,
  status        VARCHAR(32) NOT NULL DEFAULT 'pending',
  claimed_by_type VARCHAR(16) NULL,
  claimed_by_id VARCHAR(128) NULL,
  claimed_at    DATETIME(6) NULL,
  lease_until   DATETIME(6) NULL,
  attempt       INT NOT NULL DEFAULT 0,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  UNIQUE KEY uk_loop_occurrences_window (loop_id, trigger_kind, window_start),
  KEY idx_loop_occurrences_status (status, lease_until)
)
