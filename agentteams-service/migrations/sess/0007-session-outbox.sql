-- Domain-local outbox; payload carries ids/versions, never transcript content.
CREATE TABLE IF NOT EXISTS session_outbox (
  seq BIGINT AUTO_INCREMENT PRIMARY KEY,
  aggregate_type VARCHAR(32) NOT NULL,
  aggregate_id   VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  session_id     VARCHAR(191) COLLATE utf8mb4_bin NULL,
  team_id        VARCHAR(191) COLLATE utf8mb4_bin NULL,
  event_type     VARCHAR(64) NOT NULL,
  payload        JSON NOT NULL,
  created_at     DATETIME(6) NOT NULL,
  published_at   DATETIME(6) NULL,
  attempts       INT NOT NULL DEFAULT 0,
  last_error     TEXT NULL,
  KEY idx_session_outbox_pending (published_at, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
