-- work.team_idle_state: A4 (13/30 section 6) completion/idle judgement and
-- the monotonic idle watchdog. One row per team observed by the scanner.
CREATE TABLE IF NOT EXISTS team_idle_state (
  team_id          VARCHAR(64) NOT NULL PRIMARY KEY,
  idle_since       DATETIME(6) NULL,
  last_progress_at DATETIME(6) NULL,
  stalled_windows  INT NOT NULL DEFAULT 0,
  escalated_at     DATETIME(6) NULL,
  escalated_count  INT NOT NULL DEFAULT 0,
  updated_at       DATETIME(6) NOT NULL
)
