-- work.projects.acl_version: monotonic version of the project ACL control plane.
ALTER TABLE projects ADD COLUMN acl_version BIGINT NOT NULL DEFAULT 1
