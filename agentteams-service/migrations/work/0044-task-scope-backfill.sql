-- work.tasks A1 backfill (13/30 section 3): legacy rows that belong to a
-- project gain their dispatch team from the project owner team, so the
-- project ACL path and the team scope path agree for pre-A1 tasks.
-- Single statement (migrator contract: one ExecContext per file).
UPDATE tasks t JOIN projects p ON p.project_uid = t.project_uid
  SET t.team_id = p.owner_team_id
  WHERE t.team_id IS NULL AND p.owner_team_id IS NOT NULL;
