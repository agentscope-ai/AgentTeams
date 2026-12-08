-- work.attention_records.resolve fields (dashboard attention resolve, 2026-11-18).
-- The structured human answer itself: option id / free text, comment and the
-- freeform evidence object. Legacy rows keep NULL (unresolved or IM-close rows
-- written before this migration).
ALTER TABLE attention_records
  ADD COLUMN resolution VARCHAR(500) NULL,
  ADD COLUMN comment VARCHAR(500) NULL,
  ADD COLUMN evidence_json JSON NULL
