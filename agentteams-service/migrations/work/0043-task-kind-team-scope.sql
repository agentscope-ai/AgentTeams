-- work.tasks A1 (13/30 section 3 + section 12.2, upstream #1646 vocabulary):
-- the project becomes an optional grouping. Tasks carry their dispatch team,
-- their main/execution kind, and (for project-less tasks) the scope that
-- resolves access: team | agent | principal.
-- Backward compatible: existing tasks keep their project; project-less
-- resolution is additive (scope_type default 'team'), so legacy behavior is
-- unchanged. The team_id backfill for legacy rows is 0044.
-- Single statement (migrator contract: one ExecContext per file).
ALTER TABLE tasks
  MODIFY project_uid CHAR(26) NULL,
  ADD COLUMN task_kind VARCHAR(16) NOT NULL DEFAULT 'main',
  ADD COLUMN team_id CHAR(26) NULL,
  ADD COLUMN main_task_id VARCHAR(64) NULL,
  ADD COLUMN scope_type VARCHAR(16) NOT NULL DEFAULT 'team',
  ADD COLUMN scope_id VARCHAR(191) NULL,
  ADD INDEX idx_tasks_kind_main (task_kind, main_task_id, status),
  ADD INDEX idx_tasks_scope (scope_type, scope_id);
