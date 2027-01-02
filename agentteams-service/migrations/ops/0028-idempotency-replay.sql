-- B13-8 (1.2.8): response capture is decoupled from request success. When
-- the first response exceeds the 1MiB capture limit the record keeps no body
-- (replayable = 0) and stores the resource reference plus the full-body hash
-- used for reference replay instead. Pre-0028 rows keep replayable = 1, which
-- matches their full-body records.
-- Numbered after the frozen 0001-0005 and the R1/R2 corrections (0024-0027).
ALTER TABLE idempotency_keys
  ADD COLUMN replayable TINYINT NOT NULL DEFAULT 1 AFTER response_body,
  ADD COLUMN resource_ref VARCHAR(191) NULL AFTER replayable,
  ADD COLUMN response_hash CHAR(64) NOT NULL DEFAULT '' AFTER resource_ref;
