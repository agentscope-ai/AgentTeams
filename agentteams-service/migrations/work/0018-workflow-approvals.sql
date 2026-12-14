-- work.workflow_approvals: reviewer decision on an approval node.
CREATE TABLE IF NOT EXISTS workflow_approvals (
  approval_id   CHAR(26) NOT NULL PRIMARY KEY,
  project_uid   CHAR(26) NOT NULL,
  instance_id   CHAR(26) NOT NULL,
  node_key      VARCHAR(128) NOT NULL,
  reviewer_uid  CHAR(26) NOT NULL,
  decision      VARCHAR(16) NOT NULL,
  comment       VARCHAR(2048) NULL,
  request_id    VARCHAR(64) NULL,
  decided_at    DATETIME(6) NOT NULL,
  KEY idx_workflow_approvals_node (instance_id, node_key, decided_at)
)
