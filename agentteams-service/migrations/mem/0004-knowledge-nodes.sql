-- 0004: knowledge_nodes - the derived index (drop/rebuild allowed, never
-- the source of truth; the knowledge indexer rebuilds it). Anchor identity
-- references pc_anchors; node ids are the Knowledge API ids.
CREATE TABLE IF NOT EXISTS knowledge_nodes (
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  node_id VARCHAR(191) NOT NULL,
  kind VARCHAR(32) NOT NULL,              -- document|profile|memory|source|digest|daily|handoff|experience|skill
  path VARCHAR(1024) NOT NULL,
  title VARCHAR(512),
  version BIGINT,
  meta JSON,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (anchor_type, anchor_id, node_id),
  KEY idx_knowledge_nodes_path (anchor_type, anchor_id, path(255))
);
