-- work.workflow_edges: dependency/approval/conditional edges.
CREATE TABLE IF NOT EXISTS workflow_edges (
  instance_id   CHAR(26) NOT NULL,
  from_node     VARCHAR(128) NOT NULL,
  to_node       VARCHAR(128) NOT NULL,
  edge_type     VARCHAR(16) NOT NULL DEFAULT 'depends_on',
  condition_json JSON NULL,
  PRIMARY KEY (instance_id, from_node, to_node, edge_type),
  KEY idx_workflow_edges_to (instance_id, to_node)
)
