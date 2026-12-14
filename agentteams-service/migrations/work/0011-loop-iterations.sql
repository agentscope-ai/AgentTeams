-- work.loop_iterations: iteration record (dispatch/execute/verify/judge).
CREATE TABLE IF NOT EXISTS loop_iterations (
  id            VARCHAR(64) NOT NULL PRIMARY KEY,
  loop_id       VARCHAR(64) NOT NULL,
  occurrence_id VARCHAR(64) NULL,
  n             BIGINT NOT NULL,
  status        VARCHAR(32) NOT NULL DEFAULT 'pending',
  dispatch_ref  VARCHAR(191) NULL,
  self_reported_status VARCHAR(32) NULL,
  review_verdict VARCHAR(32) NULL,
  next_action   VARCHAR(32) NULL,
  summary       VARCHAR(2048) NULL,
  metrics_json  JSON NULL,
  submission_id VARCHAR(128) NULL,
  started_at    DATETIME(6) NULL,
  finished_at   DATETIME(6) NULL,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  UNIQUE KEY uk_loop_iteration_n (loop_id, n),
  KEY idx_loop_iterations_occurrence (occurrence_id, n),
  KEY idx_loop_iterations_status (status, updated_at)
)
