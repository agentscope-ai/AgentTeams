-- R2 resources schema: project-team grants (16 号 ACL §4.2).
-- role is the governance relation; access_mode is fail-closed ro by default;
-- owner_team_flag's unique key allows at most one owner team per project.
CREATE TABLE IF NOT EXISTS project_teams (
  project_uid CHAR(26) NOT NULL,
  team_uid CHAR(26) NOT NULL,
  role ENUM('owner','participant') NOT NULL,
  workspace_scope VARCHAR(1024) NOT NULL DEFAULT '',
  access_mode ENUM('rw','ro') NOT NULL DEFAULT 'ro',
  granted_by_type ENUM('human','agent','system') NOT NULL DEFAULT 'system',
  granted_by_uid CHAR(26) NOT NULL DEFAULT '',
  granted_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
  owner_team_flag CHAR(26)
    GENERATED ALWAYS AS (IF(role='owner', project_uid, NULL)) STORED,
  PRIMARY KEY (project_uid, team_uid),
  UNIQUE KEY uk_project_owner_team (owner_team_flag),
  KEY idx_project_teams_team (team_uid)
);
