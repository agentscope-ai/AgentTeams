-- work.loop_occurrences A3 (13/30 section 5): trigger dispatch identity and the
-- accepted -> delivered -> answered state machine. Identity is copied from the
-- owning loop at occurrence creation (tripartite identity: owner/sender/target).
ALTER TABLE loop_occurrences
  ADD COLUMN task_id VARCHAR(64) NULL,
  ADD COLUMN sender_type VARCHAR(16) NULL,
  ADD COLUMN sender_id VARCHAR(128) NULL,
  ADD COLUMN room_id VARCHAR(191) NULL,
  ADD COLUMN owner_type VARCHAR(16) NULL,
  ADD COLUMN owner_id VARCHAR(191) NULL,
  ADD COLUMN delivered_at DATETIME(6) NULL,
  ADD KEY idx_occurrences_task (task_id)
