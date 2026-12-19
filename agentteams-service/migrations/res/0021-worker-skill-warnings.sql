-- Worker read parity: skill warnings reported by the runtime are part of
-- observed state, not desired spec. A separate nullable JSON column keeps
-- the spec hash/generation untouched.
ALTER TABLE workers ADD COLUMN skill_warnings_json JSON NULL;
