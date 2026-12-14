-- cfg.features: feature flags and runtime defaults.
CREATE TABLE IF NOT EXISTS features (
  name         VARCHAR(64) NOT NULL PRIMARY KEY,
  enabled      TINYINT(1) NOT NULL DEFAULT 0,
  value_json   JSON NULL,
  version      BIGINT NOT NULL DEFAULT 1,
  updated_at   DATETIME(6) NOT NULL
)
