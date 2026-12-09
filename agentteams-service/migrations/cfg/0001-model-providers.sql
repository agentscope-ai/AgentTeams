-- cfg.model_providers: model provider registry (config models namespace).
CREATE TABLE IF NOT EXISTS model_providers (
  provider_id  VARCHAR(64) NOT NULL PRIMARY KEY,
  name         VARCHAR(191) NOT NULL,
  kind         VARCHAR(32) NOT NULL,
  base_url     VARCHAR(1024) NULL,
  api_style    VARCHAR(32) NOT NULL DEFAULT 'openai',
  enabled      TINYINT(1) NOT NULL DEFAULT 1,
  version      BIGINT NOT NULL DEFAULT 1,
  metadata_json JSON NULL,
  created_at   DATETIME(6) NOT NULL,
  updated_at   DATETIME(6) NOT NULL,
  UNIQUE KEY uk_model_providers_name (name)
)
