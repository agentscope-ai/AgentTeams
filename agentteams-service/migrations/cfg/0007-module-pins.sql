-- cfg.module_pins: enabled module versions per channel (alpha/beta/stable).
CREATE TABLE IF NOT EXISTS module_pins (
  module       VARCHAR(64) NOT NULL PRIMARY KEY,
  version      VARCHAR(64) NOT NULL,
  channel      VARCHAR(16) NOT NULL DEFAULT 'stable',
  enabled      TINYINT(1) NOT NULL DEFAULT 1,
  metadata_json JSON NULL,
  updated_at   DATETIME(6) NOT NULL
)
