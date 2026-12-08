-- work.projects: project business root (task module owns the work schema).
-- Forward-only. MySQL 8 / seekdb 5.7 compatible. No cross-schema FK.
CREATE TABLE IF NOT EXISTS projects (
  project_uid     CHAR(26) NOT NULL PRIMARY KEY,
  project_key     VARCHAR(64) NOT NULL,
  owner_scope     VARCHAR(16) NOT NULL,
  owner_team_id   CHAR(26) NULL,
  owner_team_key  CHAR(26) GENERATED ALWAYS AS (IFNULL(owner_team_id,'')) STORED,
  name            VARCHAR(512) NOT NULL,
  status          VARCHAR(32) NOT NULL DEFAULT 'active',
  owner_type      VARCHAR(16) NULL,
  owner_id        VARCHAR(128) NULL,
  created_by_type VARCHAR(16) NULL,
  created_by_id   VARCHAR(128) NULL,
  origin_room_id  VARCHAR(128) NULL,
  source_session_id VARCHAR(128) NULL,
  pause_sources_json JSON NULL,
  version         BIGINT NOT NULL DEFAULT 1,
  metadata_json   JSON NULL,
  created_at      DATETIME(6) NOT NULL,
  updated_at      DATETIME(6) NOT NULL,
  UNIQUE KEY uk_projects_owner_key (owner_scope, owner_team_key, project_key),
  KEY idx_projects_owner_status (owner_scope, owner_team_id, status, updated_at),
  KEY idx_projects_owner (owner_type, owner_id, updated_at),
  KEY idx_projects_key (project_key)
)
