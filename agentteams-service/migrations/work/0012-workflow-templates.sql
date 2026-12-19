-- work.workflow_templates: reusable workflow definition header.
CREATE TABLE IF NOT EXISTS workflow_templates (
  template_id   CHAR(26) NOT NULL PRIMARY KEY,
  template_key  VARCHAR(128) NOT NULL,
  name          VARCHAR(512) NOT NULL,
  scope         VARCHAR(16) NOT NULL,
  owner_team_uid CHAR(26) NULL,
  owner_project_uid CHAR(26) NULL,
  status        VARCHAR(16) NOT NULL DEFAULT 'draft',
  current_version INT NOT NULL DEFAULT 0,
  created_by_type VARCHAR(16) NOT NULL,
  created_by_principal_uid CHAR(26) NOT NULL,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  owner_team_key CHAR(26) GENERATED ALWAYS AS (IFNULL(owner_team_uid,'')) STORED,
  owner_project_key CHAR(26) GENERATED ALWAYS AS (IFNULL(owner_project_uid,'')) STORED,
  UNIQUE KEY uk_workflow_templates_key (scope, owner_team_key, owner_project_key, template_key)
)
