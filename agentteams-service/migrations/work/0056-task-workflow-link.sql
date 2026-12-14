-- work.tasks: workflow linkage (16 §4.9 与 tasks/loops 的接线, L414-426;
-- forward-looking L424: "tasks.workflow_instance_id/workflow_node_key =
-- 任务所属节点（workstream 或 project）"). 16 L426: 不加 FK，应用层保证一致。
--
-- A1 slice (B9 follow-up): the task Create hook (U6 lazy workstream
-- generation) and the workflow Transition node sync populate these in the
-- same transaction as the task write; the workflow read paths can then join
-- tasks <-> workflow_nodes without a cross-instance guess.
--
-- Conventions (0043/0054/0055): single-statement migration, idempotent
-- re-apply = clean up the schema first, then re-apply. The runner
-- (internal/kernel/db/migrate.go applyOne) tolerates ER_DUP_KEYNAME (1061)
-- for the index; a duplicate column (1060) is not tolerated by design.
ALTER TABLE tasks
  ADD COLUMN workflow_instance_id CHAR(26) NULL,
  ADD COLUMN workflow_node_key VARCHAR(128) NULL,
  ADD KEY idx_tasks_wf_instance (workflow_instance_id);
