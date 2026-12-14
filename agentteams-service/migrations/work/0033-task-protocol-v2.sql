-- work.task protocol v2 (upstream TeamHarness W2): decision classes, submission
-- identity/result fences and the review record.
ALTER TABLE tasks
  ADD COLUMN decision_class VARCHAR(8) NULL,
  ADD COLUMN submitted_by_type VARCHAR(16) NULL,
  ADD COLUMN submitted_by_id VARCHAR(128) NULL,
  ADD COLUMN submitted_at DATETIME(6) NULL,
  ADD COLUMN result_status VARCHAR(32) NULL,
  ADD COLUMN result_json JSON NULL,
  ADD COLUMN result_digest CHAR(64) NULL;
