-- work.tasks checklist (P2 checklist A+): the task service-policy gate.
-- Each task may carry a checklist of entries (JSON array of {text, done})
-- plus denormalized done/total counters so the accept gate is a single row
-- check. A checklist exists only when checklist_total > 0.
ALTER TABLE tasks
  ADD COLUMN checklist_json JSON NULL,
  ADD COLUMN checklist_done INT NOT NULL DEFAULT 0,
  ADD COLUMN checklist_total INT NOT NULL DEFAULT 0;
