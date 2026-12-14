-- 0002: memory_promotions - promotion audit trail (reserved; no writer yet).
-- The anchor identity reuses the pc_anchors registry (anchor_type +
-- anchor_id, 0001-pc-anchors.sql): memory keeps no second anchor table
-- and no cross-schema/cross-table FK (D52). Forward-only.
CREATE TABLE IF NOT EXISTS memory_promotions (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  source_ref VARCHAR(512) NOT NULL,       -- PC Source id / contribution id
  entry_ref VARCHAR(512) NOT NULL,        -- PC artifact id/revision
  actor VARCHAR(256) NOT NULL,
  rationale TEXT,
  created_at DATETIME(6) NOT NULL,
  KEY idx_memory_promotions_anchor (anchor_type, anchor_id, created_at)
);
