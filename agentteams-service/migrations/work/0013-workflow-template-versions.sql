-- work.workflow_template_versions: immutable template versions (definition JSON).
CREATE TABLE IF NOT EXISTS workflow_template_versions (
  template_id   CHAR(26) NOT NULL,
  version       INT NOT NULL,
  schema_version INT NOT NULL DEFAULT 1,
  definition_json JSON NOT NULL,
  definition_hash CHAR(64) NOT NULL,
  status        VARCHAR(16) NOT NULL,
  created_by_type VARCHAR(16) NOT NULL,
  created_by_principal_uid CHAR(26) NOT NULL,
  created_at    DATETIME(6) NOT NULL,
  published_at  DATETIME(6) NULL,
  PRIMARY KEY (template_id, version)
)
