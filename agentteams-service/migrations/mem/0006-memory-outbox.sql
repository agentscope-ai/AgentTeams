-- 0006: memory_outbox - the memory domain event log, written in the same
-- transaction as the business write (meta.Store.Tx). Readers cursor on seq;
-- published_at IS NULL means pending. Domain-unique table per module
-- convention (task_outbox / module_outbox live in their own schemas).
CREATE TABLE IF NOT EXISTS memory_outbox (
  seq BIGINT AUTO_INCREMENT PRIMARY KEY,
  aggregate_type VARCHAR(32) NOT NULL,    -- entry|anchor|promotion|export
  aggregate_id VARCHAR(512) NOT NULL,
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  event_type VARCHAR(64) NOT NULL,        -- memory.entry.created|updated|deleted|promoted
  payload JSON NOT NULL,
  created_at DATETIME(6) NOT NULL,
  published_at DATETIME(6),
  attempts INT NOT NULL DEFAULT 0,
  last_error TEXT,
  KEY idx_memory_outbox_pending (published_at, seq)
);
