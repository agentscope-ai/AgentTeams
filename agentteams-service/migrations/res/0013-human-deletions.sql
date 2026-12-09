-- R2-5a humans: deletion tombstone, same pattern as team_deletions. The
-- humans projection has no deleted_at column; a separate table keeps the
-- human_uid mapping for project_members/ACL history while hiding the row.
CREATE TABLE IF NOT EXISTS human_deletions (
  human_uid CHAR(26) NOT NULL PRIMARY KEY,
  deleted_at DATETIME(6) NOT NULL,
  reason VARCHAR(64) NULL
);
