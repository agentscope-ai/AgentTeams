-- work.workflow_approvals: at most one decision per (instance, node, reviewer,
-- request) tuple (U5-3 / C3). 0018-workflow-approvals.sql created the table
-- without this unique key. Source: doc 16 (16-数据模型/工作流数据库化与分区模型-20261111.md,
-- §4.7, L374): UNIQUE KEY uk_workflow_approval (instance_id, node_key,
-- reviewer_uid, request_id).
--
-- Idempotency: MySQL has no ADD ... IF NOT EXISTS. The runner
-- (internal/kernel/db/migrate.go, applyOne) treats ER_DUP_KEYNAME (1061) on a
-- re-applied statement as already applied and records the version, so this
-- file is safe to re-apply in the crash window between the auto-committed
-- DDL and the schema_migrations record. ER_DUP_ENTRY (1062) is NOT
-- tolerated: on a live schema holding duplicate rows, clean them up before
-- applying. MySQL treats NULL request_id as distinct in a UNIQUE key, so
-- several NULL-request_id rows per (instance, node, reviewer) stay possible,
-- exactly per the doc-16 L374 wording.
ALTER TABLE workflow_approvals
  ADD UNIQUE KEY uk_workflow_approval (instance_id, node_key, reviewer_uid, request_id);
