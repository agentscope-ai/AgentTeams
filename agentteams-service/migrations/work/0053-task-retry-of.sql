-- work.tasks.retry_of_task_id: retry lineage pointer (U5).
-- Folded in 2026-11-18 from the retired R3-1 parallel bundle (modules/taskforge/migrations/0016_task_retry_of.sql).
ALTER TABLE tasks
  ADD COLUMN retry_of_task_id VARCHAR(64) NULL,
  ADD KEY idx_tasks_retry_of (retry_of_task_id);
