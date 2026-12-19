-- work.import_rows: row-level provenance for rollback (unique per entity).
CREATE TABLE IF NOT EXISTS import_rows (
  id CHAR(26) NOT NULL PRIMARY KEY,
  batch_id CHAR(26) NOT NULL,
  entity_type VARCHAR(16) NOT NULL,
  entity_id VARCHAR(191) NOT NULL,
  content_hash CHAR(64) NULL,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_import_rows_entity (entity_type, entity_id),
  KEY idx_import_rows_batch (batch_id)
)
