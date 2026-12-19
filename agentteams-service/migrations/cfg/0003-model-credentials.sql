-- cfg.model_credentials: secret references only (bytes live in the secret store).
CREATE TABLE IF NOT EXISTS model_credentials (
  credential_id VARCHAR(64) NOT NULL PRIMARY KEY,
  provider_id   VARCHAR(64) NOT NULL,
  secret_ref    VARCHAR(1024) NOT NULL,
  version       BIGINT NOT NULL DEFAULT 1,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  KEY idx_model_credentials_provider (provider_id)
)
