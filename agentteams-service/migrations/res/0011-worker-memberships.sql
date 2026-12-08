-- R2-4b: team membership imported from Team.spec.workerMembers. One row
-- per worker (a worker belongs to at most one team); the response layer uses
-- it for the team/role fields that res.workers cannot carry (T1 §8 has no
-- role column and ALTER is not idempotent on MySQL).
CREATE TABLE IF NOT EXISTS worker_memberships (
  worker_name VARCHAR(253) NOT NULL PRIMARY KEY,
  worker_uid CHAR(26) NULL,
  team_uid CHAR(26) NOT NULL,
  team_slug VARCHAR(64) NOT NULL,
  role ENUM('team_leader','worker') NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY idx_worker_memberships_team (team_uid)
);
