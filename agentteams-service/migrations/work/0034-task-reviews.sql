-- work.task_reviews: one review object per task submission (upstream review_task).
CREATE TABLE IF NOT EXISTS task_reviews (
  review_id CHAR(26) NOT NULL PRIMARY KEY,
  task_id VARCHAR(64) NOT NULL,
  project_uid CHAR(26) NULL,
  verdict VARCHAR(8) NOT NULL,
  reviewer VARCHAR(191) NOT NULL,
  reviewer_source VARCHAR(16) NULL,
  reviewer_team VARCHAR(191) NULL,
  note VARCHAR(2048) NULL,
  scorecard_json JSON NULL,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_task_reviews_task (task_id)
)
