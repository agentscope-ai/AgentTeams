-- Explicit gaps/omissions: any loss, truncation, unparsable or privacy
-- omission is queryable and exported in the manifest.
CREATE TABLE IF NOT EXISTS session_gaps (
  session_id  VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  start_seq   BIGINT NOT NULL,
  end_seq     BIGINT NOT NULL,
  reason      VARCHAR(64) NOT NULL,
  detected_by VARCHAR(64) NOT NULL,
  detail      JSON NULL,
  created_at  DATETIME(6) NOT NULL,
  resolved_at DATETIME(6) NULL,
  PRIMARY KEY (session_id, start_seq, end_seq),
  KEY idx_gaps_session (session_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
