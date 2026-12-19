-- work.attention_records + decision_status_history (upstream attention.json).
CREATE TABLE IF NOT EXISTS attention_records (
  attention_id CHAR(26) NOT NULL PRIMARY KEY,
  task_id VARCHAR(64) NOT NULL,
  project_uid CHAR(26) NULL,
  kind VARCHAR(16) NOT NULL,
  question VARCHAR(500) NOT NULL,
  attempt INT NOT NULL DEFAULT 1,
  options_json JSON NULL,
  suggested VARCHAR(64) NULL,
  timeout_at DATETIME(6) NULL,
  resolved TINYINT(1) NOT NULL DEFAULT 0,
  resolved_via VARCHAR(16) NULL,
  resolved_by VARCHAR(191) NULL,
  resolved_actor VARCHAR(200) NULL,
  resolved_role VARCHAR(16) NULL,
  resolved_at DATETIME(6) NULL,
  stall_count INT NOT NULL DEFAULT 0,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY idx_attention_task (task_id, kind, resolved)
);
