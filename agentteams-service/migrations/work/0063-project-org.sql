-- work.project_org_*: per-human workbench project organization (groups,
-- assignments, archive, sort mode, custom/group order). The owner is the
-- canonical human principal from the signed claims; owner_type is 'human'.
-- Forward-only, MySQL 8 / seekdb compatible. No cross-schema FK.
CREATE TABLE IF NOT EXISTS project_org_state (
  owner_type        VARCHAR(16) NOT NULL,
  owner_id          VARCHAR(191) NOT NULL,
  version           BIGINT NOT NULL DEFAULT 0,
  sort_mode         VARCHAR(16) NOT NULL DEFAULT 'recent',
  custom_order_json JSON NULL,
  group_orders_json JSON NULL,
  created_at        DATETIME(6) NOT NULL,
  updated_at        DATETIME(6) NOT NULL,
  PRIMARY KEY (owner_type, owner_id)
);

CREATE TABLE IF NOT EXISTS project_org_groups (
  owner_type VARCHAR(16) NOT NULL,
  owner_id   VARCHAR(191) NOT NULL,
  group_id   VARCHAR(64) NOT NULL,
  name       VARCHAR(255) NOT NULL,
  pinned     TINYINT(1) NOT NULL DEFAULT 0,
  sort_order BIGINT NOT NULL DEFAULT 0,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (owner_type, owner_id, group_id),
  UNIQUE KEY uk_project_org_groups_owner_name (owner_type, owner_id, name),
  KEY idx_project_org_groups_owner_sort (owner_type, owner_id, sort_order)
);

CREATE TABLE IF NOT EXISTS project_org_items (
  owner_type     VARCHAR(16) NOT NULL,
  owner_id       VARCHAR(191) NOT NULL,
  project_uid    CHAR(26) NOT NULL,
  group_override TINYINT(1) NOT NULL DEFAULT 0,
  group_id       VARCHAR(64) NULL,
  archived       TINYINT(1) NOT NULL DEFAULT 0,
  created_at     DATETIME(6) NOT NULL,
  updated_at     DATETIME(6) NOT NULL,
  PRIMARY KEY (owner_type, owner_id, project_uid),
  KEY idx_project_org_items_group (owner_type, owner_id, group_id)
);
