-- work.tasks Persist watch (upstream #2095, task_persist.go).
-- One JSON column mirrors the upstream meta.json `persist` sub-object
-- (mode/goal/generation/deadline/maxTokens/state/fingerprint/...) instead of
-- scattering it across ten columns. `paused` is a view derivation only:
-- the canonical `status` column never gains a tenth state.
--
-- Forward-only, MySQL 8 / seekdb 5.7 compatible. The runner treats a
-- re-applied ALTER that fails ER_DUP_FIELDNAME as already applied
-- (crash-window net).
ALTER TABLE tasks
  ADD COLUMN persist_json JSON NULL
    COMMENT 'Persist watch sub-object (upstream meta.json persist), derived paused only',
  ADD KEY idx_tasks_persist_main (task_kind, status, updated_at);
