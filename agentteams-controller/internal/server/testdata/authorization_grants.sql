-- Reference schema for the migration contract test only.
-- A scope denotes one deployment/tenant and namespace. IDs are case-sensitive.
CREATE TABLE authorization_grants (
    scope_id TEXT NOT NULL CHECK (scope_id <> ''),
    subject_kind TEXT NOT NULL CHECK (subject_kind <> ''),
    subject_id TEXT NOT NULL CHECK (subject_id <> ''),
    action TEXT NOT NULL CHECK (action <> ''),
    resource_kind TEXT NOT NULL CHECK (resource_kind <> ''),
    resource_id TEXT NOT NULL CHECK (resource_id <> ''),
    target_kind TEXT NOT NULL CHECK (target_kind <> ''),
    target_id TEXT NOT NULL CHECK (target_id <> ''),
    granted_by TEXT NOT NULL CHECK (granted_by <> ''),
    granted_at TEXT NOT NULL CHECK (granted_at <> ''),
    PRIMARY KEY (scope_id, subject_kind, subject_id, action,
                 resource_kind, resource_id, target_kind, target_id)
);
