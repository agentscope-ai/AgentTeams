-- cfg.runtime_surfaces: per-runtime configuration surface documents.
CREATE TABLE IF NOT EXISTS runtime_surfaces (
  runtime      VARCHAR(32) NOT NULL,
  name         VARCHAR(64) NOT NULL DEFAULT 'default',
  definition_json JSON NOT NULL,
  version      BIGINT NOT NULL DEFAULT 1,
  updated_at   DATETIME(6) NOT NULL,
  PRIMARY KEY (runtime, name)
)
