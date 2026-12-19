-- work.task_outbox: transaction-closure notifications (task events).
-- The module may INSERT ops.outbox only as an exception (59 §10 decision 3);
-- this table keeps the task payload local and lets a dispatcher forward it.
CREATE TABLE IF NOT EXISTS task_outbox (
  id CHAR(26) NOT NULL PRIMARY KEY,
  project_uid CHAR(26) NOT NULL,
  task_id VARCHAR(64) NULL,
  event_kind VARCHAR(64) NOT NULL,
  payload_json JSON NOT NULL,
  status VARCHAR(16) NOT NULL DEFAULT 'pending',
  attempts INT NOT NULL DEFAULT 0,
  available_at DATETIME(6) NOT NULL,
  dispatched_at DATETIME(6) NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY idx_task_outbox_pending (status, available_at),
  KEY idx_task_outbox_task (task_id, created_at)
)
