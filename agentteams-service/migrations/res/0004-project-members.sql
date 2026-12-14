-- R2 resources schema: direct human ACL (16 号 ACL §4.3).
-- reviewer is a role, not a separate table. One owner per project.
CREATE TABLE IF NOT EXISTS project_members (
  project_uid CHAR(26) NOT NULL,
  principal_type ENUM('human','agent') NOT NULL DEFAULT 'human',
  principal_uid CHAR(26) NOT NULL,
  role ENUM('owner','admin','reviewer','contributor','reader') NOT NULL,
  granted_by_type ENUM('human','agent','system') NOT NULL,
  granted_by_uid CHAR(26) NOT NULL,
  granted_at DATETIME(6) NOT NULL,
  owner_flag CHAR(26)
    GENERATED ALWAYS AS (IF(role='owner', project_uid, NULL)) STORED,
  PRIMARY KEY (project_uid, principal_type, principal_uid),
  UNIQUE KEY uk_project_owner (owner_flag),
  KEY idx_member_principal (principal_type, principal_uid, role)
);
