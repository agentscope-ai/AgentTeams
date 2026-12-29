-- work.project_rooms becomes the authoritative project-room binding table.
-- 0022 created a minimal one-room-per-project shape (project_uid PRIMARY
-- KEY, room_id unique); the binding semantics lived in res.project_rooms
-- (res 0007 + 0016): room_id PRIMARY KEY, one binding per room, role,
-- is_primary with uk_project_primary, room_kind/bound_by, and non-destructive
-- invalidation. This migration expands the work table to that shape so the
-- binding can move off res (res.project_rooms is then read-only/frozen:
-- copied once by the res-to-work-project-rooms backfill, never written).
-- Forward-only, MySQL 8 / seekdb compatible. No cross-schema FK.
-- The runner splits this file and runs each statement in order; seekdb
-- rejects combined ADD COLUMN + primary-key swaps ("Multiple complex DDLs
-- about primary in single stmt", 1235 - see 0066), so each ALTER below
-- does one kind of change.
ALTER TABLE project_rooms
  ADD COLUMN team_uid CHAR(26) NULL,
  ADD COLUMN role VARCHAR(16) NOT NULL DEFAULT 'project',
  ADD COLUMN is_primary TINYINT(1) NOT NULL DEFAULT 0,
  ADD COLUMN room_kind VARCHAR(32) NOT NULL DEFAULT 'project_room',
  ADD COLUMN bound_by VARCHAR(16) NOT NULL DEFAULT 'api',
  ADD COLUMN invalidated_at DATETIME(6) NULL,
  ADD COLUMN invalid_reason VARCHAR(191) NULL;

ALTER TABLE project_rooms
  MODIFY COLUMN room_id VARCHAR(128) COLLATE utf8mb4_bin NOT NULL;

ALTER TABLE project_rooms
  DROP PRIMARY KEY,
  ADD PRIMARY KEY (room_id);

ALTER TABLE project_rooms
  DROP KEY uk_project_rooms_room;

ALTER TABLE project_rooms
  ADD COLUMN primary_project CHAR(26) GENERATED ALWAYS AS (IF(is_primary = 1, project_uid, NULL)) STORED;

ALTER TABLE project_rooms
  ADD UNIQUE KEY uk_project_primary (primary_project);

ALTER TABLE project_rooms
  ADD KEY idx_project_rooms_project (project_uid, role),
  ADD KEY idx_project_rooms_live (project_uid, is_primary, invalidated_at);
