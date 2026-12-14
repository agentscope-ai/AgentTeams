-- work.tasks review-gate columns (A5, 13/30 §7): reviewer list, round budget,
-- gate status, current round. Additive to the upstream single review
-- (0034 task_reviews, untouched). First-cast-decides settlement.
-- One statement per the migrator contract (applyOne = single ExecContext).
ALTER TABLE tasks ADD COLUMN reviewers_json TEXT NULL, ADD COLUMN max_review_rounds INT NOT NULL DEFAULT 3, ADD COLUMN review_status VARCHAR(16) NOT NULL DEFAULT 'none', ADD COLUMN review_round INT NOT NULL DEFAULT 0;
