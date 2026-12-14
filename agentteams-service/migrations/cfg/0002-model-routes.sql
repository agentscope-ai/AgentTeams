-- cfg.model_routes: model route (provider + model + alias) consumers bind to.
CREATE TABLE IF NOT EXISTS model_routes (
  route_id     VARCHAR(64) NOT NULL PRIMARY KEY,
  provider_id  VARCHAR(64) NOT NULL,
  model        VARCHAR(191) NOT NULL,
  alias        VARCHAR(191) NULL,
  priority     INT NOT NULL DEFAULT 100,
  enabled      TINYINT(1) NOT NULL DEFAULT 1,
  version      BIGINT NOT NULL DEFAULT 1,
  metadata_json JSON NULL,
  created_at   DATETIME(6) NOT NULL,
  updated_at   DATETIME(6) NOT NULL,
  UNIQUE KEY uk_model_routes_alias (alias),
  KEY idx_model_routes_provider (provider_id, enabled)
)
