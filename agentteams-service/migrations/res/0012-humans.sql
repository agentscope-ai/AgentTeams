-- R2-4d: Human CR projection. The raw CR is kept as JSON (like teams)
-- so a later Human API can render the controller response without a column
-- per field; username is the public key and human_uid the immutable id used
-- by project_members and future ACL checks.
CREATE TABLE IF NOT EXISTS humans (
  human_uid CHAR(26) NOT NULL PRIMARY KEY,
  username VARCHAR(253) NOT NULL,
  human_json JSON NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_humans_username (username)
);
