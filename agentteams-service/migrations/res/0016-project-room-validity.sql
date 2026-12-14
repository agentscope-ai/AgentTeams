-- res.project_rooms binding metadata + non-destructive legacy invalidation.
-- A binding row is never deleted: legacy/invalid bindings stay for audit and
-- are excluded from the project-rooms read face via invalidated_at. is_primary
-- is cleared when a primary binding is invalidated so the project can receive a
-- valid primary room without breaking uk_project_primary.
ALTER TABLE project_rooms
  ADD COLUMN room_kind VARCHAR(32) NOT NULL DEFAULT 'project_room',
  ADD COLUMN bound_by ENUM('api','legacy','migration') NOT NULL DEFAULT 'api',
  ADD COLUMN invalidated_at DATETIME(6) NULL,
  ADD COLUMN invalid_reason VARCHAR(191) NULL,
  ADD KEY idx_project_rooms_live (project_uid, is_primary, invalidated_at);
