-- R2-6a: Human.spec.accessibleTeams expansion. team_uid is resolved through
-- teams.team_slug at ACL query time (a human may reference a team that has
-- not been imported yet).
CREATE TABLE IF NOT EXISTS human_teams (
  human_uid CHAR(26) NOT NULL,
  team_slug VARCHAR(64) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (human_uid, team_slug),
  KEY idx_human_teams_team (team_slug)
);
