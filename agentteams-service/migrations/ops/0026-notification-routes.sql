-- ops.notification_routes: event-kind -> channel routes (project/team/global scope).
CREATE TABLE IF NOT EXISTS notification_routes (
  route_id CHAR(26) NOT NULL PRIMARY KEY,
  scope_type VARCHAR(16) NOT NULL,
  scope_id VARCHAR(64) NOT NULL DEFAULT '',
  event_kinds_json JSON NULL,
  channel VARCHAR(16) NOT NULL,
  target VARCHAR(512) NULL,
  enabled TINYINT(1) NOT NULL DEFAULT 1,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  KEY idx_notification_routes_scope (scope_type, scope_id, enabled)
)
