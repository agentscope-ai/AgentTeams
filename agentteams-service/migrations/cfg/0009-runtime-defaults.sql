-- cfg.runtime_defaults: default runtime/model/image values.
CREATE TABLE IF NOT EXISTS runtime_defaults (
  name         VARCHAR(64) NOT NULL PRIMARY KEY,
  value_json   JSON NOT NULL,
  version      BIGINT NOT NULL DEFAULT 1,
  updated_at   DATETIME(6) NOT NULL
)
