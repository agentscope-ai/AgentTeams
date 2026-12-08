-- work.task_review_votes: per-round reviewer votes for the A5 review gate
-- (13/30 §7, first-cast decides). One row per voter per round; the first
-- valid vote settles the round. Escalation (rounds exhausted) is decided
-- by an admin via the gate endpoint, not stored as a vote.
CREATE TABLE IF NOT EXISTS task_review_votes (
  id CHAR(26) NOT NULL PRIMARY KEY,
  task_id VARCHAR(64) NOT NULL,
  review_round INT NOT NULL,
  voter_type VARCHAR(16) NOT NULL,
  voter_id VARCHAR(128) NOT NULL,
  verdict VARCHAR(16) NOT NULL,
  note VARCHAR(512) NULL,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_task_review_votes (task_id, review_round, voter_id),
  KEY idx_task_review_votes_task (task_id, created_at)
);
