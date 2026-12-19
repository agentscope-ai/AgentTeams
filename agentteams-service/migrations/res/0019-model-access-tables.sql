-- R2-1/D46: ModelAccessTable service ownership. The raw CR JSON is stored
-- with a stable table_uid and name; the controller CR remains an optional
-- projection maintained by the provision outbox.
CREATE TABLE IF NOT EXISTS model_access_tables (
  table_uid CHAR(26) NOT NULL PRIMARY KEY,
  name VARCHAR(253) NOT NULL,
  table_json JSON NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  deleted_at DATETIME(6) NULL,
  UNIQUE KEY uk_model_access_tables_name (name)
);
