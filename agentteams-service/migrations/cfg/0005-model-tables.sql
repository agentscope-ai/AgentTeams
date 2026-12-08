-- cfg.model_tables: model access tables exported to the gateway.
CREATE TABLE IF NOT EXISTS model_tables (
  table_id       VARCHAR(64) NOT NULL PRIMARY KEY,
  name           VARCHAR(191) NOT NULL,
  definition_json JSON NOT NULL,
  version        BIGINT NOT NULL DEFAULT 1,
  created_at     DATETIME(6) NOT NULL,
  updated_at     DATETIME(6) NOT NULL,
  UNIQUE KEY uk_model_tables_name (name)
)
