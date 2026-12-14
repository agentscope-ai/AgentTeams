-- work.task_checkpoints: point-in-time task business state for restore.
CREATE TABLE IF NOT EXISTS task_checkpoints (
  checkpoint_id CHAR(64) NOT NULL PRIMARY KEY,
  team_uid      CHAR(26) NULL,
  project_uid   CHAR(26) NULL,
  task_id       VARCHAR(64) NOT NULL,
  seq           BIGINT NOT NULL,
  kind          VARCHAR(32) NOT NULL,
  name          VARCHAR(255) NULL,
  state_json    JSON NOT NULL,
  state_hash    CHAR(64) NOT NULL,
  parent_checkpoint_id CHAR(64) NULL,
  restore_of_checkpoint_id CHAR(64) NULL,
  created_by_type VARCHAR(16) NULL,
  created_by_id VARCHAR(128) NULL,
  pinned        TINYINT(1) NOT NULL DEFAULT 0,
  expires_at    DATETIME(6) NULL,
  created_at    DATETIME(6) NOT NULL,
  UNIQUE KEY uk_task_checkpoints_seq (task_id, seq),
  KEY idx_task_checkpoints_kind (task_id, kind, created_at),
  KEY idx_task_checkpoints_expiry (expires_at)
)
