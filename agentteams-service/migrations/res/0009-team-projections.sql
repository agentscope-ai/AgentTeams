-- R2-2: read-only projection of the controller Team object for the native
-- teams API. res.teams remains the identity authority; this table is a cache
-- written by the importer (R2-4) and never read by the controller.
CREATE TABLE IF NOT EXISTS team_projections (
  team_uid CHAR(26) NOT NULL PRIMARY KEY,
  team_json JSON NOT NULL,
  updated_at DATETIME(6) NOT NULL
);
