-- D127 (ops owns platform metadata): PowerContext anchor registry
-- (ScopeBinding anchor -> PC scope). Platform-owned; mem belongs to PC
-- Alembic only. Forward-only.
-- MySQL 8 / seekdb compatible. No cross-schema FK (D52).
CREATE TABLE IF NOT EXISTS pc_anchors (
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  pc_scope_id VARCHAR(191) NOT NULL,
  backend_kind VARCHAR(32) NOT NULL DEFAULT 'powercontext',
  capabilities_json TEXT NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (anchor_type, anchor_id),
  UNIQUE KEY uk_pc_anchors_scope (pc_scope_id)
);
