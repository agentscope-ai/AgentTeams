-- R3 native ExternalAgent: the service owns the EA identity, join-code and
-- binding state that used to live only in the ExternalAgent CR. Matrix
-- registration and room operations stay in the controller; this table is the
-- persistence authority the controller reads and writes through its internal
-- API when AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service.
--
-- Typed columns hold everything the service queries or authorizes on
-- (name, team, role, owner_human, delegated_teams_json, binding token hash,
-- status, expiry); JSON holds only the variable parts (join codes, binding
-- timestamps/exchange claim, rooms, metadata such as matrixHandle). The role
-- vocabulary is worker|secretary, NOT NULL with no default: historical
-- implicit defaults (worker/assistant) are retired. A legacy CR role
-- "assistant" is accepted at the write boundary and normalized to
-- "secretary" (the CRD/public API keeps the assistant slot). consultant and
-- observer are reserved and rejected until a later phase.
-- join_codes_json stores SHA-256 hashes only:
-- the plaintext join code is returned once by the controller and never
-- persisted. binding_token_hash is the SHA-256 of the bt- bearer token and is
-- indexed for the external-agent authenticator lookup.
--
-- res.external_agents is not a res.workers row: an ExternalAgent is an
-- externally hosted, container-less identity and never gets Worker
-- provisioning/outbox events. Forward-only, MySQL 8 / seekdb compatible.
-- No cross-schema FK.
CREATE TABLE IF NOT EXISTS external_agents (
  agent_uid          CHAR(26) NOT NULL PRIMARY KEY,
  name               VARCHAR(64) NOT NULL,
  team_uid           CHAR(26) NULL,
  team_key           VARCHAR(64) NULL,
  runtime            VARCHAR(64) NOT NULL DEFAULT '',
  role               VARCHAR(16) NOT NULL,
  display_name       VARCHAR(255) NULL,
  status             VARCHAR(16) NOT NULL DEFAULT 'unbound',
  bound_until        DATETIME(6) NULL,
  matrix_user_id     VARCHAR(255) NULL,
  binding_token_hash CHAR(64) NULL,
  owner_human        VARCHAR(253) NULL,
  delegated_teams_json JSON NULL,
  join_codes_json    JSON NULL,
  binding_json       JSON NULL,
  rooms_json         JSON NULL,
  metadata_json      JSON NULL,
  version            BIGINT NOT NULL DEFAULT 1,
  created_at         DATETIME(6) NOT NULL,
  updated_at         DATETIME(6) NOT NULL,
  deleted_at         DATETIME(6) NULL,
  UNIQUE KEY uk_external_agents_name (name),
  UNIQUE KEY uk_external_agents_binding_token (binding_token_hash),
  KEY idx_external_agents_team (team_uid),
  KEY idx_external_agents_team_key (team_key),
  KEY idx_external_agents_status (status)
);
