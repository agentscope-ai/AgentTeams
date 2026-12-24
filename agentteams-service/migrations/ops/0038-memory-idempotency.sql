-- 0038: memory_idempotency - Idempotency-Key records for the W1 Memory API.
-- One row per (anchor, key): idem_key is the anchor-bound ScopedKey form
-- (anchor-string NUL key, memory.NewEntry.ScopedKey), so the same header
-- value under two anchors names two independent records. payload_hash is
-- memory.PayloadHash(anchor, content_type, text); a replay with the same
-- payload returns the first created entry, a different payload is an
-- idempotency conflict, never a second create.
-- Forward-only. MySQL 8 / seekdb compatible. No cross-schema FK (D52).
CREATE TABLE IF NOT EXISTS memory_idempotency (
  idem_key VARCHAR(512) NOT NULL,
  anchor_type VARCHAR(16) NOT NULL,
  anchor_id VARCHAR(191) NOT NULL,
  entry_id VARCHAR(191) NOT NULL,
  payload_hash CHAR(64) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  PRIMARY KEY (idem_key)
);
