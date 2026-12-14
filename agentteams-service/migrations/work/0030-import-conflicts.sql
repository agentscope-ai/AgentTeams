-- work.import_conflicts: V10 double-write conflict log, deduped by entity+field.
CREATE TABLE IF NOT EXISTS import_conflicts (
  id CHAR(26) NOT NULL PRIMARY KEY,
  batch_id CHAR(26) NOT NULL,
  entity_type VARCHAR(16) NOT NULL,
  entity_id VARCHAR(191) NOT NULL,
  field VARCHAR(64) NOT NULL,
  legacy_value TEXT NULL,
  live_value TEXT NULL,
  resolution VARCHAR(32) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_import_conflicts_entity (entity_type, entity_id, field),
  KEY idx_import_conflicts_batch (batch_id)
)
