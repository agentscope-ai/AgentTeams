-- R2 resources schema: teams (D35 team_uid; T1 §8 / 16 号身份模型 §2.2).
-- team_slug is the display/storage alias; team_uid is the immutable platform id.
-- Forward-only. No cross-schema FK.
CREATE TABLE IF NOT EXISTS teams (
  team_uid CHAR(26) NOT NULL PRIMARY KEY,
  -- Binary collation: team_slug doubles as the storage prefix and is
  -- case-sensitive (16 号 §2.2); the DB default _ci would merge Alpha/alpha.
  team_slug VARCHAR(64) COLLATE utf8mb4_bin NOT NULL,
  display_name VARCHAR(255) NULL,
  crd_name VARCHAR(253) NULL,
  crd_uid CHAR(36) NULL,
  status VARCHAR(32) NOT NULL DEFAULT 'active',
  metadata_json JSON NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_teams_slug (team_slug)
);
