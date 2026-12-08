-- work.tasks.parent_task_id: main-task/subtask hierarchy (upstream #1640).
-- Nullable: legacy tasks and root/main tasks keep NULL; subtasks point at
-- their main task. The index serves the roots-only board view and the
-- "unfinished subtasks" completion gate.
ALTER TABLE tasks ADD COLUMN parent_task_id VARCHAR(64) NULL, ADD INDEX idx_tasks_parent (project_uid, parent_task_id, status)
