-- work.project_aliases: legacy / human-readable key to project_uid mapping.
CREATE TABLE IF NOT EXISTS project_aliases (
  alias_key   VARCHAR(191) NOT NULL PRIMARY KEY,
  project_uid CHAR(26) NOT NULL,
  source      VARCHAR(32) NOT NULL DEFAULT 'legacy',
  created_at  DATETIME(6) NOT NULL,
  KEY idx_project_aliases_project (project_uid)
)
