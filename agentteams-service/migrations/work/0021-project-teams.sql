-- work.project_teams: participating teams and their workspace access mode.
CREATE TABLE IF NOT EXISTS project_teams (
  project_uid   CHAR(26) NOT NULL,
  team_uid      CHAR(26) NOT NULL,
  workspace_scope VARCHAR(512) NULL,
  access_mode   VARCHAR(16) NOT NULL DEFAULT 'rw',
  version       BIGINT NOT NULL DEFAULT 1,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  PRIMARY KEY (project_uid, team_uid),
  KEY idx_project_teams_team (team_uid, access_mode)
)
