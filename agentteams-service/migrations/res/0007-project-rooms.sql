-- R2 resources schema: project room bindings (T1 §8 / 16 号 §2.4).
-- A room belongs to at most one project as its primary room.
CREATE TABLE IF NOT EXISTS project_rooms (
  -- Matrix room ids are case-sensitive: pin binary collation so the primary
  -- key cannot merge !AbC:server and !abc:server (16 号 §2.4).
  room_id VARCHAR(128) COLLATE utf8mb4_bin NOT NULL PRIMARY KEY,
  project_uid CHAR(26) NOT NULL,
  team_uid CHAR(26) NULL,
  role ENUM('project','task','review','handoff','notification') NOT NULL,
  is_primary TINYINT(1) NOT NULL DEFAULT 0,
  primary_project CHAR(26) GENERATED ALWAYS AS (IF(is_primary=1, project_uid, NULL)) STORED,
  created_at DATETIME(6) NOT NULL,
  KEY idx_project_rooms_project (project_uid, role),
  UNIQUE KEY uk_project_primary (primary_project)
);
