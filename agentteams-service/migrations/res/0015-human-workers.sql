-- R2-6a: Human.spec.accessibleWorkers expansion.
CREATE TABLE IF NOT EXISTS human_workers (
  human_uid CHAR(26) NOT NULL,
  worker_name VARCHAR(253) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (human_uid, worker_name),
  KEY idx_human_workers_worker (worker_name)
);
