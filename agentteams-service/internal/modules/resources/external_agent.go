package resources

// R3 native ExternalAgent storage (res.external_agents).
//
// An ExternalAgent (EA) is an externally hosted, container-less identity that
// joins a team through a one-time join code. Historically the controller
// stored it only in an ExternalAgent CR; the service now owns the row and the
// controller reads/writes it through /internal/v1/external-agents when
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service.
//
// The persisted record is CR-shaped: typed columns carry every field the
// service queries or authorizes on (name, team, role, binding token hash,
// status, expiry) while JSON columns carry the variable parts (join codes,
// binding timestamps/exchange claim, rooms, matrixHandle/delegatedTeams).
// Join codes are stored as SHA-256 hashes only; the plaintext code is
// returned once by the controller and never persisted.
//
// Matrix registration and room operations intentionally stay in the
// controller: this table is the persistence authority, not a Matrix client.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// ExternalAgentRoleWorker is a team-owned external worker.
	ExternalAgentRoleWorker = "worker"
	// ExternalAgentRoleSecretary is the owner's secretary slot. The CRD and
	// public API call this slot "assistant"; the persisted canonical value is
	// "secretary" (2026-12-17 role model).
	ExternalAgentRoleSecretary = "secretary"
	// ExternalAgentRoleAssistant is the legacy CR/public-API alias for the
	// secretary slot. It is accepted at the write boundary and normalized to
	// ExternalAgentRoleSecretary; it is never stored.
	ExternalAgentRoleAssistant = "assistant"

	// ExternalAgentStatusUnbound / Bound / Revoked mirror the CR status.
	ExternalAgentStatusUnbound = "unbound"
	ExternalAgentStatusBound   = "bound"
	ExternalAgentStatusRevoked = "revoked"

	externalAgentTypeExternal = "external"
)

// Sentinel errors for the external-agent store/handler layer. They are
// distinct from the worker errors so a caller can tell the two resources
// apart; the HTTP layer maps them to 404/409.
var (
	ErrExternalAgentNotFound      = errors.New("resources: external agent not found")
	ErrExternalAgentConflict      = errors.New("resources: external agent version conflict")
	ErrExternalAgentAlreadyExists = errors.New("resources: external agent already exists")
	ErrExternalAgentTeamNotFound  = errors.New("resources: external agent team not found")
	// ErrExternalAgentInvalid marks a client-side validation failure (role
	// vocabulary, role-specific ownership); the HTTP layer maps it to 400.
	ErrExternalAgentInvalid = errors.New("resources: invalid external agent")
)

// normalizeExternalAgentRole maps the accepted role vocabulary onto the two
// persisted roles. Role is explicit: an empty value is an error (the
// historical implicit default is retired), and consultant/observer are
// reserved and rejected until a later phase. The legacy CR/API value
// "assistant" is accepted as an alias for "secretary".
func normalizeExternalAgentRole(role string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case ExternalAgentRoleWorker:
		return ExternalAgentRoleWorker, nil
	case ExternalAgentRoleSecretary, ExternalAgentRoleAssistant:
		return ExternalAgentRoleSecretary, nil
	case "consultant", "observer":
		return "", fmt.Errorf("role %q is reserved and not supported yet (use worker or secretary)", strings.TrimSpace(role))
	case "":
		return "", errors.New("role is required (worker or secretary)")
	default:
		return "", fmt.Errorf("role must be worker or secretary (got %q)", strings.TrimSpace(role))
	}
}

// validateExternalAgentOwnership enforces the role-specific ownership chain
// at the write boundary: a worker follows a team (team required), a secretary
// follows a Human (ownerHuman required). Owner L1/L2 eligibility, the team
// human anchor and the worker roster are enforced fail-closed at scope/bt-
// auth time, where the referenced rows are available.
func validateExternalAgentOwnership(role, teamKey, ownerHuman string) error {
	switch role {
	case ExternalAgentRoleWorker:
		if strings.TrimSpace(teamKey) == "" {
			return errors.New("external worker requires a team")
		}
	case ExternalAgentRoleSecretary:
		if strings.TrimSpace(ownerHuman) == "" {
			return errors.New("external secretary requires an ownerHuman")
		}
	default:
		return fmt.Errorf("unsupported external agent role %q", role)
	}
	return nil
}

// ExternalAgentJoinCode mirrors v1beta1.JoinCode. Only CodeHash (SHA-256) is
// ever persisted; the plaintext code is not part of this structure.
type ExternalAgentJoinCode struct {
	CodeID     string `json:"codeId"`
	CodeHash   string `json:"codeHash"`
	State      string `json:"state"`
	TTLHours   int    `json:"ttlHours"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"`
	ConsumedAt string `json:"consumedAt,omitempty"`
	RevokedAt  string `json:"revokedAt,omitempty"`
	ConsumedBy string `json:"consumedBy,omitempty"`
}

// ExternalAgentBinding is the variable binding state stored in binding_json.
// The token hash itself is the typed binding_token_hash column.
type ExternalAgentBinding struct {
	BoundAt           string `json:"boundAt,omitempty"`
	LastSeenAt        string `json:"lastSeenAt,omitempty"`
	BindingExpiresAt  string `json:"bindingExpiresAt,omitempty"`
	ExchangeCodeID    string `json:"exchangeCodeId,omitempty"`
	ExchangeStartedAt string `json:"exchangeStartedAt,omitempty"`
}

// ExternalAgentMetadata is the variable spec state stored in metadata_json.
// DelegatedTeams is a first-class scope column (delegated_teams_json), not
// metadata.
type ExternalAgentMetadata struct {
	Type         string `json:"type,omitempty"`
	MatrixHandle string `json:"matrixHandle,omitempty"`
}

// ExternalAgentRecord is one res.external_agents row.
type ExternalAgentRecord struct {
	AgentUID         string
	Name             string
	TeamUID          string
	TeamKey          string
	Runtime          string
	Role             string
	DisplayName      string
	Status           string
	BoundUntil       *time.Time
	MatrixUserID     string
	BindingTokenHash string
	OwnerHuman       string
	DelegatedTeams   []string
	JoinCodes        []ExternalAgentJoinCode
	Binding          ExternalAgentBinding
	Metadata         ExternalAgentMetadata
	Rooms            []string
	Version          int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
	DeletedAt        *time.Time
}

// externalAgentDocument is the CR-shaped wire/storage document. It matches
// agentteams.io/v1beta1.ExternalAgent so the controller can marshal its own
// typed object into the internal API and unmarshal the response back.
type externalAgentDocument struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Metadata   struct {
		Name              string `json:"name"`
		Namespace         string `json:"namespace,omitempty"`
		UID               string `json:"uid,omitempty"`
		ResourceVersion   string `json:"resourceVersion,omitempty"`
		Generation        int64  `json:"generation,omitempty"`
		CreationTimestamp string `json:"creationTimestamp,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Name           string                  `json:"name"`
		Type           string                  `json:"type,omitempty"`
		Runtime        string                  `json:"runtime,omitempty"`
		Team           string                  `json:"team,omitempty"`
		Role           string                  `json:"role,omitempty"`
		DelegatedTeams []string                `json:"delegatedTeams,omitempty"`
		OwnerHuman     string                  `json:"ownerHuman,omitempty"`
		MatrixHandle   string                  `json:"matrixHandle,omitempty"`
		DisplayName    string                  `json:"displayName,omitempty"`
		JoinCodes      []ExternalAgentJoinCode `json:"joinCodes,omitempty"`
	} `json:"spec"`
	Status struct {
		Status            string   `json:"status,omitempty"`
		MatrixUserID      string   `json:"matrixUserId,omitempty"`
		BindingTokenHash  string   `json:"bindingTokenHash,omitempty"`
		BoundAt           string   `json:"boundAt,omitempty"`
		LastSeenAt        string   `json:"lastSeenAt,omitempty"`
		BindingExpiresAt  string   `json:"bindingExpiresAt,omitempty"`
		RoomIDs           []string `json:"roomIds,omitempty"`
		ExchangeCodeID    string   `json:"exchangeCodeId,omitempty"`
		ExchangeStartedAt string   `json:"exchangeStartedAt,omitempty"`
	} `json:"status"`
}

// externalAgentColumns is the SELECT/INSERT column order. NULL-able columns
// are COALESCEd on read so a row round-trips into the zero-value record.
const externalAgentColumns = "agent_uid, name, COALESCE(team_uid, ''), COALESCE(team_key, ''), runtime, role, " +
	"COALESCE(display_name, ''), status, bound_until, COALESCE(matrix_user_id, ''), " +
	"COALESCE(binding_token_hash, ''), COALESCE(owner_human, ''), delegated_teams_json, join_codes_json, binding_json, " +
	"rooms_json, metadata_json, version, created_at, updated_at, deleted_at"

const selectExternalAgentSQL = "SELECT " + externalAgentColumns + " FROM external_agents WHERE name = ? AND deleted_at IS NULL"

// externalAgentDocument builds the CR-shaped projection of a row.
func (r *ExternalAgentRecord) Document() ([]byte, error) {
	if r == nil {
		return nil, errors.New("resources: nil external agent")
	}
	var doc externalAgentDocument
	doc.APIVersion = "agentteams.io/v1beta1"
	doc.Kind = "ExternalAgent"
	doc.Metadata.Name = r.Name
	doc.Metadata.UID = r.AgentUID
	doc.Metadata.ResourceVersion = strconv.FormatInt(r.Version, 10)
	doc.Metadata.Generation = r.Version
	if !r.CreatedAt.IsZero() {
		doc.Metadata.CreationTimestamp = r.CreatedAt.UTC().Format(time.RFC3339)
	}
	doc.Spec.Name = r.Name
	doc.Spec.Type = r.Metadata.Type
	if doc.Spec.Type == "" {
		doc.Spec.Type = externalAgentTypeExternal
	}
	doc.Spec.Runtime = r.Runtime
	doc.Spec.Team = r.TeamKey
	doc.Spec.Role = r.Role
	doc.Spec.DelegatedTeams = r.DelegatedTeams
	doc.Spec.OwnerHuman = r.OwnerHuman
	doc.Spec.MatrixHandle = r.Metadata.MatrixHandle
	doc.Spec.DisplayName = r.DisplayName
	doc.Spec.JoinCodes = r.JoinCodes
	doc.Status.Status = r.Status
	doc.Status.MatrixUserID = r.MatrixUserID
	doc.Status.BindingTokenHash = r.BindingTokenHash
	doc.Status.BoundAt = r.Binding.BoundAt
	doc.Status.LastSeenAt = r.Binding.LastSeenAt
	doc.Status.BindingExpiresAt = r.Binding.BindingExpiresAt
	doc.Status.RoomIDs = r.Rooms
	doc.Status.ExchangeCodeID = r.Binding.ExchangeCodeID
	doc.Status.ExchangeStartedAt = r.Binding.ExchangeStartedAt
	return json.Marshal(doc)
}

// RecordFromDocument parses a CR-shaped ExternalAgent document into a row
// record. The caller supplies the expected name (path) when it must match;
// empty expectedName accepts metadata.name/spec.name.
func RecordFromDocument(raw []byte, expectedName string) (*ExternalAgentRecord, error) {
	if len(raw) == 0 {
		return nil, errors.New("resources: empty external agent document")
	}
	var doc externalAgentDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("resources: decode external agent document: %w", err)
	}
	name := strings.TrimSpace(doc.Metadata.Name)
	if name == "" {
		name = strings.TrimSpace(doc.Spec.Name)
	}
	if name == "" {
		return nil, errors.New("resources: external agent name is required")
	}
	if expectedName != "" && name != expectedName {
		return nil, fmt.Errorf("resources: external agent name %q does not match path %q", name, expectedName)
	}
	role, err := normalizeExternalAgentRole(doc.Spec.Role)
	if err != nil {
		return nil, fmt.Errorf("resources: external agent %q: %w", name, err)
	}
	status := strings.TrimSpace(doc.Status.Status)
	if status == "" {
		status = ExternalAgentStatusUnbound
	}
	rec := &ExternalAgentRecord{
		Name:             name,
		TeamKey:          strings.TrimSpace(doc.Spec.Team),
		Runtime:          strings.TrimSpace(doc.Spec.Runtime),
		Role:             role,
		DisplayName:      strings.TrimSpace(doc.Spec.DisplayName),
		Status:           status,
		MatrixUserID:     strings.TrimSpace(doc.Status.MatrixUserID),
		BindingTokenHash: strings.TrimSpace(doc.Status.BindingTokenHash),
		OwnerHuman:       strings.TrimSpace(doc.Spec.OwnerHuman),
		DelegatedTeams:   doc.Spec.DelegatedTeams,
		JoinCodes:        doc.Spec.JoinCodes,
		Rooms:            doc.Status.RoomIDs,
		Metadata: ExternalAgentMetadata{
			Type:         strings.TrimSpace(doc.Spec.Type),
			MatrixHandle: strings.TrimSpace(doc.Spec.MatrixHandle),
		},
		Binding: ExternalAgentBinding{
			BoundAt:           strings.TrimSpace(doc.Status.BoundAt),
			LastSeenAt:        strings.TrimSpace(doc.Status.LastSeenAt),
			BindingExpiresAt:  strings.TrimSpace(doc.Status.BindingExpiresAt),
			ExchangeCodeID:    strings.TrimSpace(doc.Status.ExchangeCodeID),
			ExchangeStartedAt: strings.TrimSpace(doc.Status.ExchangeStartedAt),
		},
	}
	if rec.JoinCodes == nil {
		rec.JoinCodes = []ExternalAgentJoinCode{}
	}
	if rec.Rooms == nil {
		rec.Rooms = []string{}
	}
	if rec.DelegatedTeams == nil {
		rec.DelegatedTeams = []string{}
	}
	if rec.Metadata.Type == "" {
		rec.Metadata.Type = externalAgentTypeExternal
	}
	if rec.Binding.BindingExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, rec.Binding.BindingExpiresAt); err == nil {
			utc := t.UTC()
			rec.BoundUntil = &utc
		}
	}
	if v := strings.TrimSpace(doc.Metadata.ResourceVersion); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			rec.Version = n
		}
	}
	if ts := strings.TrimSpace(doc.Metadata.CreationTimestamp); ts != "" {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			rec.CreatedAt = t.UTC()
		}
	}
	return rec, nil
}

func marshalExternalAgentJSON(value any, fallback string) ([]byte, error) {
	if value == nil {
		return []byte(fallback), nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return []byte(fallback), nil
	}
	return raw, nil
}

func nullableExternalAgentString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// scanExternalAgent scans one row in externalAgentColumns order.
func scanExternalAgent(scanner interface{ Scan(...any) error }) (*ExternalAgentRecord, error) {
	rec := &ExternalAgentRecord{}
	var (
		boundUntil sql.NullTime
		deletedAt  sql.NullTime
		delegated  []byte
		joinCodes  []byte
		binding    []byte
		rooms      []byte
		metadata   []byte
	)
	if err := scanner.Scan(
		&rec.AgentUID, &rec.Name, &rec.TeamUID, &rec.TeamKey, &rec.Runtime, &rec.Role,
		&rec.DisplayName, &rec.Status, &boundUntil, &rec.MatrixUserID,
		&rec.BindingTokenHash, &rec.OwnerHuman, &delegated, &joinCodes, &binding,
		&rooms, &metadata, &rec.Version, &rec.CreatedAt, &rec.UpdatedAt, &deletedAt,
	); err != nil {
		return nil, err
	}
	if boundUntil.Valid {
		t := boundUntil.Time.UTC()
		rec.BoundUntil = &t
	}
	if deletedAt.Valid {
		t := deletedAt.Time.UTC()
		rec.DeletedAt = &t
	}
	if len(delegated) > 0 {
		if err := json.Unmarshal(delegated, &rec.DelegatedTeams); err != nil {
			return nil, fmt.Errorf("external agent %q delegated_teams_json: %w", rec.Name, err)
		}
	}
	if len(joinCodes) > 0 {
		if err := json.Unmarshal(joinCodes, &rec.JoinCodes); err != nil {
			return nil, fmt.Errorf("external agent %q join_codes_json: %w", rec.Name, err)
		}
	}
	if len(binding) > 0 {
		if err := json.Unmarshal(binding, &rec.Binding); err != nil {
			return nil, fmt.Errorf("external agent %q binding_json: %w", rec.Name, err)
		}
	}
	if len(rooms) > 0 {
		if err := json.Unmarshal(rooms, &rec.Rooms); err != nil {
			return nil, fmt.Errorf("external agent %q rooms_json: %w", rec.Name, err)
		}
	}
	if len(metadata) > 0 {
		if err := json.Unmarshal(metadata, &rec.Metadata); err != nil {
			return nil, fmt.Errorf("external agent %q metadata_json: %w", rec.Name, err)
		}
	}
	if rec.JoinCodes == nil {
		rec.JoinCodes = []ExternalAgentJoinCode{}
	}
	if rec.Rooms == nil {
		rec.Rooms = []string{}
	}
	if rec.DelegatedTeams == nil {
		rec.DelegatedTeams = []string{}
	}
	return rec, nil
}

func (s *SQLStore) resolveExternalAgentTeamUID(ctx context.Context, teamKey string) string {
	teamKey = strings.TrimSpace(teamKey)
	if teamKey == "" {
		return ""
	}
	var uid string
	err := s.DB.QueryRowContext(ctx,
		"SELECT t.team_uid FROM teams t LEFT JOIN team_deletions d ON d.team_uid = t.team_uid WHERE t.team_slug = ? AND d.team_uid IS NULL", teamKey).Scan(&uid)
	if err != nil {
		return ""
	}
	return uid
}

// ListExternalAgents returns every live ExternalAgent ordered by name.
func (s *SQLStore) ListExternalAgents(ctx context.Context) ([]*ExternalAgentRecord, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT "+externalAgentColumns+" FROM external_agents WHERE deleted_at IS NULL ORDER BY name ASC")
	if err != nil {
		return nil, fmt.Errorf("resources: list external agents: %w", err)
	}
	defer rows.Close()
	var out []*ExternalAgentRecord
	for rows.Next() {
		rec, err := scanExternalAgent(rows)
		if err != nil {
			return nil, fmt.Errorf("resources: list external agents: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list external agents: %w", err)
	}
	return out, nil
}

// GetExternalAgent returns one live ExternalAgent by name.
func (s *SQLStore) GetExternalAgent(ctx context.Context, name string) (*ExternalAgentRecord, error) {
	rec, err := scanExternalAgent(s.DB.QueryRowContext(ctx, selectExternalAgentSQL, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExternalAgentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get external agent %q: %w", name, err)
	}
	return rec, nil
}

// FindExternalAgentByBindingToken resolves a bt- binding token hash to its
// live agent. Status/expiry checks stay in the controller authenticator; a
// revoked token hash must not resolve. Return ErrExternalAgentNotFound when
// no row matches.
func (s *SQLStore) FindExternalAgentByBindingToken(ctx context.Context, hash string) (*ExternalAgentRecord, error) {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return nil, ErrExternalAgentNotFound
	}
	rec, err := scanExternalAgent(s.DB.QueryRowContext(ctx,
		"SELECT "+externalAgentColumns+" FROM external_agents WHERE binding_token_hash = ? AND deleted_at IS NULL", hash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrExternalAgentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resources: find external agent by binding token: %w", err)
	}
	return rec, nil
}

// CreateExternalAgent inserts a new ExternalAgent row. The agent_uid, version
// and timestamps are service-owned; a duplicate name is
// ErrExternalAgentAlreadyExists.
func (s *SQLStore) CreateExternalAgent(ctx context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error) {
	if rec == nil {
		return nil, errors.New("resources: create external agent: nil record")
	}
	name := strings.TrimSpace(rec.Name)
	if name == "" {
		return nil, errors.New("resources: create external agent: name is required")
	}
	now := s.now()
	uid, err := NewTeamUID()
	if err != nil {
		return nil, err
	}
	rec.Name = name
	rec.AgentUID = uid
	rec.Version = 1
	rec.CreatedAt = now
	rec.UpdatedAt = now
	role, rerr := normalizeExternalAgentRole(rec.Role)
	if rerr != nil {
		return nil, fmt.Errorf("%w: create external agent %q: %v", ErrExternalAgentInvalid, name, rerr)
	}
	rec.Role = role
	if cerr := validateExternalAgentOwnership(rec.Role, rec.TeamKey, rec.OwnerHuman); cerr != nil {
		return nil, fmt.Errorf("%w: create external agent %q: %v", ErrExternalAgentInvalid, name, cerr)
	}
	if rec.Status == "" {
		rec.Status = ExternalAgentStatusUnbound
	}
	rec.TeamKey = strings.TrimSpace(rec.TeamKey)
	if rec.TeamUID == "" && rec.TeamKey != "" {
		rec.TeamUID = s.resolveExternalAgentTeamUID(ctx, rec.TeamKey)
	}
	if rec.TeamUID == "" {
		rec.TeamUID = ""
	}
	if rec.Metadata.Type == "" {
		rec.Metadata.Type = externalAgentTypeExternal
	}
	delegatedJSON, err := marshalExternalAgentJSON(rec.DelegatedTeams, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal delegated teams: %w", err)
	}
	joinCodesJSON, err := marshalExternalAgentJSON(rec.JoinCodes, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal join codes: %w", err)
	}
	bindingJSON, err := marshalExternalAgentJSON(rec.Binding, "{}")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal binding: %w", err)
	}
	roomsJSON, err := marshalExternalAgentJSON(rec.Rooms, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal rooms: %w", err)
	}
	metadataJSON, err := marshalExternalAgentJSON(rec.Metadata, "{}")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal metadata: %w", err)
	}
	_, err = s.DB.ExecContext(ctx,
		"INSERT INTO external_agents (agent_uid, name, team_uid, team_key, runtime, role, display_name, status, "+
			"bound_until, matrix_user_id, binding_token_hash, owner_human, delegated_teams_json, join_codes_json, binding_json, rooms_json, "+
			"metadata_json, version, created_at, updated_at, deleted_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)",
		rec.AgentUID, rec.Name, nullableExternalAgentString(rec.TeamUID), nullableExternalAgentString(rec.TeamKey),
		rec.Runtime, rec.Role, nullableExternalAgentString(rec.DisplayName), rec.Status,
		rec.BoundUntil, nullableExternalAgentString(rec.MatrixUserID), nullableExternalAgentString(rec.BindingTokenHash),
		nullableExternalAgentString(rec.OwnerHuman), delegatedJSON, joinCodesJSON, bindingJSON, roomsJSON, metadataJSON,
		rec.Version, rec.CreatedAt, rec.UpdatedAt)
	if err != nil {
		if isDuplicateKey(err) {
			return nil, ErrExternalAgentAlreadyExists
		}
		return nil, fmt.Errorf("resources: create external agent %q: %w", rec.Name, err)
	}
	return s.GetExternalAgent(ctx, rec.Name)
}

// UpdateExternalAgent optimistic-locks on rec.Version (the CR
// metadata.resourceVersion) and bumps it. It never changes agent_uid or
// created_at. A stale version is ErrExternalAgentConflict; a missing row is
// ErrExternalAgentNotFound.
func (s *SQLStore) UpdateExternalAgent(ctx context.Context, rec *ExternalAgentRecord) (*ExternalAgentRecord, error) {
	if rec == nil {
		return nil, errors.New("resources: update external agent: nil record")
	}
	name := strings.TrimSpace(rec.Name)
	if name == "" {
		return nil, errors.New("resources: update external agent: name is required")
	}
	if rec.Version <= 0 {
		return nil, ErrExternalAgentConflict
	}
	now := s.now()
	rec.TeamKey = strings.TrimSpace(rec.TeamKey)
	if rec.TeamUID == "" && rec.TeamKey != "" {
		rec.TeamUID = s.resolveExternalAgentTeamUID(ctx, rec.TeamKey)
	}
	role, rerr := normalizeExternalAgentRole(rec.Role)
	if rerr != nil {
		return nil, fmt.Errorf("%w: update external agent %q: %v", ErrExternalAgentInvalid, name, rerr)
	}
	rec.Role = role
	if cerr := validateExternalAgentOwnership(rec.Role, rec.TeamKey, rec.OwnerHuman); cerr != nil {
		return nil, fmt.Errorf("%w: update external agent %q: %v", ErrExternalAgentInvalid, name, cerr)
	}
	if rec.Status == "" {
		rec.Status = ExternalAgentStatusUnbound
	}
	if rec.Metadata.Type == "" {
		rec.Metadata.Type = externalAgentTypeExternal
	}
	delegatedJSON, err := marshalExternalAgentJSON(rec.DelegatedTeams, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal delegated teams: %w", err)
	}
	joinCodesJSON, err := marshalExternalAgentJSON(rec.JoinCodes, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal join codes: %w", err)
	}
	bindingJSON, err := marshalExternalAgentJSON(rec.Binding, "{}")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal binding: %w", err)
	}
	roomsJSON, err := marshalExternalAgentJSON(rec.Rooms, "[]")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal rooms: %w", err)
	}
	metadataJSON, err := marshalExternalAgentJSON(rec.Metadata, "{}")
	if err != nil {
		return nil, fmt.Errorf("resources: marshal metadata: %w", err)
	}
	result, err := s.DB.ExecContext(ctx,
		"UPDATE external_agents SET team_uid = ?, team_key = ?, runtime = ?, role = ?, display_name = ?, status = ?, "+
			"bound_until = ?, matrix_user_id = ?, binding_token_hash = ?, owner_human = ?, delegated_teams_json = ?, join_codes_json = ?, "+
			"binding_json = ?, rooms_json = ?, metadata_json = ?, version = version + 1, updated_at = ? "+
			"WHERE name = ? AND version = ? AND deleted_at IS NULL",
		nullableExternalAgentString(rec.TeamUID), nullableExternalAgentString(rec.TeamKey), rec.Runtime, rec.Role,
		nullableExternalAgentString(rec.DisplayName), rec.Status, rec.BoundUntil,
		nullableExternalAgentString(rec.MatrixUserID), nullableExternalAgentString(rec.BindingTokenHash),
		nullableExternalAgentString(rec.OwnerHuman), delegatedJSON, joinCodesJSON, bindingJSON, roomsJSON, metadataJSON,
		now, name, rec.Version)
	if err != nil {
		if isDuplicateKey(err) {
			return nil, ErrExternalAgentConflict
		}
		return nil, fmt.Errorf("resources: update external agent %q: %w", name, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("resources: update external agent %q rows: %w", name, err)
	}
	if affected == 0 {
		if _, gerr := s.GetExternalAgent(ctx, name); errors.Is(gerr, ErrExternalAgentNotFound) {
			return nil, ErrExternalAgentNotFound
		}
		return nil, ErrExternalAgentConflict
	}
	return s.GetExternalAgent(ctx, name)
}

// DeleteExternalAgent soft-deletes the row and removes a worker from its
// team's externalAgentMembers roster in the same transaction. Deleting an
// already-deleted or unknown agent is ErrExternalAgentNotFound.
func (s *SQLStore) DeleteExternalAgent(ctx context.Context, name string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var teamKey string
		err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(team_key, '') FROM external_agents WHERE name = ? AND deleted_at IS NULL FOR UPDATE", name).Scan(&teamKey)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrExternalAgentNotFound
		}
		if err != nil {
			return fmt.Errorf("resources: lock external agent %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE external_agents SET deleted_at = ?, version = version + 1, updated_at = ? WHERE name = ? AND deleted_at IS NULL",
			now, now, name); err != nil {
			return fmt.Errorf("resources: delete external agent %q: %w", name, err)
		}
		if strings.TrimSpace(teamKey) != "" {
			if rerr := removeExternalAgentFromTeamRosterTx(ctx, tx, teamKey, name, now); rerr != nil && !errors.Is(rerr, ErrExternalAgentTeamNotFound) {
				return rerr
			}
		}
		return nil
	})
}

// ExternalAgentTeamScope resolves an agent's authoritative team scope from
// service state (the R3 native equivalent of the controller's
// auth.ExternalAgentTeamScope):
//
//   - worker: its spec.team, when the team exists and its projection still
//     lists the agent in spec.externalAgentMembers and has a human anchor
//     (admin or humanMembers);
//   - assistant: the owner Human's current accessible teams intersected with
//     spec.delegatedTeams (empty delegates all owner teams).
//
// It fails closed: a missing team/owner or an invalid roster returns an
// error instead of an empty scope.
func (s *SQLStore) ExternalAgentTeamScope(ctx context.Context, name string) ([]string, error) {
	rec, err := s.GetExternalAgent(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.externalAgentTeamScope(ctx, rec)
}

func (s *SQLStore) externalAgentTeamScope(ctx context.Context, rec *ExternalAgentRecord) ([]string, error) {
	if rec == nil {
		return nil, errors.New("resources: external agent is required")
	}
	switch rec.Role {
	case ExternalAgentRoleWorker, ExternalAgentRoleSecretary:
	default:
		return nil, fmt.Errorf("external agent %q has unsupported role %q", rec.Name, rec.Role)
	}
	if rec.Role == ExternalAgentRoleWorker {
		teamKey := strings.TrimSpace(rec.TeamKey)
		if teamKey == "" {
			return nil, fmt.Errorf("external worker %q has no team binding", rec.Name)
		}
		team, err := s.GetTeam(ctx, teamKey)
		if err != nil {
			return nil, fmt.Errorf("get external worker team %q: %w", teamKey, err)
		}
		var doc TeamDocument
		if err := json.Unmarshal(team.Document, &doc); err != nil || len(team.Document) == 0 {
			return nil, fmt.Errorf("external worker team %q has no readable projection", teamKey)
		}
		if doc.Spec.Admin == nil && len(doc.Spec.HumanMembers) == 0 {
			return nil, fmt.Errorf("external worker team %q has no human members", teamKey)
		}
		listed := false
		for _, ref := range doc.Spec.ExternalAgentMembers {
			if ref.Name == rec.Name {
				listed = true
				break
			}
		}
		if !listed {
			return nil, fmt.Errorf("external worker %q is not in team %q externalAgentMembers roster", rec.Name, teamKey)
		}
		return []string{teamKey}, nil
	}

	ownerName := strings.TrimSpace(rec.OwnerHuman)
	if ownerName == "" {
		return nil, fmt.Errorf("external agent %q has no ownerHuman binding", rec.Name)
	}
	owner, err := s.GetHumanByUsername(ctx, ownerName)
	if err != nil {
		return nil, fmt.Errorf("get external agent owner human %q: %w", ownerName, err)
	}
	var ownerDoc HumanDocument
	if err := json.Unmarshal(owner.Document, &ownerDoc); err != nil {
		return nil, fmt.Errorf("decode external agent owner human %q: %w", ownerName, err)
	}
	teams, err := s.humanAccessibleTeams(ctx, owner.Username, &ownerDoc)
	if err != nil {
		return nil, err
	}
	return delegatedExternalAgentScope(teams, rec.DelegatedTeams), nil
}

// humanAccessibleTeams mirrors the controller auth.HumanAccessibleTeams over
// the service projections: L1 admins see every live team; L2 humans see
// spec.accessibleTeams plus the teams they administer or belong to.
func (s *SQLStore) humanAccessibleTeams(ctx context.Context, username string, owner *HumanDocument) ([]string, error) {
	all, err := s.ListTeams(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	out := make([]string, 0)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	switch owner.Spec.PermissionLevel {
	case 1:
		for _, team := range all {
			add(team.Slug)
		}
	case 2:
		for _, name := range owner.Spec.AccessibleTeams {
			add(name)
		}
		ownerMatrixID := strings.TrimSpace(owner.Status.MatrixUserID)
		for _, team := range all {
			var doc TeamDocument
			if err := json.Unmarshal(team.Document, &doc); err != nil {
				continue
			}
			member := doc.Spec.Admin != nil && doc.Spec.Admin.Name == username
			for _, hm := range doc.Spec.HumanMembers {
				if hm.MatrixUserID != "" && ownerMatrixID != "" {
					member = member || hm.MatrixUserID == ownerMatrixID
				} else if hm.Name != "" {
					member = member || hm.Name == username
				}
			}
			if member {
				add(team.Slug)
			}
		}
	default:
		return nil, fmt.Errorf("human %q has unsupported permissionLevel %d for delegation (1=admin, 2=team)", username, owner.Spec.PermissionLevel)
	}
	sort.Strings(out)
	return out, nil
}

// delegatedExternalAgentScope intersects the owner's teams with the optional
// explicit delegation. Empty delegation inherits the owner's full set; an
// explicit list can only narrow it.
func delegatedExternalAgentScope(ownerTeams, delegated []string) []string {
	if len(delegated) == 0 {
		out := append([]string(nil), ownerTeams...)
		sort.Strings(out)
		return out
	}
	allowed := make(map[string]struct{}, len(ownerTeams))
	for _, team := range ownerTeams {
		allowed[team] = struct{}{}
	}
	seen := make(map[string]struct{}, len(delegated))
	out := make([]string, 0, len(delegated))
	for _, team := range delegated {
		team = strings.TrimSpace(team)
		if team == "" {
			continue
		}
		if _, ok := seen[team]; ok {
			continue
		}
		if _, ok := allowed[team]; !ok {
			continue
		}
		seen[team] = struct{}{}
		out = append(out, team)
	}
	sort.Strings(out)
	return out
}

// lockTeamProjection locks a live team row and its projection and returns
// (team_uid, team_json). Unknown/tombstoned teams are
// ErrExternalAgentTeamNotFound; a team without a projection is an error
// because the roster lives in team_json.
func lockTeamProjection(ctx context.Context, tx *sql.Tx, teamSlug string) (string, []byte, error) {
	var uid string
	err := tx.QueryRowContext(ctx, "SELECT team_uid FROM teams WHERE team_slug = ? FOR UPDATE", teamSlug).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("team %q: %w", teamSlug, ErrExternalAgentTeamNotFound)
	}
	if err != nil {
		return "", nil, fmt.Errorf("resources: lock team %q: %w", teamSlug, err)
	}
	var marker string
	err = tx.QueryRowContext(ctx, "SELECT team_uid FROM team_deletions WHERE team_uid = ?", uid).Scan(&marker)
	if err == nil {
		return "", nil, fmt.Errorf("team %q: %w", teamSlug, ErrExternalAgentTeamNotFound)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("resources: team %q tombstone: %w", teamSlug, err)
	}
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT team_json FROM team_projections WHERE team_uid = ? FOR UPDATE", uid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("team %q has no projection: %w", teamSlug, ErrExternalAgentTeamNotFound)
	}
	if err != nil {
		return "", nil, fmt.Errorf("resources: lock team %q projection: %w", teamSlug, err)
	}
	return uid, raw, nil
}

// teamDocumentWithExternalAgentMember adds or removes one name from
// spec.externalAgentMembers while preserving every other team field. It
// returns (updated, changed, error); changed=false means the roster already
// had the desired membership (add) and no write is needed.
func teamDocumentWithExternalAgentMember(raw []byte, agentName string, add bool) ([]byte, bool, error) {
	if len(raw) == 0 {
		return nil, false, errors.New("team projection is empty")
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, fmt.Errorf("decode team document: %w", err)
	}
	spec := map[string]json.RawMessage{}
	if rawSpec, ok := doc["spec"]; ok && len(rawSpec) > 0 {
		if err := json.Unmarshal(rawSpec, &spec); err != nil {
			return nil, false, fmt.Errorf("decode team spec: %w", err)
		}
	}
	var refs []TeamExternalAgentRef
	if rawRefs, ok := spec["externalAgentMembers"]; ok && len(rawRefs) > 0 {
		if err := json.Unmarshal(rawRefs, &refs); err != nil {
			return nil, false, fmt.Errorf("decode team externalAgentMembers: %w", err)
		}
	}
	found := false
	filtered := make([]TeamExternalAgentRef, 0, len(refs)+1)
	for _, ref := range refs {
		if ref.Name == agentName {
			found = true
			if add {
				filtered = append(filtered, ref)
			}
			continue
		}
		filtered = append(filtered, ref)
	}
	if add {
		if found {
			return raw, false, nil
		}
		filtered = append(filtered, TeamExternalAgentRef{Name: agentName, Role: ExternalAgentRoleWorker})
	} else if !found {
		return raw, false, nil
	}
	refsJSON, err := json.Marshal(filtered)
	if err != nil {
		return nil, false, err
	}
	spec["externalAgentMembers"] = refsJSON
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, false, err
	}
	doc["spec"] = specJSON
	updated, err := json.Marshal(doc)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

// AddExternalAgentToTeamRoster appends a worker to the Team's authoritative
// externalAgentMembers roster (idempotent). It is the service-mode equivalent
// of the controller's addWorkerToTeamRoster CR update.
func (s *SQLStore) AddExternalAgentToTeamRoster(ctx context.Context, teamName, agentName string) error {
	teamName = strings.TrimSpace(teamName)
	agentName = strings.TrimSpace(agentName)
	if teamName == "" || agentName == "" {
		return errors.New("resources: team and agent are required for the external agent roster")
	}
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		uid, raw, err := lockTeamProjection(ctx, tx, teamName)
		if err != nil {
			return err
		}
		updated, changed, err := teamDocumentWithExternalAgentMember(raw, agentName, true)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE team_projections SET team_json = ?, updated_at = ? WHERE team_uid = ?", updated, now, uid); err != nil {
			return fmt.Errorf("resources: update team %q roster: %w", teamName, err)
		}
		return nil
	})
}

// RemoveExternalAgentFromTeamRoster removes a name from the roster
// (idempotent). Unknown teams are ErrExternalAgentTeamNotFound; callers that
// are cleaning up a deleted agent may ignore that.
func (s *SQLStore) RemoveExternalAgentFromTeamRoster(ctx context.Context, teamName, agentName string) error {
	teamName = strings.TrimSpace(teamName)
	agentName = strings.TrimSpace(agentName)
	if teamName == "" || agentName == "" {
		return nil
	}
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		uid, raw, err := lockTeamProjection(ctx, tx, teamName)
		if err != nil {
			return err
		}
		updated, changed, err := teamDocumentWithExternalAgentMember(raw, agentName, false)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE team_projections SET team_json = ?, updated_at = ? WHERE team_uid = ?", updated, now, uid); err != nil {
			return fmt.Errorf("resources: update team %q roster: %w", teamName, err)
		}
		return nil
	})
}

func removeExternalAgentFromTeamRosterTx(ctx context.Context, tx *sql.Tx, teamName, agentName string, now time.Time) error {
	uid, raw, err := lockTeamProjection(ctx, tx, teamName)
	if err != nil {
		return err
	}
	updated, changed, err := teamDocumentWithExternalAgentMember(raw, agentName, false)
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE team_projections SET team_json = ?, updated_at = ? WHERE team_uid = ?", updated, now, uid); err != nil {
		return fmt.Errorf("resources: update team %q roster: %w", teamName, err)
	}
	return nil
}
