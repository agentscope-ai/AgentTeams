-- work.task_unblock_conditions: conditional auto-unblock (L1, 59 §8.5).
CREATE TABLE IF NOT EXISTS task_unblock_conditions (
  task_id VARCHAR(64) NOT NULL PRIMARY KEY,
  kind VARCHAR(16) NOT NULL,                -- dependency|approval|attention|time
  ref_id VARCHAR(128) NULL,
  ready_at DATETIME(6) NULL,
  satisfied_at DATETIME(6) NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY idx_unblock_conditions_ready (satisfied_at, kind, ready_at),
  KEY idx_unblock_conditions_ref (kind, ref_id)
)
