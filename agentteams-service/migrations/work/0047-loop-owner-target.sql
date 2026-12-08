-- work.loops A2 (13/30 section 4): scheduled plans as first-class objects.
-- Independent plans (no project/team) become possible; owner/target/sender/
-- prompt identity columns added per the coordination-packet alignment (13/30 section 12.2).
ALTER TABLE loops
  MODIFY COLUMN team_uid CHAR(26) NULL,
  MODIFY COLUMN project_uid CHAR(26) NULL,
  ADD COLUMN task_id VARCHAR(64) NULL,
  ADD COLUMN owner_type VARCHAR(16) NULL,
  ADD COLUMN owner_id VARCHAR(191) NULL,
  ADD COLUMN target_kind VARCHAR(16) NULL,
  ADD COLUMN target_id VARCHAR(191) NULL,
  ADD COLUMN target_room_id VARCHAR(191) NULL,
  ADD COLUMN sender_type VARCHAR(16) NULL,
  ADD COLUMN sender_id VARCHAR(128) NULL,
  ADD COLUMN prompt TEXT NULL,
  ADD KEY idx_loops_owner (owner_type, owner_id)
