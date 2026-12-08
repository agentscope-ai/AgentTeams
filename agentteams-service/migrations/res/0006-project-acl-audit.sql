-- R2 resources schema: ACL change audit (16 号 ACL §4.5).
CREATE TABLE IF NOT EXISTS project_acl_audit (
  id BIGINT NOT NULL AUTO_INCREMENT,
  project_uid CHAR(26) NOT NULL,
  actor_type ENUM('human','agent','system') NOT NULL,
  actor_uid CHAR(26) NOT NULL,
  on_behalf_of CHAR(26) NULL,
  action VARCHAR(32) NOT NULL,
  principal_type ENUM('human','team','agent') NOT NULL,
  principal_uid CHAR(26) NOT NULL,
  old_role VARCHAR(16) NULL,
  new_role VARCHAR(16) NULL,
  request_id VARCHAR(128) NULL,          -- matches ops.audit_events width
  ok TINYINT(1) NOT NULL DEFAULT 1,      -- ACL §4.5 prose: failures recorded too
  created_at DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  KEY idx_acl_audit_project (project_uid, created_at),
  KEY idx_acl_audit_principal (principal_type, principal_uid)
);
