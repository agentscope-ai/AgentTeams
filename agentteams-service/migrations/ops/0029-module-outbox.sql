-- MFGraph / generic module event outbox (2026-11-16).
-- ops.outbox is worker-provision specific (worker_name NOT NULL); this table is
-- the generic module->host event channel. Modules INSERT here in the same
-- transaction as their business write (cross-schema, same instance; 59 §4.7).
-- The host publisher owns status/attempts/published_at; modules never update.
CREATE TABLE IF NOT EXISTS module_outbox (
  id BIGINT AUTO_INCREMENT NOT NULL PRIMARY KEY,
  event_id VARCHAR(64) NOT NULL,
  module VARCHAR(64) NOT NULL,
  event_kind VARCHAR(64) NOT NULL,
  scope_kind VARCHAR(16) NOT NULL,
  scope_id VARCHAR(191) NOT NULL,
  actor_type VARCHAR(16) NULL,
  actor_id VARCHAR(255) NULL,   -- canonical actor ref max 253B (worker name ≤253); payload keeps full value
  payload_json JSON NOT NULL,
  status VARCHAR(16) NOT NULL DEFAULT 'pending',
  attempts INT NOT NULL DEFAULT 0,
  available_at DATETIME(6) NOT NULL,
  published_at DATETIME(6) NULL,
  last_error VARCHAR(1024) NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_module_outbox_event (event_id),
  KEY idx_module_outbox_pending (status, available_at),
  KEY idx_module_outbox_scope (scope_kind, scope_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
