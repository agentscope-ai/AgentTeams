-- work.attention_records.nmh_json (TeamHarness request_attention NMH envelope).
-- The optional machine-readable NMH envelope validated at raise time and
-- returned on the record as attention[].nmh (contracts/attention.json nmh).
-- Legacy rows written before this column keep NULL, so a record written
-- without nmh keeps its exact shape.
ALTER TABLE attention_records
  ADD COLUMN nmh_json JSON NULL
