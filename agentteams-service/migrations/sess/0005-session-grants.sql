-- Explicit per-session grants (incremental authorization; relationship ACL
-- is resolved from res/work/Matrix at read time). Policy defaults stay closed.
CREATE TABLE IF NOT EXISTS session_grants (
  grant_id     VARCHAR(128) NOT NULL,
  session_id   VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  subject_type VARCHAR(16)  NOT NULL,
  subject_id   VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  role         VARCHAR(16)  NOT NULL,
  granted_by   VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  expires_at   DATETIME(6)  NULL,
  created_at   DATETIME(6)  NOT NULL,
  revoked_at   DATETIME(6)  NULL,
  PRIMARY KEY (grant_id),
  UNIQUE KEY uk_session_grants (session_id, subject_type, subject_id, role),
  KEY idx_grants_subject (subject_type, subject_id, session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
