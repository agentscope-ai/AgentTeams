-- Object-store references with refcount GC (blob upload/GC lands later).
CREATE TABLE IF NOT EXISTS session_blobs (
  id         BIGINT AUTO_INCREMENT PRIMARY KEY,
  object_key VARCHAR(1024) NOT NULL,
  sha256     CHAR(64) NOT NULL,
  size_bytes BIGINT NOT NULL,
  refcount   INT NOT NULL DEFAULT 0,
  state      VARCHAR(16) NOT NULL DEFAULT 'ready',
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_session_blobs_key (object_key(191)),
  KEY idx_session_blobs_sha (sha256),
  KEY idx_session_blobs_state (state, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
