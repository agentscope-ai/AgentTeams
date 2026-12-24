-- R2 resources schema: team rooms, not bound to any project (T1 §8).
CREATE TABLE IF NOT EXISTS team_rooms (
  team_uid CHAR(26) NOT NULL,
  room_id VARCHAR(128) COLLATE utf8mb4_bin NOT NULL,
  role ENUM('team','leader_dm') NOT NULL,
  created_at DATETIME(6) NOT NULL,
  PRIMARY KEY (team_uid, room_id, role),
  KEY idx_team_rooms_room (room_id)
);
