-- work.workflow_nodes: node graph (task/approval/automation/milestone/subworkflow).
CREATE TABLE IF NOT EXISTS workflow_nodes (
  instance_id   CHAR(26) NOT NULL,
  node_key      VARCHAR(128) NOT NULL,
  node_type     VARCHAR(16) NOT NULL,
  title         VARCHAR(512) NOT NULL,
  status        VARCHAR(32) NOT NULL DEFAULT 'pending',
  team_uid      CHAR(26) NULL,
  assignee_type VARCHAR(16) NULL,
  assignee_id   VARCHAR(128) NULL,
  task_id       VARCHAR(64) NULL,
  child_instance_id CHAR(26) NULL,
  config_json   JSON NULL,
  entered_at    DATETIME(6) NULL,
  completed_at  DATETIME(6) NULL,
  updated_at    DATETIME(6) NOT NULL,
  version       BIGINT NOT NULL DEFAULT 1,
  PRIMARY KEY (instance_id, node_key),
  UNIQUE KEY uk_workflow_node_task (task_id),
  KEY idx_workflow_nodes_status (instance_id, status, updated_at),
  KEY idx_workflow_nodes_team (team_uid, status),
  KEY idx_workflow_nodes_child (child_instance_id)
)
