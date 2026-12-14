-- work.workflow_checkpoints: workflow instance state snapshots.
CREATE TABLE IF NOT EXISTS workflow_checkpoints (
  checkpoint_id CHAR(26) NOT NULL PRIMARY KEY,
  project_uid   CHAR(26) NOT NULL,
  instance_id   CHAR(26) NOT NULL,
  seq           BIGINT NOT NULL,
  kind          VARCHAR(16) NOT NULL,
  name          VARCHAR(255) NULL,
  state_json    JSON NOT NULL,
  state_hash    CHAR(64) NOT NULL,
  parent_checkpoint_id CHAR(26) NULL,
  created_by_type VARCHAR(16) NOT NULL,
  created_by_principal_uid CHAR(26) NOT NULL,
  pinned        TINYINT(1) NOT NULL DEFAULT 0,
  expires_at    DATETIME(6) NULL,
  created_at    DATETIME(6) NOT NULL,
  UNIQUE KEY uk_workflow_checkpoints_seq (instance_id, seq),
  KEY idx_workflow_checkpoints_expiry (expires_at)
)
