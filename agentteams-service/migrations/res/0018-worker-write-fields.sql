-- R2-5 B: Worker fields needed by native update: approval behavior,
-- autonomous-check override, and idle timeout. Added as nullable columns so
-- existing rows inherit the controller defaults.
ALTER TABLE workers
  ADD COLUMN approval_mode VARCHAR(16) NULL,
  ADD COLUMN llm_heartbeat_enabled TINYINT(1) NULL,
  ADD COLUMN idle_timeout VARCHAR(64) NULL;
