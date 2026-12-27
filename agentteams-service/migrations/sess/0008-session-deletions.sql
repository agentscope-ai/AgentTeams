-- Retention/deletion ledger: soft delete and hard purge both leave a tombstone.
CREATE TABLE IF NOT EXISTS session_deletions (
  deletion_id  VARCHAR(128) NOT NULL PRIMARY KEY,
  session_id   VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  requested_by VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  reason       VARCHAR(512) NULL,
  mode         VARCHAR(8) NOT NULL,
  state        VARCHAR(16) NOT NULL,
  created_at   DATETIME(6) NOT NULL,
  purged_at    DATETIME(6) NULL,
  KEY idx_session_deletions_state (state),
  KEY idx_session_deletions_session (session_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
