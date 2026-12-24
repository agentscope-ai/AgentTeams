package task

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
)

// Project is the business root of a task tree (work.projects).
type Project struct {
	UID           string
	Key           string
	OwnerScope    string
	OwnerTeamID   string
	Name          string
	Status        string
	CreatedByType string
	CreatedByID   string
	PauseSources  []string
	Version       int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
	// residual metadata document (projects.metadata_json),
	// merged by CommitProjectMeta and carried in MetaDocument.
	Metadata map[string]any
	// L1: the Matrix room the project originated from
	// (projects.origin_room_id). Populated by GetProjectByRef only —
	// the rooms endpoint reads it; no other project read needs it yet.
	OriginRoomID string
	// ProjectRoomID is the project-owned Matrix room registered in the
	// create transaction (res.project_rooms role=project, is_primary=1).
	ProjectRoomID string
	// RoomKind is the Matrix room.meta roomKind declared by the caller.
	// role=project accepts only "project_room"; the controller gateway
	// verifies the actual room.meta before forwarding.
	RoomKind string
	// Standalone marks a project with no team and no required room
	// (owner_scope=global, metadata.standalone=true).
	Standalone bool
	// ProjectType is an optional domain label (D70). Standalone projects
	// persist project_type=standalone in metadata.
	ProjectType string
	// OwnerHumanUID is the human project owner seed. CreateProject writes
	// it to projects.owner_id and project_members(role=owner). Non-human
	// callers must pass it explicitly (or through on_behalf_of); a non-human
	// actor id is never promoted to owner.
	OwnerHumanUID string
	// CreatorHumanUID is the human creator principal seeded as admin when
	// it differs from the owner (the represented human for an agent
	// on_behalf_of call). Empty falls back to the human actor.
	CreatorHumanUID string
}

// unmarshalMetadata loads a metadata_json column value into a map, skipping
// NULL/empty/'{}' payloads .
func unmarshalMetadata(raw []byte, dst *map[string]any) {
	if len(raw) == 0 || string(raw) == "{}" || string(raw) == "null" {
		return
	}
	_ = json.Unmarshal(raw, dst)
}

// ErrProjectNotFound marks a missing project row.
var ErrProjectNotFound = errors.New("task: project not found")

// ErrTerminalTask marks a mutation on a terminal task.
var ErrTerminalTask = errors.New("task: task is terminal")

// ErrProjectTerminal marks a lifecycle action refused because the project
// already settled (completed or cancelled): the lifecycle has no outgoing
// edge from a terminal state (R249 #14㉜ contract-consistency fix).
var ErrProjectTerminal = errors.New("task: project is terminal")

// ErrProjectTasksNotTerminal marks a project complete refused while at
// least one task of the project has not settled yet; this enforces the
// CLI contract "all tasks must be terminal" server-side.
var ErrProjectTasksNotTerminal = errors.New("task: project complete requires every task to be terminal")

// projectSettled reports whether the project status is a terminal
// lifecycle state.
func projectSettled(status string) bool {
	return status == "completed" || status == "cancelled"
}

// metadata_json is the residual document carrier of the project
// meta commit; COALESCE to '{}' keeps the scan non-NULL.
const projectColumns = "project_uid, project_key, owner_scope, COALESCE(owner_team_id, ''), name, status, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, COALESCE(metadata_json, '{}')"

// CreateProject inserts an active project.
// projectUIDMaxLength mirrors the projects.project_uid column. Creating a
// longer id must be rejected as invalid input instead of surfacing a
// database length error as a 500.
const projectUIDMaxLength = 26

// validProjectUID reports whether uid has the shape of a project reference
// the service can address (1-26 bytes, i.e. it fits the CHAR(26) columns).
// It intentionally still accepts legacy ids: old project rows keep their
// non-ULID uids and the read paths must keep resolving them. New UID
// issuance is governed by IsProjectULID, not by this helper.
func validProjectUID(uid string) bool {
	return uid != "" && len(uid) <= projectUIDMaxLength
}

// projectRoomKind defaults an unspecified declared kind to project_room. The
// handler rejects explicit non-project kinds before the store is reached.
func projectRoomKind(kind string) string {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return "project_room"
	}
	return kind
}

func (s *Store) CreateProject(ctx context.Context, p *Project, a Actor) (*Project, error) {
	if p == nil || strings.TrimSpace(p.Key) == "" || strings.TrimSpace(p.Name) == "" {
		return nil, invalidRequest("task: project create: key and name are required")
	}
	if p.OwnerScope == "" {
		p.OwnerScope = "team"
	}
	switch p.OwnerScope {
	case "team", "cross_team", "global":
	default:
		return nil, invalidRequest("task: project create: owner_scope must be team, cross_team or global")
	}
	if p.OwnerScope == "global" {
		if strings.TrimSpace(p.OwnerTeamID) != "" {
			return nil, invalidRequest("task: project create: global scope cannot carry owner_team_id")
		}
	} else if p.OwnerScope == "team" && strings.TrimSpace(p.OwnerTeamID) == "" {
		return nil, invalidRequest("task: project create: owner_team_id is required for team scope")
	}
	if p.Standalone {
		p.OwnerScope, p.OwnerTeamID = "global", ""
	}
	// New projects always get a 26-character Crockford ULID: the server mints
	// it when the caller omits project_uid, and an explicit uid is accepted
	// only when it already is a ULID. The two transition allowances are the
	// env gate (legacy controller/importer window) and a uid that already
	// resolves through work.project_aliases in the target scope.
	if strings.TrimSpace(p.UID) == "" {
		p.UID = NewID()
	}
	if !IsProjectULID(p.UID) {
		// Legacy ids are still bounded by CHAR(26): a 41-char legacy controller
		// id must move to project_key, not into project_uid.
		if len(p.UID) > projectUIDMaxLength {
			return nil, invalidRequest("task: project create: project_uid must be 1-26 characters")
		}
		if !allowLegacyProjectUID() {
			aliasTeam := ""
			if p.OwnerScope != "global" {
				aliasTeam = strings.TrimSpace(p.OwnerTeamID)
				if resolved := s.resolveTeamUIDFromRes(ctx, aliasTeam); resolved != "" {
					aliasTeam = resolved
				}
			}
			known, kerr := s.projectAliasExists(ctx, p.UID, p.OwnerScope, aliasTeam)
			if kerr != nil {
				return nil, fmt.Errorf("task: project create: project_uid check: %w", kerr)
			}
			if !known {
				return nil, invalidRequest("task: project create: project_uid must be a 26-character Crockford ULID (set AGENTTEAMS_ALLOW_LEGACY_PROJECT_UID=true only for a legacy controller/importer transition)")
			}
		}
	}
	if p.Metadata == nil {
		p.Metadata = map[string]any{}
	}
	if p.Standalone {
		p.Metadata["standalone"] = true
		if _, ok := p.Metadata["project_type"]; !ok {
			p.Metadata["project_type"] = "standalone"
		}
	}
	if p.ProjectType != "" {
		p.Metadata["project_type"] = p.ProjectType
	}
	p.Status, p.Version = "active", 1
	now := s.now()
	p.CreatedAt, p.UpdatedAt = now, now
	p.CreatedByType, p.CreatedByID = a.Type, a.ID
	// The owner is a human principal. A human caller defaults to itself;
	// a non-human caller falls back to an explicit OwnerHumanUID (the HTTP
	// layer requires it for normal projects) or the represented human on
	// an on_behalf_of call. The actor id itself is never used as an owner.
	ownerHuman := strings.TrimSpace(p.OwnerHumanUID)
	if ownerHuman == "" && a.Type == "human" {
		ownerHuman = a.ID
	}
	p.OwnerHumanUID = ownerHuman
	creatorHuman := strings.TrimSpace(p.CreatorHumanUID)
	if creatorHuman == "" {
		if a.Type == "human" {
			creatorHuman = a.ID
		} else if a.OnBehalfOfID != "" {
			creatorHuman = a.OnBehalfOfID
		}
	}
	if err := validateProjectSeedPrincipal("owner", ownerHuman); err != nil {
		return nil, err
	}
	if err := validateProjectSeedPrincipal("creator", creatorHuman); err != nil {
		return nil, err
	}
	if err := validateProjectSeedPrincipal("actor", a.ID); err != nil {
		return nil, err
	}
	// The room binding is part of the create transaction on the shared v1
	// database instance (res and work are separate schemas, one DSN server).
	// Keeping it inside the work transaction makes "project row + primary
	// room" atomic; the separate-transaction branch exists only for
	// single-schema test stores and split deployments.
	roomInTx := p.ProjectRoomID != "" && s.ResSchema != ""
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		// rooms (16-数据模型 §2.4/§4.1): origin_room_id is provenance
		// only (the room the project was initiated from). Written ONLY on
		// the create path (app-level immutability) and never into
		// project_rooms bindings - source rooms are not project rooms.
		metaArg := any(nil)
		if len(p.Metadata) > 0 {
			raw, merr := json.Marshal(p.Metadata)
			if merr != nil {
				return fmt.Errorf("task: create project %q: metadata: %w", p.UID, merr)
			}
			metaArg = string(raw)
		}
		// Canonicalize the owner team reference to the stable team_uid when
		// the resources projection is available. The project row and the
		// work.project_teams grant then use the same identity the controller
		// can resolve from its slug claim; an unresolvable reference is kept
		// verbatim (legacy single-schema fallback) and the ACL lookup also
		// accepts the slug form.
		if p.OwnerScope != "global" && strings.TrimSpace(p.OwnerTeamID) != "" {
			resolved := s.resolveTeamUIDTx(ctx, tx, p.OwnerTeamID)
			if resolved == "" {
				resolved = s.resolveTeamUIDFromRes(ctx, p.OwnerTeamID)
			}
			if resolved != "" {
				p.OwnerTeamID = resolved
			}
		}
		var ownerTypeArg, ownerIDArg any
		if ownerHuman != "" {
			ownerTypeArg, ownerIDArg = "human", ownerHuman
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, owner_type, owner_id, created_by_type, created_by_id, pause_sources_json, version, created_at, updated_at, origin_room_id, metadata_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			p.UID, p.Key, p.OwnerScope, nullStr(p.OwnerTeamID), p.Name, p.Status, ownerTypeArg, ownerIDArg, nullStr(p.CreatedByType), nullStr(p.CreatedByID), nil, now, now, nullStr(p.OriginRoomID), metaArg)
		if err != nil {
			return fmt.Errorf("task: create project %q: %w", p.UID, err)
		}
		if err := s.seedProjectACLTx(ctx, tx, p, a, ownerHuman, creatorHuman, now); err != nil {
			return err
		}
		if roomInTx {
			if err := s.bindProjectRoomTx(ctx, tx, p, now); err != nil {
				return err
			}
		}
		if err := recordProjectAudit(ctx, tx, p.UID, a, "project.create", now); err != nil {
			return err
		}
		return s.recordProjectHistoryInline(ctx, tx, p, a, "project.created", now)
	})
	if err != nil {
		return nil, err
	}
	if p.ProjectRoomID != "" && !roomInTx {
		if err := s.bindProjectRoomSeparate(ctx, p, now); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// seedProjectACLTx writes the creation ACL seeds into the work schema in
// the project-create transaction: the human owner row, the creator admin row
// (when the creator is a different human), and the owner team rw grant with
// its workspace scope. Non-human actor ids never become owner or admin. The
// same transaction appends a project_acl_audit(acl.create) row with the
// before/after snapshot.
func (s *Store) seedProjectACLTx(ctx context.Context, tx *sql.Tx, p *Project, a Actor, ownerHuman, creatorHuman string, now time.Time) error {
	if err := validateProjectSeedPrincipal("owner", ownerHuman); err != nil {
		return err
	}
	if err := validateProjectSeedPrincipal("creator", creatorHuman); err != nil {
		return err
	}
	var members []ACLMember
	if ownerHuman != "" {
		if _, err := tx.ExecContext(ctx,
			"INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)",
			p.UID, ownerHuman, now, now); err != nil {
			return fmt.Errorf("task: create project %q: owner member: %w", p.UID, err)
		}
		members = append(members, ACLMember{PrincipalUID: ownerHuman, Role: "owner"})
	}
	if creatorHuman != "" && creatorHuman != ownerHuman {
		if _, err := tx.ExecContext(ctx,
			"INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'admin', 1, ?, ?)",
			p.UID, creatorHuman, now, now); err != nil {
			return fmt.Errorf("task: create project %q: creator admin: %w", p.UID, err)
		}
		members = append(members, ACLMember{PrincipalUID: creatorHuman, Role: "admin"})
	}
	var teams []ACLTeam
	if p.OwnerScope != "global" {
		if teamUID := strings.TrimSpace(p.OwnerTeamID); teamUID != "" {
			scope := "workstreams/" + teamUID + "/"
			if _, err := tx.ExecContext(ctx,
				"INSERT IGNORE INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, 'rw', 1, ?, ?)",
				p.UID, teamUID, scope, now, now); err != nil {
				return fmt.Errorf("task: create project %q: owner team grant: %w", p.UID, err)
			}
			teams = append(teams, ACLTeam{TeamUID: teamUID, AccessMode: "rw", WorkspaceScope: scope})
		}
	}
	if len(members) == 0 && len(teams) == 0 {
		return nil
	}
	before := ProjectACLDetail{ProjectUID: p.UID, ACLVersion: 1}
	after := ProjectACLDetail{ProjectUID: p.UID, OwnerType: "human", OwnerID: ownerHuman, OwnerTeamID: p.OwnerTeamID, ACLVersion: 1, Members: members, Teams: teams}
	if ownerHuman == "" {
		after.OwnerType, after.OwnerID = "", ""
	}
	return insertProjectACLAuditRowTx(ctx, tx, p.UID, a, "acl.create", "project", p.UID, before, after, now)
}

// projectMemberPrincipalMaxLen mirrors work.project_members.principal_uid
// after the actor-ref widening migration. Principal refs are human names or
// Matrix ids rather than fixed-width ULIDs, so the seed must accept them
// instead of silently dropping every id longer than 26 bytes.
const projectMemberPrincipalMaxLen = 191

// validateProjectSeedPrincipal rejects an overlong seed principal before any
// row is written. A human name or Matrix id within the column limit is kept
// as-is; exceeding the limit is an invalid request, not a silent skip.
func validateProjectSeedPrincipal(role, principal string) error {
	if principal == "" {
		return nil
	}
	if !utf8.ValidString(principal) {
		return invalidRequest(fmt.Sprintf("task: project create: %s principal must be valid UTF-8", role))
	}
	if utf8.RuneCountInString(principal) > projectMemberPrincipalMaxLen {
		return invalidRequest(fmt.Sprintf("task: project create: %s principal must be at most %d characters", role, projectMemberPrincipalMaxLen))
	}
	return nil
}

// resolveTeamUIDFromRes resolves a team ref through the resources pool when
// the work transaction cannot address the res schema directly (single-schema
// test stores or split deployments). A miss returns "".
func (s *Store) resolveTeamUIDFromRes(ctx context.Context, teamRef string) string {
	teamRef = strings.TrimSpace(teamRef)
	if teamRef == "" || s.Res == nil {
		return ""
	}
	var uid string
	if err := s.Res.QueryRowContext(ctx, "SELECT team_uid FROM teams WHERE team_uid = ? OR team_slug = ? LIMIT 1", teamRef, teamRef).Scan(&uid); err != nil {
		return ""
	}
	return uid
}

// resTable returns a schema-qualified resources table name. The schema is
// parsed from the Res DSN and restricted to an identifier-safe value so it
// cannot inject SQL; an empty/unsafe schema returns the unqualified name
// (single-schema test stores).
func (s *Store) resTable(name string) string {
	schema := strings.TrimSpace(s.ResSchema)
	if schema == "" {
		return name
	}
	for _, r := range schema {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return name
	}
	return "`" + schema + "`." + name
}

// resolveTeamUIDTx resolves a res.teams team_uid from either a team_uid or a
// team_slug. A missing projection is not fatal: the project row is the
// authority and the res projection catches up later. Returns "" when the
// resources schema is not configured or the team is not projected.
func (s *Store) resolveTeamUIDTx(ctx context.Context, tx *sql.Tx, teamRef string) string {
	teamRef = strings.TrimSpace(teamRef)
	if teamRef == "" || strings.TrimSpace(s.ResSchema) == "" {
		return ""
	}
	var uid string
	err := tx.QueryRowContext(ctx,
		"SELECT team_uid FROM "+s.resTable("teams")+" WHERE team_uid = ? OR team_slug = ? LIMIT 1",
		teamRef, teamRef).Scan(&uid)
	if err != nil {
		return ""
	}
	return uid
}

// bindProjectRoomTx writes the primary project-room binding inside the
// project-create transaction (schema-qualified res.project_rooms). room_id is
// the primary key, so a room already bound to any project fails the whole
// create with a 409 at the handler.
func (s *Store) bindProjectRoomTx(ctx context.Context, tx *sql.Tx, p *Project, now time.Time) error {
	teamUID := s.resolveTeamUIDTx(ctx, tx, p.OwnerTeamID)
	_, err := tx.ExecContext(ctx,
		"INSERT INTO "+s.resTable("project_rooms")+" (room_id, project_uid, team_uid, role, is_primary, room_kind, bound_by, created_at) VALUES (?, ?, ?, 'project', 1, ?, 'api', ?)",
		p.ProjectRoomID, p.UID, nullStr(teamUID), projectRoomKind(p.RoomKind), now)
	if err != nil {
		return fmt.Errorf("task: create project %q: bind project room: %w", p.UID, err)
	}
	return nil
}

// bindProjectRoomSeparate is the fallback for stores without a Res schema
// (unit tests, split res/work deployments): the project row is already
// committed, so a binding failure leaves a recoverable project row instead
// of silently reporting success. The shared v1 deployment never takes this
// path.
func (s *Store) bindProjectRoomSeparate(ctx context.Context, p *Project, now time.Time) error {
	if s.Res == nil {
		return fmt.Errorf("task: create project %q: project_rooms requires the resources schema pool", p.UID)
	}
	tx, err := s.Res.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("task: create project %q: bind project room: %w", p.UID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO project_rooms (room_id, project_uid, team_uid, role, is_primary, room_kind, bound_by, created_at) VALUES (?, ?, NULL, 'project', 1, ?, 'api', ?)",
		p.ProjectRoomID, p.UID, projectRoomKind(p.RoomKind), now); err != nil {
		return fmt.Errorf("task: create project %q: bind project room: %w", p.UID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("task: create project %q: bind project room: %w", p.UID, err)
	}
	return nil
}

// GetProject reads one project.
func (s *Store) GetProject(ctx context.Context, uid string) (*Project, error) {
	var p Project
	var raw, metaRaw []byte
	var cbType, cbID sql.NullString
	err := s.DB.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE project_uid = ?", uid).
		Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw)
	p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get project: %w", err)
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p.PauseSources)
	}
	unmarshalMetadata(metaRaw, &p.Metadata)
	return &p, nil
}

// projectColumnsRoom extends projectColumns with origin_room_id — the
// L1 rooms endpoint reads the project's origin room, no other project read
// needs the column yet (keeping projectColumns unchanged keeps every
// existing scan site intact).
const projectColumnsRoom = projectColumns + ", COALESCE(origin_room_id, '')"

// scanProjectRowWithRoom scans one projects row selected through
// projectColumnsRoom into p (the shared tail of GetProjectByRef).
func scanProjectRowWithRoom(p *Project, raw, metaRaw []byte, cbType, cbID sql.NullString) {
	p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p.PauseSources)
	}
	unmarshalMetadata(metaRaw, &p.Metadata)
}

// GetProjectByRef resolves a project reference that may be the project UID,
// the project key, or a work.project_aliases alias (L1: the rooms endpoint —
// and the detail endpoint — accept all addressing forms). The UID lookup
// wins; only on a miss are the owner-scoped key and alias namespaces
// addressed, so a UID-addressed request behaves exactly like GetProject.
//
// Key and alias lookups are scoped: projects.project_key is unique only per
// (owner_scope, owner_team_key), so the key pass and the alias pass are
// restricted to the caller/target scope. A ref matching several rows in that
// scope returns ErrProjectAmbiguous (typed 409) instead of silently picking
// the first row. An unknown ref returns ErrProjectNotFound.
func (s *Store) GetProjectByRef(ctx context.Context, ref string, scope ProjectRefScope) (*Project, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, ErrProjectNotFound
	}
	var p Project
	var raw, metaRaw []byte
	var cbType, cbID sql.NullString
	scan := func(row interface{ Scan(...any) error }) error {
		return row.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw, &p.OriginRoomID)
	}
	if err := scan(s.DB.QueryRowContext(ctx, "SELECT "+projectColumnsRoom+" FROM projects WHERE project_uid = ?", ref)); err == nil {
		scanProjectRowWithRoom(&p, raw, metaRaw, cbType, cbID)
		return &p, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
	}
	f := s.resolveProjectScopeFilter(ctx, scope)
	pred, args := f.predicate()
	keyQuery := "SELECT " + projectColumnsRoom + " FROM projects WHERE project_key = ?"
	keyArgs := []any{ref}
	if pred != "" {
		keyQuery += " AND " + pred
		keyArgs = append(keyArgs, args...)
	}
	keyQuery += " LIMIT 2"
	rows, err := s.DB.QueryContext(ctx, keyQuery, keyArgs...)
	if err != nil {
		return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
	}
	matches := make([]*Project, 0, 2)
	for rows.Next() {
		var mp Project
		var mraw, mmetaRaw []byte
		var mcbType, mcbID sql.NullString
		if err := rows.Scan(&mp.UID, &mp.Key, &mp.OwnerScope, &mp.OwnerTeamID, &mp.Name, &mp.Status, &mcbType, &mcbID, &mraw, &mp.Version, &mp.CreatedAt, &mp.UpdatedAt, &mmetaRaw, &mp.OriginRoomID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
		}
		scanProjectRowWithRoom(&mp, mraw, mmetaRaw, mcbType, mcbID)
		matches = append(matches, &mp)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("task: get project by ref %q: %w", ref, err)
	}
	rows.Close()
	if len(matches) > 1 {
		return nil, projectAmbiguousError(ref, len(matches))
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	// Legacy alias: work.project_aliases maps an old project id/key to the
	// canonical uid (written by the legacy corpus importer, and by any future
	// re-key). It is consulted only after the uid and key passes so every
	// pre-existing ref keeps its exact resolution order. The alias rows are
	// scoped like the key rows; the target project must belong to the same
	// namespace (a stale/manual alias row must not address another scope).
	aliasUIDs, aerr := s.projectRefUIDs(ctx, "project_aliases", "alias_key", ref, f)
	if aerr != nil {
		return nil, fmt.Errorf("task: get project by ref %q (alias lookup): %w", ref, aerr)
	}
	aliasUIDs = dedupeProjectUIDs(aliasUIDs)
	if len(aliasUIDs) > 1 {
		return nil, projectAmbiguousError(ref, len(aliasUIDs))
	}
	if len(aliasUIDs) == 0 {
		return nil, ErrProjectNotFound
	}
	if err := scan(s.DB.QueryRowContext(ctx, "SELECT "+projectColumnsRoom+" FROM projects WHERE project_uid = ?", aliasUIDs[0])); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("task: get project by ref %q (alias %q): %w", ref, aliasUIDs[0], err)
	}
	if !f.allows(p.OwnerScope, p.OwnerTeamID) {
		return nil, ErrProjectNotFound
	}
	scanProjectRowWithRoom(&p, raw, metaRaw, cbType, cbID)
	return &p, nil
}

// ResProjectRoom is one res.project_rooms binding row of the project (L1
// rooms endpoint). Role is the res schema role enum value
// (project|task|review|handoff|notification).
type ResProjectRoom struct {
	RoomID string
	Role   string
	Kind   string
}

// ListResProjectRooms reads the res.project_rooms rows bound to the project.
// The res pool is optional (nil Res keeps single-schema test stores): it
// returns an empty list, never an error.
func (s *Store) ListResProjectRooms(ctx context.Context, uid string) ([]ResProjectRoom, error) {
	if s.Res == nil {
		return nil, nil
	}
	rows, err := s.Res.QueryContext(ctx, "SELECT room_id, role, room_kind FROM project_rooms WHERE project_uid = ? AND invalidated_at IS NULL ORDER BY is_primary DESC, created_at", uid)
	if err != nil {
		return nil, fmt.Errorf("task: list res project rooms: %w", err)
	}
	defer rows.Close()
	out := make([]ResProjectRoom, 0, 4)
	for rows.Next() {
		var b ResProjectRoom
		if err := rows.Scan(&b.RoomID, &b.Role, &b.Kind); err != nil {
			return nil, fmt.Errorf("task: scan res project room: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// GetProjectUIDByRoom resolves the project bound to a Matrix room
// (res.project_rooms, room_id primary key = O(1) lookup). The room_id
// primary key admits at most one binding row per room, so an unbound
// room resolves to ("", nil): the project stays optional (A1).
func (s *Store) GetProjectUIDByRoom(ctx context.Context, roomID string) (string, error) {
	if s.Res == nil {
		return "", nil
	}
	var uid string
	err := s.Res.QueryRowContext(ctx, "SELECT project_uid FROM project_rooms WHERE room_id = ? AND invalidated_at IS NULL", roomID).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("task: resolve project by room %q: %w", roomID, err)
	}
	return uid, nil
}

// UpsertResProjectRoom writes one res.project_rooms binding (the C-side
// write API; SPEC-PROJECT-UID-CA v2). Despite the name it is NOT
// last-wins: room_id is the primary key, so a room already bound to any
// project fails with the driver's duplicate-entry error (the handler
// maps it to 409), and the DDL's UNIQUE uk_project_primary likewise
// denies a project's second primary room.
func (s *Store) UpsertResProjectRoom(ctx context.Context, projectUID, roomID, role string, isPrimary bool, roomKind string, a Actor) error {
	if s.Res == nil {
		return fmt.Errorf("task: bind res project room %q: the res schema pool is not configured", roomID)
	}
	primary := 0
	if isPrimary {
		primary = 1
	}
	now := s.now()
	tx, err := s.Res.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("task: bind res project room %q: %w", roomID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "INSERT INTO project_rooms (room_id, project_uid, role, is_primary, room_kind, bound_by, created_at) VALUES (?, ?, ?, ?, ?, 'api', ?)", roomID, projectUID, role, primary, projectRoomKind(roomKind), now); err != nil {
		return fmt.Errorf("task: bind res project room %q to project %q: %w", roomID, projectUID, err)
	}
	if err := auditRecordResource(ctx, tx, a, "project.bindRoom", projectUID, "", nil, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("task: bind res project room %q: %w", roomID, err)
	}
	return nil
}

// EnsureStandaloneProject returns the existing standalone project for one
// caller/team scope or creates it through the normal project-create path
// (owner_scope=global, metadata.standalone=true, no room). It is the only
// way for a task with no project context to still satisfy the mandatory
// project attribution rule: standalone is explicit, never a NULL row.
func (s *Store) EnsureStandaloneProject(ctx context.Context, a Actor, scope string) (*Project, error) {
	key := standaloneProjectKey(scope)
	var uid string
	err := s.DB.QueryRowContext(ctx, "SELECT project_uid FROM projects WHERE owner_scope = 'global' AND project_key = ? LIMIT 1", key).Scan(&uid)
	if err == nil {
		return s.GetProject(ctx, uid)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("task: standalone project lookup: %w", err)
	}
	p, cerr := s.CreateProject(ctx, &Project{
		UID:        NewID(),
		Key:        key,
		OwnerScope: "global",
		Name:       "Standalone tasks",
		Standalone: true,
		Metadata:   map[string]any{"standalone_scope": scope},
	}, a)
	if cerr == nil {
		return p, nil
	}
	// A concurrent first task can win the unique key between the lookup and
	// the insert; converge on the live row instead of surfacing a 500.
	if err := s.DB.QueryRowContext(ctx, "SELECT project_uid FROM projects WHERE owner_scope = 'global' AND project_key = ? LIMIT 1", key).Scan(&uid); err == nil {
		return s.GetProject(ctx, uid)
	}
	return nil, cerr
}

// standaloneProjectKey derives a stable, scope-local project key. The scope is
// a team uid/name or a caller principal; long values are hashed so the key
// stays well inside projects.project_key's width.
func standaloneProjectKey(scope string) string {
	scope = strings.ToLower(strings.TrimSpace(scope))
	var b strings.Builder
	for _, r := range scope {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	clean := strings.Trim(b.String(), "-")
	if clean == "" {
		clean = "default"
	}
	if len(clean) > 48 {
		sum := sha256.Sum256([]byte(scope))
		clean = clean[:32] + "-" + hex.EncodeToString(sum[:8])
	}
	return "standalone-" + clean
}

// DeleteResProjectRoom removes one room binding of the project. The bool
// reports whether a row matched (false = the room was not bound).
func (s *Store) DeleteResProjectRoom(ctx context.Context, projectUID, roomID string, a Actor) (bool, error) {
	if s.Res == nil {
		return false, fmt.Errorf("task: unbind res project room %q: the res schema pool is not configured", roomID)
	}
	now := s.now()
	tx, err := s.Res.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("task: unbind res project room %q: %w", roomID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, "DELETE FROM project_rooms WHERE room_id = ? AND project_uid = ?", roomID, projectUID)
	if err != nil {
		return false, fmt.Errorf("task: unbind res project room %q from project %q: %w", roomID, projectUID, err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if err := auditRecordResource(ctx, tx, a, "project.unbindRoom", projectUID, "", nil, now); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("task: unbind res project room %q: %w", roomID, err)
	}
	return n > 0, nil
}

// TaskProjectRoom is one task's origin-room binding (work.tasks.
// origin_room_id) under the project (L1 rooms endpoint).
type TaskProjectRoom struct {
	TaskID string
	Title  string
	RoomID string
}

// ListProjectTaskRooms reads the project's tasks that declare an origin room.
func (s *Store) ListProjectTaskRooms(ctx context.Context, uid string) ([]TaskProjectRoom, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT id, COALESCE(title, ''), COALESCE(origin_room_id, '') FROM tasks WHERE project_uid = ? AND origin_room_id IS NOT NULL AND origin_room_id <> ''", uid)
	if err != nil {
		return nil, fmt.Errorf("task: list project task rooms: %w", err)
	}
	defer rows.Close()
	out := make([]TaskProjectRoom, 0, 4)
	for rows.Next() {
		var t TaskProjectRoom
		if err := rows.Scan(&t.TaskID, &t.Title, &t.RoomID); err != nil {
			return nil, fmt.Errorf("task: scan project task room: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListProjects lists projects (optional owner/status filters).
func (s *Store) ListProjects(ctx context.Context, ownerScope, ownerTeamID, status string, limit int) ([]*Project, error) {
	q := "SELECT " + projectColumns + " FROM projects WHERE 1=1"
	args := []any{}
	if ownerScope != "" {
		q += " AND owner_scope = ?"
		args = append(args, ownerScope)
	}
	if ownerTeamID != "" {
		q += " AND owner_team_id = ?"
		args = append(args, ownerTeamID)
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	} else {
		// 12-13 §3.3: cancelled projects are hidden from the default list.
		q += " AND status <> 'cancelled'"
	}
	q += " ORDER BY updated_at DESC"
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	q += " LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list projects: %w", err)
	}
	defer rows.Close()
	var out []*Project
	for rows.Next() {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		if err := rows.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw); err != nil {
			return nil, err
		}
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		out = append(out, &p)
	}
	return out, rows.Err()
}

// ListProjectsForCaller lists projects visible to a caller through the
// work-schema ACL: direct project_members rows plus project_teams grants
// whose team identity matches the caller's team (uid or slug alias). The
// owner team is not an implicit filter or grant. System/admin callers keep
// the unfiltered list.
func (s *Store) ListProjectsForCaller(ctx context.Context, c Caller, ownerScope, ownerTeamID, status string, limit int) ([]*Project, error) {
	if c.IsAdmin() {
		return s.ListProjects(ctx, ownerScope, ownerTeamID, status, limit)
	}
	if c.ActorID == "" && strings.TrimSpace(c.TeamUID) == "" {
		return []*Project{}, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	teams := []string{}
	seenTeams := map[string]bool{}
	for _, ref := range c.teamRefs() {
		for _, team := range s.expandTeamRefs(ctx, ref) {
			if !seenTeams[team] {
				seenTeams[team] = true
				teams = append(teams, team)
			}
		}
	}
	q := "SELECT " + projectColumns + " FROM projects WHERE ("
	args := []any{}
	memberPrincipals := []string{c.ActorID}
	if c.IsExternal() && c.OwnerHumanID != "" {
		// An assistant external agent's project visibility follows the
		// signed owner: include the owner's direct project_members rows too
		// (the signed team set already carries the owner's team scope).
		memberPrincipals = append(memberPrincipals, c.OwnerHumanID)
	}
	if ids := s.expandHumanAliases(ctx, memberPrincipals); len(ids) > 0 {
		if len(ids) == 1 {
			q += "EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid = ?)"
		} else {
			q += "EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN (" + sqlPlaceholders(len(ids)) + "))"
		}
		for _, id := range ids {
			args = append(args, id)
		}
	}
	if len(teams) > 0 {
		if len(args) > 0 {
			q += " OR "
		}
		q += "EXISTS (SELECT 1 FROM project_teams t WHERE t.project_uid = projects.project_uid AND t.team_uid IN (" + sqlPlaceholders(len(teams)) + "))"
		for _, t := range teams {
			args = append(args, t)
		}
	}
	q += ")"
	if ownerScope != "" {
		q += " AND owner_scope = ?"
		args = append(args, ownerScope)
	}
	if ownerTeamID != "" {
		refs := s.expandTeamRefs(ctx, ownerTeamID)
		if len(refs) == 0 {
			refs = []string{ownerTeamID}
		}
		q += " AND owner_team_id IN (" + sqlPlaceholders(len(refs)) + ")"
		for _, t := range refs {
			args = append(args, t)
		}
	}
	if status != "" {
		q += " AND status = ?"
		args = append(args, status)
	} else {
		q += " AND status <> 'cancelled'"
	}
	q += " ORDER BY updated_at DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: list projects: %w", err)
	}
	defer rows.Close()
	out := []*Project{}
	for rows.Next() {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		if err := rows.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw); err != nil {
			return nil, err
		}
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		out = append(out, &p)
	}
	return out, rows.Err()
}

// sqlPlaceholders returns "?,?,..." for an IN list.
func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

// ProjectAction applies pause/resume/complete/cancel with version CAS.
// projectEventKind maps a project action to its notify catalog kind ,
// kernel/notify/notify.go eventKinds). cancel/replan have no writer yet.
var projectEventKind = map[string]string{
	"pause":    "project.pause",
	"resume":   "project.resume",
	"complete": "project.complete",
	"replan":   "project.replan",
}

func (s *Store) ProjectAction(ctx context.Context, uid, action, source string, expectedVersion int64, a Actor) (*Project, error) {
	if source == "" {
		source = "user"
	}
	now := s.now()
	var out *Project
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var p Project
		var raw, metaRaw []byte
		var cbType, cbID sql.NullString
		err := tx.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE project_uid = ? FOR UPDATE", uid).
			Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.Name, &p.Status, &cbType, &cbID, &raw, &p.Version, &p.CreatedAt, &p.UpdatedAt, &metaRaw)
		p.CreatedByType, p.CreatedByID = cbType.String, cbID.String
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return fmt.Errorf("task: project action read: %w", err)
		}
		if expectedVersion > 0 && p.Version != expectedVersion {
			return ErrVersionConflict
		}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &p.PauseSources)
		}
		unmarshalMetadata(metaRaw, &p.Metadata)
		sources := p.PauseSources
		status := p.Status
		// Terminal lifecycle fence: a settled project refuses the four
		// transition actions. Replan is an intent event without a lifecycle
		// change and stays allowed so the trace of a settled project remains
		// complete.
		if action != "replan" && projectSettled(status) {
			return fmt.Errorf("%w: project %s is %s", ErrProjectTerminal, uid, status)
		}
		switch action {
		case "pause":
			status = "paused"
			found := false
			for _, x := range sources {
				if x == source {
					found = true
				}
			}
			if !found {
				sources = append(sources, source)
			}
		case "resume":
			next := make([]string, 0, len(sources))
			for _, x := range sources {
				if x != source {
					next = append(next, x)
				}
			}
			sources = next
			if len(sources) > 0 {
				status = "paused"
			} else {
				status = "active"
			}
		case "replan":
			// Replan does not change the lifecycle state; it is an intent event
			// consumed by the notifier/Matrix adapter (project.replanned).
		case "complete":
			// Precondition contract (CLI "all tasks must be terminal"): the
			// project may only settle when every task has settled.
			if pending, err := s.nonTerminalTasks(ctx, tx, uid); err != nil {
				return err
			} else if len(pending) > 0 {
				return fmt.Errorf("%w: %s", ErrProjectTasksNotTerminal, strings.Join(pending, ", "))
			}
			status = "completed"
		case "cancel":
			status = "cancelled"
		default:
			return invalidRequest("task: project action must be pause|resume|replan|complete|cancel")
		}
		var rawOut any
		if len(sources) > 0 {
			enc, _ := json.Marshal(sources)
			rawOut = string(enc)
		}
		res, err := tx.ExecContext(ctx, `UPDATE projects SET status = ?, pause_sources_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ? AND version = ?`,
			status, rawOut, now, uid, p.Version)
		if err != nil {
			return fmt.Errorf("task: project action update: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrVersionConflict
		}
		// 16 section 10 L579/L580: the project lifecycle cascades onto the
		// workflow instances (project + per-team workstream) in the same
		// transaction; replan bumps the project instance version without a
		// lifecycle change; every action leaves a workflow_events row on
		// the project instance so the timeline stays traceable.
		if err := s.projectActionWorkflowCascade(ctx, tx, uid, action, status, sources, source, a, now); err != nil {
			return err
		}
		if err := recordProjectAudit(ctx, tx, uid, a, "project."+action, now); err != nil {
			return err
		}
		// Project lifecycle events feed the same transactional outbox as task
		// events so the notify publisher (and the Matrix adapter behind the
		// route table) sees pause/resume/complete without the controller
		// emitting a duplicate signal. `cancel` has no catalog entry .
		if kind, ok := projectEventKind[action]; ok {
			payload := map[string]any{"action": action, "status": status, "sources": sources, "source": source}
			if err := insertTaskOutboxRow(ctx, tx, uid, "", kind, payload, now); err != nil {
				return err
			}
		}
		p.Status, p.PauseSources, p.Version, p.UpdatedAt = status, sources, p.Version+1, now
		out = &p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// nonTerminalTasks lists the "id(status)" pairs of the project's tasks that
// have not settled yet (planned/prepared/assigned/in_progress/submitted).
func (s *Store) nonTerminalTasks(ctx context.Context, tx *sql.Tx, projectUID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id, status FROM tasks WHERE project_uid = ? AND status NOT IN ('completed','revision','blocked','cancelled') ORDER BY id", projectUID)
	if err != nil {
		return nil, fmt.Errorf("task: project complete task scan: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out = append(out, id+"("+status+")")
	}
	return out, rows.Err()
}

// projectTerminalGuardTx refuses task start inside a project whose
// lifecycle has settled (completed or cancelled); an unknown project row
// falls back to the task-level state machine.
func projectTerminalGuardTx(ctx context.Context, tx *sql.Tx, projectUID string) error {
	if projectUID == "" {
		return nil
	}
	var status string
	err := tx.QueryRowContext(ctx, "SELECT status FROM projects WHERE project_uid = ?", projectUID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task: project terminal check: %w", err)
	}
	if projectSettled(status) {
		return fmt.Errorf("%w: project %s is %s", ErrProjectTerminal, projectUID, status)
	}
	return nil
}

// projectActionWorkflowCascade applies the 16 section 10 L579/L580
// instance effects of a project action inside the caller's transaction:
// pause cascades to every project instance (project + workstream) while
// active; resume releases only its own source, so instances un-pause only
// when the last source leaves; complete/cancel settle the instances;
// replan bumps the project instance version (the consistency anchor)
// without a lifecycle change. A team pause source never cascades upward:
// no writer exists that turns a workstream pause into a project pause.
// Projects without a workflow instance have no cascade target; the audit
// and outbox rows remain the trace.
func (s *Store) projectActionWorkflowCascade(ctx context.Context, tx *sql.Tx, projectUID, action, newStatus string, sources []string, source string, a Actor, now time.Time) error {
	var instanceID string
	err := tx.QueryRowContext(ctx, "SELECT instance_id FROM workflow_instances WHERE project_uid = ? AND scope = 'project'", projectUID).Scan(&instanceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task: project action instance read: %w", err)
	}
	eventType := ""
	switch action {
	case "pause":
		eventType = "project_paused"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'paused', version = version + 1, updated_at = ? WHERE project_uid = ? AND status = 'active'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "resume":
		if len(sources) > 0 {
			return nil // other sources still hold the pause; nothing cascades
		}
		eventType = "project_resumed"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'active', version = version + 1, updated_at = ? WHERE project_uid = ? AND status = 'paused'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "complete":
		eventType = "project_completed"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'completed', version = version + 1, updated_at = ? WHERE project_uid = ? AND status IN ('active','paused')", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "cancel":
		eventType = "project_cancelled"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET status = 'cancelled', version = version + 1, updated_at = ? WHERE project_uid = ? AND status IN ('active','paused')", now, projectUID); err != nil {
			return fmt.Errorf("task: project action cascade: %w", err)
		}
	case "replan":
		eventType = "project_replanned"
		if _, err := tx.ExecContext(ctx, "UPDATE workflow_instances SET version = version + 1, updated_at = ? WHERE project_uid = ? AND scope = 'project'", now, projectUID); err != nil {
			return fmt.Errorf("task: project action instance version: %w", err)
		}
	}
	if eventType == "" {
		return nil
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) + 1 FROM workflow_events WHERE instance_id = ?", instanceID).Scan(&seq); err != nil {
		return fmt.Errorf("task: project action event seq: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{"action": action, "status": newStatus, "sources": sources, "source": source})
	if _, err := tx.ExecContext(ctx, "INSERT INTO workflow_events (event_id, project_uid, instance_id, seq, event_type, actor_type, actor_id, payload_json, source, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'live', ?)",
		NewID(), projectUID, instanceID, seq, eventType, nullStr(a.Type), nullStr(a.ID), string(payload), now); err != nil {
		return fmt.Errorf("task: project action event: %w", err)
	}
	return nil
}

// ReassignTask updates the assignee with version CAS; the state does not change.
func (s *Store) ReassignTask(ctx context.Context, id, assigneeType, assigneeID string, expectedVersion int64, a Actor) (*Task, error) {
	if externalActor(a) {
		return nil, ErrForbidden
	}
	if assigneeType == "" || assigneeID == "" {
		return nil, invalidRequest("task: reassign requires assignee_type and assignee_id")
	}
	t, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if expectedVersion > 0 && t.Version != expectedVersion {
		return nil, ErrVersionConflict
	}
	if IsTerminal(t.Status) {
		return nil, ErrTerminalTask
	}
	if err := s.checkAllowlist(ctx, t.ProjectUID, t.ExecutingTeamID, assigneeID); err != nil {
		return nil, err
	}
	now := s.now()
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE tasks SET assignee_type = ?, assignee_id = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?`,
			assigneeType, assigneeID, now, id, t.Version)
		if err != nil {
			return fmt.Errorf("task: reassign: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrVersionConflict
		}
		t.AssigneeType, t.AssigneeID = assigneeType, assigneeID
		if err := insertEvent(ctx, tx, t, t.Status, t.Status, "task.reassigned", ActionAssign, a, "", now); err != nil {
			return err
		}
		return auditRecord(ctx, tx, t, a, "task.reassign", now)
	})
	if err != nil {
		return nil, err
	}
	t.Version, t.UpdatedAt = t.Version+1, now
	return t, nil
}

// recordProjectAudit writes one project action audit row in tx.
func recordProjectAudit(ctx context.Context, tx *sql.Tx, uid string, a Actor, action string, now time.Time) error {
	return audit.Record(ctx, tx, audit.Event{
		RequestID: a.RequestID, ActorType: a.Type, ActorID: a.ID,
		OnBehalfOfType: a.OnBehalfOfType, OnBehalfOfID: a.OnBehalfOfID,
		ProjectUID: uid, Action: action, Decision: "allow",
		TokenJTI: a.TokenJTI, Client: a.Client,
	}, now)
}
