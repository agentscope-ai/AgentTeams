-- Scope work.project_aliases by the target project's owner scope.
-- A legacy alias key is unique only within (owner_scope, owner_team_key),
-- matching work.projects' key namespace: a global and a team copy of the same
-- old key must coexist and resolve only inside their own scope instead of
-- colliding on the old global alias_key primary key.
-- Forward-only, MySQL 8 / seekdb compatible. No cross-schema FK.
ALTER TABLE project_aliases
  ADD COLUMN owner_scope VARCHAR(16) NOT NULL DEFAULT 'global',
  ADD COLUMN owner_team_key CHAR(26) NOT NULL DEFAULT '',
  DROP PRIMARY KEY,
  ADD PRIMARY KEY (owner_scope, owner_team_key, alias_key),
  ADD KEY idx_project_aliases_alias (alias_key);

-- Existing aliases inherit their target project's namespace (rows written
-- before this migration were keyed by the project uid).
UPDATE project_aliases a JOIN projects p ON p.project_uid = a.project_uid
  SET a.owner_scope = p.owner_scope, a.owner_team_key = p.owner_team_key;
