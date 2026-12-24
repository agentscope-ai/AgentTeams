-- Widen the project owner/creator actor references to the 191-character
-- actor ref used by migration 0040. Human project owners may be addressed by
-- a Human CR name or Matrix id, not only a fixed-width ULID.

ALTER TABLE projects
  MODIFY COLUMN owner_id VARCHAR(191) NULL,
  MODIFY COLUMN created_by_id VARCHAR(191) NULL;
