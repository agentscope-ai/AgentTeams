-- work.workflow_events: timeline query indexes (U5-3 / C4). Source: doc 16
-- (16-数据模型/工作流数据库化与分区模型-20261111.md, §4.6, L340-343):
--   KEY idx_workflow_events_project (project_uid, created_at)   -- already present since 0017, skipped
--   KEY idx_workflow_events_team (team_uid, created_at)
--   KEY idx_workflow_events_task_event (task_event_id)
--   KEY idx_workflow_events_type (instance_id, event_type, created_at)
-- 0017-workflow-events.sql shipped only idx_workflow_events_project (same
-- name and columns as doc 16 L340), so this file adds the other three of the
-- four doc-16 indexes. Column names follow the live table (team_uid,
-- task_event_id), not team_id/task_id.
--
-- Idempotency: one ALTER per index so the runner's ER_DUP_KEYNAME (1061)
-- tolerance (internal/kernel/db/migrate.go, applyOne) applies per statement:
-- a re-run after a crash records each existing index as already applied
-- instead of failing the whole file (a single multi-ADD ALTER would fail as
-- a unit on the first duplicate key name and skip the rest). MySQL has no
-- ADD INDEX IF NOT EXISTS; see 0054 for the full note.
ALTER TABLE workflow_events
  ADD KEY idx_workflow_events_team (team_uid, created_at);
ALTER TABLE workflow_events
  ADD KEY idx_workflow_events_task_event (task_event_id);
ALTER TABLE workflow_events
  ADD KEY idx_workflow_events_type (instance_id, event_type, created_at);
