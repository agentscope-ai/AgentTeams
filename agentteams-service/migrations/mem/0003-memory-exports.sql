-- 0003: memory_exports - completed exports (also written to storage_refs).
-- Anchor identity references pc_anchors (anchor_type + anchor_id).
CREATE TABLE IF NOT EXISTS memory_exports (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  `format` VARCHAR(16) NOT NULL,
  object_key VARCHAR(1024) NOT NULL,
  sha256 CHAR(64) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  KEY idx_memory_exports_anchor (anchor_type, anchor_id, created_at)
);
