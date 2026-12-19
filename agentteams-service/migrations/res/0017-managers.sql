-- R2-1: Manager CR projection. The raw CR is kept as JSON so a later Manager
-- read API can render the controller response without a column per field;
-- name is the public key and manager_uid is the immutable platform id.
CREATE TABLE IF NOT EXISTS managers (
  manager_uid CHAR(26) NOT NULL PRIMARY KEY,
  name VARCHAR(253) NOT NULL,
  manager_json JSON NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  deleted_at DATETIME(6) NULL,
  UNIQUE KEY uk_managers_name (name)
);
