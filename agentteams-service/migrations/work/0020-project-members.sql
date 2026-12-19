-- work.project_members: project-scoped principals and roles.
CREATE TABLE IF NOT EXISTS project_members (
  project_uid  CHAR(26) NOT NULL,
  principal_uid CHAR(26) NOT NULL,
  role         VARCHAR(16) NOT NULL,
  version      BIGINT NOT NULL DEFAULT 1,
  created_at   DATETIME(6) NOT NULL,
  updated_at   DATETIME(6) NOT NULL,
  PRIMARY KEY (project_uid, principal_uid),
  KEY idx_project_members_principal (principal_uid, role)
)
