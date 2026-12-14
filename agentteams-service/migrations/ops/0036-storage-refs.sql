-- 0036: storage_refs - the single reference source for object-store GC: a
-- blob is deleted only at refcount 0 (no GC yet). MySQL primary keys cannot carry
-- a 1024-char prefix, so the row id is the primary key and the logical
-- (object_key, owner_type, owner_id) identity is a unique prefix index;
-- Get/Delete compare the full object_key.
CREATE TABLE IF NOT EXISTS storage_refs (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  object_key VARCHAR(1024) NOT NULL,
  sha256 CHAR(64) NOT NULL,
  size_bytes BIGINT NOT NULL,
  owner_type VARCHAR(16) NOT NULL,        -- memory|knowledge|export|backup
  owner_id VARCHAR(512) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_storage_refs_owner (object_key(191), owner_type, owner_id(191)),
  KEY idx_storage_refs_owner (owner_type, owner_id)
);
