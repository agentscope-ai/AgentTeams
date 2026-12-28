package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ACLMember is one project-scoped principal.
type ACLMember struct {
	PrincipalUID string `json:"principal_uid"`
	Role         string `json:"role"`
}

// ACLTeam is one participating team and its workspace access mode.
type ACLTeam struct {
	TeamUID        string `json:"team_uid"`
	AccessMode     string `json:"access_mode"`
	WorkspaceScope string `json:"workspace_scope,omitempty"`
}

// ProjectACLDetail is the control-plane view of one project ACL.
type ProjectACLDetail struct {
	ProjectUID  string      `json:"project_uid"`
	OwnerType   string      `json:"owner_type,omitempty"`
	OwnerID     string      `json:"owner_id,omitempty"`
	OwnerTeamID string      `json:"owner_team_id,omitempty"`
	ACLVersion  int64       `json:"acl_version"`
	Members     []ACLMember `json:"members"`
	Teams       []ACLTeam   `json:"teams"`
}

// ACLUpdate replaces the project-scoped members and teams.
type ACLUpdate struct {
	OwnerTeamID *string     `json:"owner_team_id,omitempty"`
	Members     []ACLMember `json:"members"`
	Teams       []ACLTeam   `json:"teams"`
}

// ErrInvalidACL marks an invalid role or access mode.
var ErrInvalidACL = errors.New("task: invalid project acl")

// ErrACLPreconditionFailed marks a stale If-Match on an ACL replacement or action.
var ErrACLPreconditionFailed = errors.New("task: acl precondition failed")

// ErrACLNotAdmin marks an ACL replacement by a project member whose
// effective role is below admin.
var ErrACLNotAdmin = errors.New("task: not project admin")

// ErrOwnerMustBeHuman marks an ACL owner principal that is absent from the
// resources Human projection.
var ErrOwnerMustBeHuman = errors.New("task: project owner must be a human")

// ErrACLCannotManagePeerAdmin marks an admin attempt to change or remove an
// existing owner/admin row, or to add an owner.
var ErrACLCannotManagePeerAdmin = errors.New("task: cannot manage peer admin")

// ErrACLLastOwner marks a replacement that would remove the project's only
// owner.
var ErrACLLastOwner = errors.New("task: last owner")

// ErrOwnerTransferRequired marks an owner attempting to leave without first
// transferring ownership.
var ErrOwnerTransferRequired = errors.New("task: owner transfer required")

// ErrTeamRoleForbidden marks an attempt to give a team a project role; teams
// only carry workspace_scope and access_mode.
var ErrTeamRoleForbidden = errors.New("task: team role forbidden")

func validACLRole(role string) bool { return canonicalRole(role) != "" }

func validAccessMode(mode string) bool { return mode == "rw" || mode == "ro" }

// GetProjectACLDetail reads the ACL control-plane view.
func (s *Store) GetProjectACLDetail(ctx context.Context, projectUID string) (*ProjectACLDetail, error) {
	d := &ProjectACLDetail{ProjectUID: projectUID, Members: []ACLMember{}, Teams: []ACLTeam{}}
	var ownerType, ownerID, ownerTeam sql.NullString
	err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,''), acl_version FROM projects WHERE project_uid = ?", projectUID).
		Scan(&ownerType, &ownerID, &ownerTeam, &d.ACLVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: get project acl: %w", err)
	}
	d.OwnerType, d.OwnerID, d.OwnerTeamID = ownerType.String, ownerID.String, ownerTeam.String
	rows, err := s.DB.QueryContext(ctx, "SELECT principal_uid, role FROM project_members WHERE project_uid = ? ORDER BY principal_uid", projectUID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m ACLMember
		if err := rows.Scan(&m.PrincipalUID, &m.Role); err != nil {
			rows.Close()
			return nil, err
		}
		if canonical := canonicalRole(m.Role); canonical != "" {
			m.Role = canonical
		}
		d.Members = append(d.Members, m)
	}
	rows.Close()
	// The work.project_members owner row is the ACL authority; the legacy
	// projects.owner_* columns are only a fallback when no owner row exists
	// yet (pre-backfill). Deriving the view from the authority keeps the
	// control plane honest after a legacy backfill.
	for _, m := range d.Members {
		if m.Role == "owner" {
			d.OwnerType, d.OwnerID = "human", m.PrincipalUID
			break
		}
	}
	rows, err = s.DB.QueryContext(ctx, "SELECT team_uid, access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ? ORDER BY team_uid", projectUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t ACLTeam
		if err := rows.Scan(&t.TeamUID, &t.AccessMode, &t.WorkspaceScope); err != nil {
			return nil, err
		}
		d.Teams = append(d.Teams, t)
	}
	return d, rows.Err()
}

// aclCanonicalView renders one ACL view as deterministic JSON: owner fields
// plus members/teams sorted by their natural keys so list order never changes
// the validator.
func aclCanonicalView(ownerType, ownerID, ownerTeamID string, members []ACLMember, teams []ACLTeam) string {
	ms := append([]ACLMember{}, members...)
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].PrincipalUID != ms[j].PrincipalUID {
			return ms[i].PrincipalUID < ms[j].PrincipalUID
		}
		return ms[i].Role < ms[j].Role
	})
	ts := append([]ACLTeam{}, teams...)
	sort.Slice(ts, func(i, j int) bool {
		if ts[i].TeamUID != ts[j].TeamUID {
			return ts[i].TeamUID < ts[j].TeamUID
		}
		if ts[i].AccessMode != ts[j].AccessMode {
			return ts[i].AccessMode < ts[j].AccessMode
		}
		return ts[i].WorkspaceScope < ts[j].WorkspaceScope
	})
	raw, _ := json.Marshal(struct {
		OwnerType   string      `json:"owner_type"`
		OwnerID     string      `json:"owner_id"`
		OwnerTeamID string      `json:"owner_team_id"`
		Members     []ACLMember `json:"members"`
		Teams       []ACLTeam   `json:"teams"`
	}{ownerType, ownerID, ownerTeamID, ms, ts})
	return string(raw)
}

// ACLETag returns the design ACL validator: acl-<acl_version>. The version
// bumps on every accepted ACL replacement, while a no-op leaves it unchanged.
func (d *ProjectACLDetail) ACLETag() string {
	return "acl-" + strconv.FormatInt(d.ACLVersion, 10)
}

func normalizeACLETag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	return strings.Trim(v, `"`)
}

func aclETagMatches(header, current string) bool {
	if strings.TrimSpace(header) == "*" {
		return true
	}
	return normalizeACLETag(header) == normalizeACLETag(current)
}

// aclRequestMatches reports whether upd describes exactly the current ACL
// view. A matched request is a no-op: it must not bump acl_version or append
// an audit row.
func aclRequestMatches(before *ProjectACLDetail, upd ACLUpdate) bool {
	ownerTeamID := before.OwnerTeamID
	if upd.OwnerTeamID != nil {
		ownerTeamID = *upd.OwnerTeamID
	}
	return aclCanonicalView(before.OwnerType, before.OwnerID, ownerTeamID, upd.Members, upd.Teams) ==
		aclCanonicalView(before.OwnerType, before.OwnerID, before.OwnerTeamID, before.Members, before.Teams)
}

// ReplaceProjectACL replaces members/teams atomically, bumps acl_version and
// appends project_acl_audit rows with before/after snapshots. The caller's
// effective role is re-derived from the locked ACL rows: non-members are
// hidden, members below admin are refused, an admin cannot change existing
// owner/admin rows or add an owner, and a project that already has an owner
// must keep one. A resulting ACL owner is mirrored into
// projects.owner_type/owner_id in the same transaction; an ownerless legacy
// project keeps its existing project-row values.
func (s *Store) ReplaceProjectACL(ctx context.Context, projectUID string, upd ACLUpdate, a Actor, c Caller, expectedETag string) (*ProjectACLDetail, error) {
	if err := normalizeACLUpdate(&upd); err != nil {
		return nil, err
	}
	if err := s.validateACLOwnerHuman(ctx, upd); err != nil {
		return nil, err
	}
	now := s.now()
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		before, err := loadLockedProjectACL(ctx, tx, projectUID)
		if err != nil {
			return err
		}
		role := aclRoleForDetail(before, c)
		if err := authorizeACLManager(role); err != nil {
			return err
		}
		if err := guardProjectACLReplacement(before, upd, role); err != nil {
			return err
		}
		if strings.TrimSpace(expectedETag) != "" && !aclETagMatches(expectedETag, before.ACLETag()) {
			return ErrACLPreconditionFailed
		}
		if aclRequestMatches(before, upd) {
			return nil
		}
		return applyProjectACLUpdateTx(ctx, tx, projectUID, upd, before, a, "acl.update", now)
	})
	if err != nil {
		return nil, err
	}
	return s.GetProjectACLDetail(ctx, projectUID)
}

// validateACLOwnerHuman enforces the design rule that a project owner is a
// Human principal. The resources projection is the only authoritative link
// between a Human CR, its username and its stable human_uid. Stores without a
// resources pool (single-schema unit tests) keep the historical behavior.
func (s *Store) validateACLOwnerHuman(ctx context.Context, upd ACLUpdate) error {
	return s.validateHumanPrincipal(ctx, strings.TrimSpace(aclOwnerUID(upd.Members)))
}

// validateHumanPrincipal reports whether id resolves to a live Human in the
// resources projection. A nil resources pool (DB-free unit tests) keeps the
// historical no-op behavior; production handlers always have one.
func (s *Store) validateHumanPrincipal(ctx context.Context, id string) error {
	id = strings.TrimSpace(id)
	if id == "" || s.Res == nil {
		return nil
	}
	var uid, username sql.NullString
	err := s.Res.QueryRowContext(ctx,
		`SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid
		  WHERE d.human_uid IS NULL AND (h.username = ? OR h.human_uid = ?) LIMIT 1`,
		id, id).Scan(&uid, &username)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOwnerMustBeHuman
	}
	if err != nil {
		return fmt.Errorf("task: validate human principal %q: %w", id, err)
	}
	return nil
}

// normalizeACLUpdate canonicalizes member roles and validates both ACL lists.
func normalizeACLUpdate(upd *ACLUpdate) error {
	owners := 0
	for i := range upd.Members {
		role := canonicalRole(upd.Members[i].Role)
		if strings.TrimSpace(upd.Members[i].PrincipalUID) == "" || role == "" {
			return fmt.Errorf("%w: member role %q", ErrInvalidACL, upd.Members[i].Role)
		}
		upd.Members[i].Role = role
		if role == "owner" {
			owners++
		}
	}
	if owners > 1 {
		return fmt.Errorf("%w: at most one owner is allowed", ErrInvalidACL)
	}
	for _, tm := range upd.Teams {
		if strings.TrimSpace(tm.TeamUID) == "" || !validAccessMode(tm.AccessMode) {
			return fmt.Errorf("%w: team access mode %q", ErrInvalidACL, tm.AccessMode)
		}
	}
	return nil
}

// loadLockedProjectACL locks the project row and loads its current ACL lists.
func loadLockedProjectACL(ctx context.Context, tx *sql.Tx, projectUID string) (*ProjectACLDetail, error) {
	var before ProjectACLDetail
	var ownerType, ownerID, ownerTeam sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,''), acl_version FROM projects WHERE project_uid = ? FOR UPDATE", projectUID).
		Scan(&ownerType, &ownerID, &ownerTeam, &before.ACLVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, err
	}
	before.ProjectUID = projectUID
	before.OwnerType, before.OwnerID, before.OwnerTeamID = ownerType.String, ownerID.String, ownerTeam.String
	if err := loadACLLists(ctx, tx, projectUID, &before); err != nil {
		return nil, err
	}
	return &before, nil
}

func authorizeACLManager(role string) error {
	switch role {
	case "system", "owner", "admin":
		return nil
	case "none":
		return ErrACLHidden
	default:
		return ErrACLNotAdmin
	}
}

// applyProjectACLUpdateTx writes a normalized replacement, mirrors the owner
// into projects.owner_type/owner_id, bumps acl_version and appends the audit
// snapshot.
func applyProjectACLUpdateTx(ctx context.Context, tx *sql.Tx, projectUID string, upd ACLUpdate, before *ProjectACLDetail, a Actor, auditAction string, now time.Time) error {
	if upd.OwnerTeamID != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET owner_team_id = ?, updated_at = ? WHERE project_uid = ?", nullStr(*upd.OwnerTeamID), now, projectUID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_members WHERE project_uid = ?", projectUID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM project_teams WHERE project_uid = ?", projectUID); err != nil {
		return err
	}
	for _, m := range upd.Members {
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)", projectUID, m.PrincipalUID, m.Role, now, now); err != nil {
			return fmt.Errorf("task: acl member %q: %w", m.PrincipalUID, err)
		}
	}
	for _, tm := range upd.Teams {
		if _, err := tx.ExecContext(ctx, "INSERT INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?)", projectUID, tm.TeamUID, nullStr(tm.WorkspaceScope), tm.AccessMode, now, now); err != nil {
			return fmt.Errorf("task: acl team %q: %w", tm.TeamUID, err)
		}
	}
	newOwner := aclOwnerUID(upd.Members)
	if newOwner != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ?", newOwner, now, projectUID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET acl_version = acl_version + 1, updated_at = ? WHERE project_uid = ?", now, projectUID); err != nil {
		return err
	}
	after := ProjectACLDetail{ProjectUID: projectUID, OwnerType: before.OwnerType, OwnerID: before.OwnerID, OwnerTeamID: before.OwnerTeamID, ACLVersion: before.ACLVersion + 1}
	if newOwner != "" {
		after.OwnerType, after.OwnerID = "human", newOwner
	}
	if upd.OwnerTeamID != nil {
		after.OwnerTeamID = *upd.OwnerTeamID
	}
	if err := loadACLLists(ctx, tx, projectUID, &after); err != nil {
		return err
	}
	return insertProjectACLAuditRowTx(ctx, tx, projectUID, a, auditAction, "project", projectUID, before, after, now)
}

// aclRoleForDetail resolves the caller's effective role from an ACL snapshot
// loaded under the replacement transaction lock.
func aclRoleForDetail(d *ProjectACLDetail, c Caller) string {
	acl := &ProjectACL{
		ProjectUID:  d.ProjectUID,
		OwnerType:   d.OwnerType,
		OwnerID:     d.OwnerID,
		OwnerTeamID: d.OwnerTeamID,
		Members:     make(map[string]string, len(d.Members)),
		Teams:       make(map[string]string, len(d.Teams)),
	}
	for _, m := range d.Members {
		acl.Members[m.PrincipalUID] = m.Role
	}
	for _, t := range d.Teams {
		acl.Teams[t.TeamUID] = t.AccessMode
	}
	return EffectiveRole(acl, c)
}

func aclOwnerCount(members []ACLMember) int {
	n := 0
	for _, m := range members {
		if canonicalRole(m.Role) == "owner" {
			n++
		}
	}
	return n
}

func aclOwnerUID(members []ACLMember) string {
	for _, m := range members {
		if canonicalRole(m.Role) == "owner" {
			return m.PrincipalUID
		}
	}
	return ""
}

// guardProjectACLReplacement enforces the owner/admin invariants against the
// locked pre-change rows.
func guardProjectACLReplacement(before *ProjectACLDetail, upd ACLUpdate, callerRole string) error {
	return guardProjectACLReplacementWithSelfLeave(before, upd, callerRole, "")
}

// guardProjectACLReplacementWithSelfLeave is the replacement guard with an
// explicit exception for a direct admin removing their own row via /leave.
func guardProjectACLReplacementWithSelfLeave(before *ProjectACLDetail, upd ACLUpdate, callerRole, selfLeave string) error {
	if callerRole == "admin" {
		oldRoles := make(map[string]string, len(before.Members))
		for _, m := range before.Members {
			oldRoles[m.PrincipalUID] = canonicalRole(m.Role)
		}
		newRoles := make(map[string]string, len(upd.Members))
		for _, m := range upd.Members {
			role := canonicalRole(m.Role)
			newRoles[m.PrincipalUID] = role
			if role == "owner" && oldRoles[m.PrincipalUID] != "owner" {
				return fmt.Errorf("%w: admin cannot add or promote an owner", ErrACLCannotManagePeerAdmin)
			}
		}
		for _, m := range before.Members {
			role := canonicalRole(m.Role)
			if role != "owner" && role != "admin" {
				continue
			}
			if role == "admin" && selfLeave != "" && m.PrincipalUID == selfLeave {
				continue
			}
			if newRoles[m.PrincipalUID] != role {
				return fmt.Errorf("%w: admin cannot change an existing %s", ErrACLCannotManagePeerAdmin, role)
			}
		}
	}
	if aclOwnerCount(before.Members) > 0 && aclOwnerCount(upd.Members) == 0 {
		return fmt.Errorf("%w: an existing project must keep one owner", ErrACLLastOwner)
	}
	return nil
}

// insertProjectACLAuditRowTx appends one project_acl_audit row with the
// canonical before/after JSON snapshots. Every ACL write (create seed,
// replace, legacy backfill) goes through this one visitor.
func insertProjectACLAuditRowTx(ctx context.Context, tx *sql.Tx, projectUID string, a Actor, action, targetType, targetID string, before, after any, now time.Time) error {
	beforeRaw, _ := json.Marshal(before)
	afterRaw, _ := json.Marshal(after)
	_, err := tx.ExecContext(ctx, "INSERT INTO project_acl_audit (project_uid, actor_type, actor_id, action, target_type, target_id, before_json, after_json, request_id, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		projectUID, a.ActorTypeOrSystem(), a.ID, action, targetType, targetID, string(beforeRaw), string(afterRaw), nullStr(a.RequestID), now)
	if err != nil {
		return fmt.Errorf("task: acl audit: %w", err)
	}
	return nil
}

func loadACLLists(ctx context.Context, tx *sql.Tx, projectUID string, d *ProjectACLDetail) error {
	rows, err := tx.QueryContext(ctx, "SELECT principal_uid, role FROM project_members WHERE project_uid = ?", projectUID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var m ACLMember
		if err := rows.Scan(&m.PrincipalUID, &m.Role); err != nil {
			rows.Close()
			return err
		}
		if canonical := canonicalRole(m.Role); canonical != "" {
			m.Role = canonical
		}
		d.Members = append(d.Members, m)
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, "SELECT team_uid, access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ?", projectUID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t ACLTeam
		if err := rows.Scan(&t.TeamUID, &t.AccessMode, &t.WorkspaceScope); err != nil {
			return err
		}
		d.Teams = append(d.Teams, t)
	}
	return rows.Err()
}

// ActorTypeOrSystem defaults the audit actor type.
func (a Actor) ActorTypeOrSystem() string {
	if a.Type != "" {
		return a.Type
	}
	return "system"
}

// AuthorizeAdmin requires project-admin access (owner/admin/system). A
// non-member is hidden; a weaker member is refused with ErrACLNotAdmin.
func (e *ACLEvaluator) AuthorizeAdmin(ctx context.Context, projectUID string, c Caller) error {
	if c.IsAdmin() {
		return nil
	}
	acl, err := e.Store.LoadProjectACL(ctx, projectUID)
	if errors.Is(err, ErrProjectNotFound) {
		return ErrProjectNotFound
	}
	if err != nil {
		return err
	}
	switch EffectiveRole(acl, c) {
	case "owner", "admin":
		return nil
	case "none":
		return ErrACLHidden
	default:
		return ErrACLNotAdmin
	}
}

func (h *Handler) getProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if err := h.authorizeProject(r.Context(), r, uid, false); err != nil {
		writeTaskError(w, err)
		return
	}
	d, err := h.Store.GetProjectACLDetail(r.Context(), uid)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", d.ACLETag())
	writeJSON(w, http.StatusOK, d)
}

func (h *Handler) putProjectACL(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeAdmin(r.Context(), uid, CallerFromRequest(r)); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	var body ACLUpdate
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	d, err := h.Store.ReplaceProjectACL(r.Context(), uid, body, actorOf(r), CallerFromRequest(r), strings.TrimSpace(r.Header.Get("If-Match")))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	w.Header().Set("ETag", d.ACLETag())
	writeJSON(w, http.StatusOK, d)
}
