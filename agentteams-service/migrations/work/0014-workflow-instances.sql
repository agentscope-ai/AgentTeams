-- work.workflow_instances: project instance and per-team workstream instances.
CREATE TABLE IF NOT EXISTS workflow_instances (
  instance_id   CHAR(26) NOT NULL PRIMARY KEY,
  project_uid   CHAR(26) NOT NULL,
  team_uid      CHAR(26) NULL,
  parent_instance_id CHAR(26) NULL,
  scope         VARCHAR(16) NOT NULL,
  instance_key  VARCHAR(128) NOT NULL,
  template_id   CHAR(26) NULL,
  template_version INT NULL,
  status        VARCHAR(32) NOT NULL DEFAULT 'active',
  version       BIGINT NOT NULL DEFAULT 1,
  scope_node_id CHAR(26) NULL,
  current_nodes_json JSON NULL,
  created_by_type VARCHAR(16) NOT NULL,
  created_by_principal_uid CHAR(26) NOT NULL,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  team_uid_key  CHAR(26) GENERATED ALWAYS AS (IFNULL(team_uid,'')) STORED,
  UNIQUE KEY uk_workflow_instance (project_uid, scope, team_uid_key, instance_key),
  KEY idx_workflow_instances_project (project_uid, status, updated_at),
  KEY idx_workflow_instances_team (team_uid, status, updated_at),
  KEY idx_workflow_instances_parent (parent_instance_id)
)
