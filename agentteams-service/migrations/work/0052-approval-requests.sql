-- work.approval_requests: quorum-based approval records (U5).
-- Folded in 2026-11-18 from the retired R3-1 parallel bundle (modules/taskforge/migrations/0017_approval_requests.sql);
-- status is VARCHAR(16), not ENUM, per the work/ enum-like column convention (seekdb).
CREATE TABLE IF NOT EXISTS approval_requests (
  approval_id CHAR(26) NOT NULL PRIMARY KEY,
  subject_type VARCHAR(32) NOT NULL,
  subject_id VARCHAR(64) NOT NULL,
  action VARCHAR(64) NOT NULL,
  requester_type VARCHAR(16) NOT NULL,
  requester_id VARCHAR(128) NOT NULL,
  required_role VARCHAR(32) NULL,
  quorum INT NOT NULL DEFAULT 1,
  approver_type VARCHAR(16) NULL,
  approver_id VARCHAR(128) NULL,
  status VARCHAR(16) NOT NULL DEFAULT 'pending',
  resolved_role VARCHAR(32) NULL,
  resolved_via VARCHAR(32) NULL,
  resolved_actor VARCHAR(256) NULL,
  request_id VARCHAR(64) NOT NULL DEFAULT '',
  reason TEXT NULL,
  comment TEXT NULL,
  expires_at DATETIME(6) NULL,
  version BIGINT NOT NULL DEFAULT 1,
  created_at DATETIME(6) NOT NULL,
  decided_at DATETIME(6) NULL,
  UNIQUE KEY uk_approval_request (subject_type, subject_id, action, request_id),
  KEY idx_approval_subject_status (subject_type, subject_id, status, created_at),
  KEY idx_approval_approver (approver_type, approver_id, status, created_at)
);
