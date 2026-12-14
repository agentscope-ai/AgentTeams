-- work.loop_iterations: kick delivery tri-state (accepted/delivered/answered, 23 §4).
ALTER TABLE loop_iterations
  ADD COLUMN kick_state VARCHAR(16) NULL,
  ADD COLUMN kick_ref VARCHAR(191) NULL,
  ADD COLUMN accepted_at DATETIME(6) NULL,
  ADD COLUMN delivered_at DATETIME(6) NULL,
  ADD COLUMN answered_at DATETIME(6) NULL
