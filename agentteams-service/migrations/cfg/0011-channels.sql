-- cfg.channels: channel/room policies (Matrix rooms, notifications).
CREATE TABLE IF NOT EXISTS channels (
  channel_id   VARCHAR(64) NOT NULL PRIMARY KEY,
  kind         VARCHAR(32) NOT NULL,
  name         VARCHAR(191) NOT NULL,
  definition_json JSON NOT NULL,
  enabled      TINYINT(1) NOT NULL DEFAULT 1,
  version      BIGINT NOT NULL DEFAULT 1,
  updated_at   DATETIME(6) NOT NULL,
  UNIQUE KEY uk_channels_name (kind, name)
)
