-- R2-5a: deletion tombstone for teams. res.teams has no deleted_at in the
-- T1 §8 baseline and ALTER ... ADD COLUMN is not idempotent on MySQL, so the
-- tombstone lives in its own table. The read path filters on it and an
-- importer upsert clears it (delete -> recreate keeps the same team_uid).
CREATE TABLE IF NOT EXISTS team_deletions (
  team_uid CHAR(26) NOT NULL PRIMARY KEY,
  deleted_at DATETIME(6) NOT NULL,
  reason VARCHAR(64) NULL
);
