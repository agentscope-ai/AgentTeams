-- work.project_nodes: multi-level project tree (subproject/phase/module/work package).
-- Authority follows D141: the work schema is the live project authority; D133/D134/
-- D135/D137 ops migration is NOT executed (superseded). D93/D94/D112 keep the
-- project_node model: subprojects nest, reuse the project uid as the root scope, and
-- inherit the project ACL (child never exceeds parent; MVP uses project-level ACL).
-- Forward-only, MySQL 8 / seekdb 5.7 compatible. No cross-schema FK.
CREATE TABLE IF NOT EXISTS project_nodes (
  node_id        CHAR(26) NOT NULL PRIMARY KEY,
  project_uid    CHAR(26) NOT NULL,
  parent_node_id CHAR(26) NULL,
  node_kind      VARCHAR(32) NOT NULL DEFAULT 'subproject',
  name           VARCHAR(255) NOT NULL,
  path           VARCHAR(1024) NOT NULL,
  metadata_json  JSON NULL,
  created_at     DATETIME(6) NOT NULL,
  updated_at     DATETIME(6) NOT NULL,
  KEY idx_project_nodes_project (project_uid, parent_node_id),
  KEY idx_project_nodes_parent (parent_node_id)
)