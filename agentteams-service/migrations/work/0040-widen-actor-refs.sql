-- 0040-widen-actor-refs.sql
-- Actor/principal columns hold the canonical actor ref from claims:
-- worker name (<=253 chars), human username, or Matrix MXID -- not ULIDs.
-- See 68-MFGraph-R4b接入答复 §3/§6. Widen the CHAR(26) columns so long refs
-- (Matrix IDs / long worker names) are stored without truncation; identifiers
-- that are genuinely ULIDs (project_uid/task_id/...) are left unchanged.

ALTER TABLE approvals
  MODIFY COLUMN requested_by_uid VARCHAR(191) NOT NULL,
  MODIFY COLUMN approver_uid VARCHAR(191) NULL;

ALTER TABLE workflow_templates
  MODIFY COLUMN created_by_principal_uid VARCHAR(191) NOT NULL;

ALTER TABLE workflow_template_versions
  MODIFY COLUMN created_by_principal_uid VARCHAR(191) NOT NULL;

ALTER TABLE workflow_instances
  MODIFY COLUMN created_by_principal_uid VARCHAR(191) NOT NULL;

ALTER TABLE workflow_approvals
  MODIFY COLUMN reviewer_uid VARCHAR(191) NOT NULL;

ALTER TABLE workflow_checkpoints
  MODIFY COLUMN created_by_principal_uid VARCHAR(191) NOT NULL;

ALTER TABLE project_members
  MODIFY COLUMN principal_uid VARCHAR(191) NOT NULL;
