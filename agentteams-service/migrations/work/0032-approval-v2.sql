-- work.approvals v2: 21/D132 approval fields (role/quorum/approver type and resolved provenance).
ALTER TABLE approvals
  ADD COLUMN required_role VARCHAR(16) NULL,
  ADD COLUMN quorum INT NOT NULL DEFAULT 1,
  ADD COLUMN approver_type VARCHAR(16) NULL,
  ADD COLUMN decision VARCHAR(16) NULL,
  ADD COLUMN resolved_role VARCHAR(16) NULL,
  ADD COLUMN resolved_via VARCHAR(16) NULL,
  ADD COLUMN resolved_actor VARCHAR(128) NULL
