-- work.approvals: generic approvals (task restore/delete, project actions).
CREATE TABLE IF NOT EXISTS approvals (
  approval_id   CHAR(26) NOT NULL PRIMARY KEY,
  subject_type  VARCHAR(32) NOT NULL,
  subject_id    VARCHAR(191) NOT NULL,
  action        VARCHAR(32) NOT NULL,
  checkpoint_id VARCHAR(64) NULL,
  requested_by_uid CHAR(26) NOT NULL,
  approver_uid  CHAR(26) NULL,
  status        VARCHAR(16) NOT NULL DEFAULT 'pending',
  request_id    VARCHAR(64) NULL,
  reason        VARCHAR(2048) NULL,
  comment       VARCHAR(2048) NULL,
  version       BIGINT NOT NULL DEFAULT 1,
  expires_at    DATETIME(6) NULL,
  decided_at    DATETIME(6) NULL,
  created_at    DATETIME(6) NOT NULL,
  KEY idx_approvals_subject (subject_type, subject_id, status),
  KEY idx_approvals_status (status, expires_at)
)
