-- work.projects + work.loops: workflow linkage (16 §4.9 L408-426; B25 closes
-- the three B11 leftovers):
--   projects.workflow_instance_id = the project main instance (scope='project',
--     instance_key='default'); backfilled in the same transaction as every
--     creation path (legacy import, template instantiate, U6 lazy workstream).
--   loops.workflow_instance_id/workflow_node_key = the node a loop attaches to
--     (16 §3.1 loop node): instance = the project main instance, node_key =
--     the workflow_nodes node_key bound to the loop's task (task_id fallback).
-- 16 L426: no FK, application-layer consistency.
--
-- Conventions (0056): idempotent re-apply; the runner (applyOne) tolerates
-- ER_DUP_KEYNAME (1061) for indexes, duplicate columns (1060) not by design.
ALTER TABLE projects
  ADD COLUMN workflow_instance_id CHAR(26) NULL,
  ADD KEY idx_projects_wf_instance (workflow_instance_id);

ALTER TABLE loops
  ADD COLUMN workflow_instance_id CHAR(26) NULL,
  ADD COLUMN workflow_node_key VARCHAR(128) NULL,
  ADD KEY idx_loops_wf_instance (workflow_instance_id),
  ADD KEY idx_loops_wf_node (workflow_node_key);
