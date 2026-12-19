-- work.tasks origin-family columns (S4, G2(b), DECISION-BATCH-20261121-NIGHT).
-- The controller-side dispatch/lineage fields the typed row carries so the
-- R1 service can be the sole write authority (U4-4) without the controller
-- smuggling them through tasks.metadata_json.
--
-- App-level immutability (G2(b)): only the task CREATE path may write these
-- columns (store.Create); no UPDATE statement in the task module sets them,
-- so the guarantee is structural, not enforced by trigger.
--
-- Forward-only, MySQL 8 / seekdb 5.7 compatible. The runner treats a
-- re-applied ALTER that fails ER_DUP_FIELDNAME as already applied
-- (crash-window net).
ALTER TABLE tasks
  ADD COLUMN source_event_id VARCHAR(128) NULL,
  ADD COLUMN final_recipient_type VARCHAR(16) NULL,
  ADD COLUMN final_recipient_id VARCHAR(128) NULL,
  ADD COLUMN dispatch_agent_id VARCHAR(128) NULL;
