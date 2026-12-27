-- ops.model_template_catalog: current platform model-template library snapshot.
-- One row per catalog_id; the embedded seed replaces the snapshot atomically
-- when its catalogVersion/catalog SHA changes. Source/license metadata is
-- retained with the row (ATHP-MODEL ModelTemplate provenance).
CREATE TABLE IF NOT EXISTS model_template_catalog (
  catalog_id               VARCHAR(64) NOT NULL PRIMARY KEY,
  catalog_version          VARCHAR(64) NOT NULL,
  schema_version           INT NOT NULL,
  source_catalog_version   VARCHAR(64) NOT NULL,
  source_published_at      VARCHAR(64) NOT NULL,
  source_url               VARCHAR(1024) NULL,
  source_commit            VARCHAR(64) NULL,
  project_license          VARCHAR(64) NOT NULL,
  project_license_file     VARCHAR(255) NOT NULL,
  models_dev_license       VARCHAR(64) NOT NULL,
  models_dev_license_file  VARCHAR(255) NOT NULL,
  catalog_sha256           CHAR(64) NOT NULL,
  template_count           INT NOT NULL,
  source_json              JSON NOT NULL,
  provider_families_json   JSON NOT NULL,
  imported_at              DATETIME(6) NOT NULL,
  imported_by              VARCHAR(191) NOT NULL
);

-- ops.model_template: runtime-neutral ModelTemplate cards (ATHP-MODEL §2).
-- JSON fields keep the template-library schema verbatim; NULL means the source
-- did not declare the capability (unknown), never a synthetic default.
CREATE TABLE IF NOT EXISTS model_template (
  id                    VARCHAR(191) NOT NULL PRIMARY KEY,
  provider_family       VARCHAR(64) NOT NULL,
  model_family          VARCHAR(191) NOT NULL,
  name                  VARCHAR(255) NOT NULL,
  aliases_json          JSON NOT NULL,
  context_window        BIGINT NULL,
  max_tokens            BIGINT NULL,
  input_json            JSON NOT NULL,
  tool_calling          TINYINT(1) NULL,
  reasoning_json        JSON NULL,
  sampling_json         JSON NULL,
  cost_json             JSON NULL,
  compat_json           JSON NULL,
  stale                 TINYINT(1) NOT NULL DEFAULT 0,
  unknown_fields_json   JSON NOT NULL,
  provenance_json       JSON NOT NULL,
  source_json           JSON NOT NULL,
  catalog_version       VARCHAR(64) NOT NULL,
  created_at            DATETIME(6) NOT NULL,
  updated_at            DATETIME(6) NOT NULL,
  KEY idx_model_template_family (provider_family, model_family),
  KEY idx_model_template_catalog_version (catalog_version)
);

-- ops.model_catalog: platform model descriptors keyed by
-- (gateway provider, model). The stored row is the catalog entry's own
-- declaration; NULL capability columns are resolved from template_id on read
-- (explicit entry field > template field > unknown) with per-field provenance.
CREATE TABLE IF NOT EXISTS model_catalog (
  provider          VARCHAR(64) NOT NULL,
  model             VARCHAR(191) NOT NULL,
  wire              VARCHAR(64) NULL,
  context_window    BIGINT NULL,
  max_tokens        BIGINT NULL,
  input_json        JSON NULL,
  tool_calling      TINYINT(1) NULL,
  reasoning_json    JSON NULL,
  sampling_json     JSON NULL,
  cost_json         JSON NULL,
  compat_json       JSON NULL,
  template_id       VARCHAR(191) NULL,
  provenance_json   JSON NOT NULL,
  stale             TINYINT(1) NOT NULL DEFAULT 0,
  source_json       JSON NULL,
  created_at        DATETIME(6) NOT NULL,
  updated_at        DATETIME(6) NOT NULL,
  updated_by        VARCHAR(191) NOT NULL,
  PRIMARY KEY (provider, model),
  KEY idx_model_catalog_template (template_id)
);
