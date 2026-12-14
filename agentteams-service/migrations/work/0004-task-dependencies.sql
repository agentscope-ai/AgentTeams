-- work.task_dependencies: downstream dependency edges between tasks.
CREATE TABLE IF NOT EXISTS task_dependencies (
  task_id            VARCHAR(64) NOT NULL,
  depends_on_task_id VARCHAR(64) NOT NULL,
  state              VARCHAR(32) NOT NULL DEFAULT 'pending',
  updated_at         DATETIME(6) NOT NULL,
  PRIMARY KEY (task_id, depends_on_task_id),
  KEY idx_task_dependencies_dep (depends_on_task_id, state)
)
