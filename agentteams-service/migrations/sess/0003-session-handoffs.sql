-- Handoff boundaries and resume manifests (M2 writes; frozen baseline now).
CREATE TABLE IF NOT EXISTS session_handoffs (
  handoff_id         VARCHAR(128) NOT NULL,
  session_id         VARCHAR(191) COLLATE utf8mb4_bin NOT NULL,
  boundary_seq       BIGINT       NOT NULL,
  source_runtime     VARCHAR(32)  NOT NULL,
  source_instance_id VARCHAR(64)  NOT NULL,
  source_process_id  VARCHAR(64)  NOT NULL,
  source_generation  BIGINT       NOT NULL,
  target_runtime     VARCHAR(32)  NOT NULL,
  target_instance_id VARCHAR(64)  NULL,
  target_process_id  VARCHAR(64)  NULL,
  target_generation  BIGINT       NULL,
  state              VARCHAR(16)  NOT NULL,
  resume_manifest    JSON         NOT NULL,
  pc_handoff_ref     VARCHAR(512) NULL,
  created_at         DATETIME(6)  NOT NULL,
  committed_at       DATETIME(6)  NULL,
  delivered_at       DATETIME(6)  NULL,
  acknowledged_at    DATETIME(6)  NULL,
  PRIMARY KEY (handoff_id),
  UNIQUE KEY uk_handoff_session_seq (session_id, boundary_seq, target_runtime),
  KEY idx_handoff_session (session_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4
