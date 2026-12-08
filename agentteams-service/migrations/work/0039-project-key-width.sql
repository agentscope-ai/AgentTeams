-- Real legacy corpus has project ids up to 70 chars (design 28 §1.1/§7.1:
-- project_key <- project_id), which did not fit VARCHAR(64). Widen to 128
-- (forward-only; both seekdb and OceanBase accept MODIFY on VARCHAR).
ALTER TABLE projects MODIFY COLUMN project_key VARCHAR(128) NOT NULL;
