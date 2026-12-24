-- work.legacy_sources: source fingerprints for the legacy importer.
CREATE TABLE IF NOT EXISTS legacy_sources (
  id CHAR(26) NOT NULL PRIMARY KEY,
  scope VARCHAR(16) NOT NULL,
  path VARCHAR(512) NOT NULL,
  sha256 CHAR(64) NULL,
  mtime DATETIME(6) NULL,
  imported_at DATETIME(6) NOT NULL,
  UNIQUE KEY uk_legacy_sources_path (scope, path)
)
