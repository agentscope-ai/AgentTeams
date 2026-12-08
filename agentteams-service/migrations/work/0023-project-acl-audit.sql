-- work.project_acl_audit: append-only ACL change audit.
CREATE TABLE IF NOT EXISTS project_acl_audit (
  id           BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
  project_uid  CHAR(26) NOT NULL,
  actor_type   VARCHAR(16) NOT NULL,
  actor_id     VARCHAR(128) NOT NULL,
  action       VARCHAR(64) NOT NULL,
  target_type  VARCHAR(32) NULL,
  target_id    VARCHAR(191) NULL,
  before_json  JSON NULL,
  after_json   JSON NULL,
  request_id   VARCHAR(64) NULL,
  created_at   DATETIME(6) NOT NULL,
  KEY idx_project_acl_audit_project (project_uid, id),
  KEY idx_project_acl_audit_actor (actor_type, actor_id, id)
)
