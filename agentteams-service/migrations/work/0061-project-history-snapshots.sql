-- work.project_history_snapshots: project lifecycle history (C① new feature).
-- Service-plane write authority (U4-4): snapshots are written by the task module
-- on project lifecycle events. No OSS writes; the controller history endpoint
-- will proxy to this table via the service-plane read API.
-- Forward-only, MySQL 8 / seekdb 5.7 compatible. No cross-schema FK.
CREATE TABLE IF NOT EXISTS project_history_snapshots (
  snapshot_id    BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  project_uid    CHAR(26) NOT NULL,
  event_type     VARCHAR(32) NOT NULL,
  actor_type     VARCHAR(16) NOT NULL DEFAULT 'system',
  actor_id       VARCHAR(128) NOT NULL DEFAULT '',
  state_json     JSON NOT NULL,
  detail_json    JSON NULL,
  created_at     DATETIME(6) NOT NULL,
  KEY idx_project_history_project (project_uid, created_at DESC),
  KEY idx_project_history_event (event_type, created_at)
)
