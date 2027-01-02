-- work.task_artifacts: additive registry extension (R3, 2026-12-24/25 user
-- decision: extend task_artifacts, do NOT create a second table).
--
-- task_artifacts is the artifact-declaration registry, not only the
-- completion-time projection:
--   scope_kind  task|project|room        (existing rows are task)
--   scope_id    task_id / project_uid / room id (for non-task scopes)
--   kind        file|report|image|long_message|result|attachment|...
--   state       active|declared|submitted|accepted|rejected|superseded|
--               archived|historical      (existing rows are active)
--   provenance_json  source provenance (legacy key, room/event/mxc,
--                    import batch, ...); NULL for rows without provenance
--   declared_flag    1 = explicitly declared artifact (e.g. a report or
--                    attachment), 0 = completion-time projection
--   content_ref_json / sha256 / version / source keep their existing shape.
--
-- task_id becomes nullable so a project-scope or room-scope row does not
-- need a task: artifact_id stays the primary key, and task_artifacts has no
-- FK on task_id, so no existing writer/reader breaks. Existing task rows
-- keep task_id and are backfilled to scope_kind='task', scope_id=task_id.
--
-- Forward-only, MySQL 8 / seekdb 5.7 compatible. The runner tolerates a
-- re-applied ALTER that fails ER_DUP_FIELDNAME/ER_DUP_KEYNAME (crash-window
-- net); the backfill UPDATEs are idempotent (scope_id IS NULL guard).
ALTER TABLE task_artifacts
  ADD COLUMN scope_kind VARCHAR(16) NOT NULL DEFAULT 'task' AFTER project_uid,
  ADD COLUMN scope_id VARCHAR(128) NULL AFTER scope_kind,
  ADD COLUMN kind VARCHAR(32) NOT NULL DEFAULT 'file' AFTER scope_id,
  ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'active' AFTER kind,
  ADD COLUMN provenance_json JSON NULL AFTER content_ref_json,
  ADD COLUMN declared_flag TINYINT(1) NOT NULL DEFAULT 0 AFTER provenance_json,
  MODIFY COLUMN task_id VARCHAR(64) NULL,
  ADD KEY idx_task_artifacts_scope (scope_kind, scope_id, created_at);

UPDATE task_artifacts SET scope_id = task_id WHERE scope_id IS NULL AND task_id IS NOT NULL;
UPDATE task_artifacts SET scope_id = project_uid WHERE scope_id IS NULL AND project_uid IS NOT NULL;
