-- work.tasks cancellation durability (upstream taskflow cancel_task).
ALTER TABLE tasks
  ADD COLUMN cancel_reason VARCHAR(1024) NULL,
  ADD COLUMN replacement_task_id VARCHAR(64) NULL,
  ADD COLUMN cancelled_at DATETIME(6) NULL
