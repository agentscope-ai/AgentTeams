-- work.decision_status_history (upstream attention.json history).
CREATE TABLE IF NOT EXISTS decision_status_history (
  history_id CHAR(26) NOT NULL PRIMARY KEY,
  task_id VARCHAR(64) NOT NULL,
  from_status VARCHAR(32) NULL,
  to_status VARCHAR(32) NOT NULL,
  refused_status VARCHAR(32) NULL,
  reason VARCHAR(1024) NULL,
  source VARCHAR(64) NULL,
  actor VARCHAR(200) NULL,
  created_at DATETIME(6) NOT NULL,
  KEY idx_decision_history_task (task_id, created_at)
);
