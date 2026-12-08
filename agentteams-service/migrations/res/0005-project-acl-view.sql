-- R2 resources schema: unified read view (16 号 ACL §4.4). Read-only.
CREATE OR REPLACE VIEW project_acl AS
-- Keep the literal uncast: a CAST changes coercibility and MySQL 8 then
-- rejects the UNION as an illegal collation mix. Values are covered by
-- TestR2Schema (team/human must not be truncated).
SELECT project_uid, 'team' AS principal_type, team_uid AS principal_uid,
       CASE access_mode WHEN 'rw' THEN 'contributor' ELSE 'reader' END AS role,
       granted_by_type, granted_by_uid, granted_at
FROM project_teams
UNION ALL
SELECT project_uid, principal_type, principal_uid,
       role, granted_by_type, granted_by_uid, granted_at
FROM project_members;
