-- 0005: knowledge_edges - the derived index (drop/rebuild allowed).
-- Anchor identity references pc_anchors; both endpoints live in the same
-- anchor (scope-local graph).
CREATE TABLE IF NOT EXISTS knowledge_edges (
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  src_id VARCHAR(191) NOT NULL,
  dst_id VARCHAR(191) NOT NULL,
  kind VARCHAR(32) NOT NULL,              -- wikilink|source|promotion|reference
  PRIMARY KEY (anchor_type, anchor_id, src_id, dst_id, kind)
);
