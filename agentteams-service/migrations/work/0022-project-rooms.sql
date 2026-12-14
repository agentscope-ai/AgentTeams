-- work.project_rooms: one Matrix room per project.
CREATE TABLE IF NOT EXISTS project_rooms (
  project_uid  CHAR(26) NOT NULL PRIMARY KEY,
  room_id      VARCHAR(128) NOT NULL,
  created_at   DATETIME(6) NOT NULL,
  UNIQUE KEY uk_project_rooms_room (room_id)
)
