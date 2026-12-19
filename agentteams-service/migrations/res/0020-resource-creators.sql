-- L2 creation quota ownership. One live row per service-created Team/Worker;
-- the controller remains the CR projection and uses the created-by label.
CREATE TABLE IF NOT EXISTS resource_creators (
  kind VARCHAR(16) NOT NULL,
  resource_name VARCHAR(253) NOT NULL,
  created_by VARCHAR(64) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  PRIMARY KEY (kind, resource_name),
  KEY idx_resource_creators_by (created_by, kind)
);
