package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

// Access is the resolved project access level for one caller.
type Access int

const (
	AccessNone Access = iota
	AccessRead
	AccessWrite
	AccessAdmin
)

func (a Access) String() string {
	switch a {
	case AccessRead:
		return "read"
	case AccessWrite:
		return "write"
	case AccessAdmin:
		return "admin"
	default:
		return "none"
	}
}

// ErrForbidden marks a denied project ACL decision.
var ErrForbidden = errors.New("task: forbidden")

// Caller is the authenticated principal carried by the internal claims.
type Caller struct {
	ActorType    string
	ActorID      string
	OnBehalfOfID string
	TeamUID      string
	ProjectUID   string
}

// CallerFromRequest extracts the caller from the verified claims headers.
func CallerFromRequest(r *http.Request) Caller {
	return Caller{
		ActorType:    r.Header.Get("X-Atf-Actor-Type"),
		ActorID:      r.Header.Get("X-Atf-Actor"),
		OnBehalfOfID: r.Header.Get("X-Atf-On-Behalf-Of"),
		TeamUID:      r.Header.Get("X-Atf-Team"),
		ProjectUID:   r.Header.Get("X-Atf-Project"),
	}
}

// IsAdmin reports the controller's system actor (admin) or an internal
// service call.
func (c Caller) IsAdmin() bool { return c.ActorType == "system" }

// ACLEvaluator is the single project ACL decision point in the service.
type ACLEvaluator struct {
	Store *Store
}

// NewACLEvaluator returns an evaluator backed by the work schema.
func NewACLEvaluator(s *Store) *ACLEvaluator { return &ACLEvaluator{Store: s} }

// ProjectACL is the loaded ACL state of one project.
type ProjectACL struct {
	ProjectUID string
	// OwnerScope is the project row's owner_scope column (team|cross_team|global).
	// Global-scope rows are standalone containers: task access there follows
	// the task's own scope fields instead of project ACL rows.
	OwnerScope  string
	OwnerType   string
	OwnerID     string
	OwnerTeamID string
	Members     map[string]string // principal -> role
	Teams       map[string]string // team_uid -> access_mode
}

// LoadProjectACL reads the project ACL tables.
func (s *Store) LoadProjectACL(ctx context.Context, projectUID string) (*ProjectACL, error) {
	acl := &ProjectACL{ProjectUID: projectUID, Members: map[string]string{}, Teams: map[string]string{}}
	var ownerScope, ownerType, ownerID, ownerTeam sql.NullString
	err := s.DB.QueryRowContext(ctx, "SELECT COALESCE(owner_scope,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(owner_team_id,'') FROM projects WHERE project_uid = ?", projectUID).
		Scan(&ownerScope, &ownerType, &ownerID, &ownerTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("task: load project acl: %w", err)
	}
	acl.OwnerScope, acl.OwnerType, acl.OwnerID, acl.OwnerTeamID = ownerScope.String, ownerType.String, ownerID.String, ownerTeam.String
	rows, err := s.DB.QueryContext(ctx, "SELECT principal_uid, role FROM project_members WHERE project_uid = ?", projectUID)
	if err != nil {
		return nil, fmt.Errorf("task: load project members: %w", err)
	}
	for rows.Next() {
		var p, role string
		if err := rows.Scan(&p, &role); err != nil {
			rows.Close()
			return nil, err
		}
		acl.Members[p] = role
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.QueryContext(ctx, "SELECT team_uid, access_mode FROM project_teams WHERE project_uid = ?", projectUID)
	if err != nil {
		return nil, fmt.Errorf("task: load project teams: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t, mode string
		if err := rows.Scan(&t, &mode); err != nil {
			return nil, err
		}
		acl.Teams[t] = mode
	}
	return acl, rows.Err()
}

func roleAccess(role string) Access {
	switch role {
	case "owner", "admin":
		return AccessAdmin
	case "reviewer", "member":
		return AccessWrite
	case "viewer", "read":
		return AccessRead
	default:
		return AccessNone
	}
}

func teamAccess(mode string) Access {
	switch mode {
	case "rw", "write":
		return AccessWrite
	case "ro", "read":
		return AccessRead
	default:
		return AccessNone
	}
}

func maxAccess(a, b Access) Access {
	if b > a {
		return b
	}
	return a
}

// Evaluate resolves the caller's access to the given ACL.
func Evaluate(acl *ProjectACL, c Caller) Access {
	if c.IsAdmin() {
		return AccessAdmin
	}
	best := AccessNone
	if c.TeamUID != "" && acl.OwnerTeamID != "" && c.TeamUID == acl.OwnerTeamID {
		best = maxAccess(best, AccessAdmin)
	}
	if acl.OwnerID != "" && (acl.OwnerID == c.ActorID || acl.OwnerID == c.OnBehalfOfID) {
		best = maxAccess(best, AccessAdmin)
	}
	for _, principal := range []string{c.ActorID, c.OnBehalfOfID} {
		if principal == "" {
			continue
		}
		if role, ok := acl.Members[principal]; ok {
			best = maxAccess(best, roleAccess(role))
		}
	}
	if c.TeamUID != "" {
		if mode, ok := acl.Teams[c.TeamUID]; ok {
			best = maxAccess(best, teamAccess(mode))
		}
	}
	return best
}

// AuthorizeTask resolves access to a task: project tasks go through the
// project ACL; project-less (scope) tasks resolve on their own scope
// (A1, 13/30 §3). A denied scope task is hidden (ErrNotFound → 404) so
// existence is not leaked to strangers.
// AuthorizeTask resolves access to one task. Tasks inside a team-scoped
// project follow the project ACL. Tasks inside a global-scope (standalone
// container) project are project-less by design - the container row is a
// storage detail of the create contract - so their access follows the
// task's own scope fields (A1 semantics); a denial hides the task (404).
func (e *ACLEvaluator) AuthorizeTask(ctx context.Context, t *Task, c Caller, write bool) error {
	if t.ProjectUID != "" {
		acl, err := e.Store.LoadProjectACL(ctx, t.ProjectUID)
		if err != nil {
			return err
		}
		if acl.OwnerScope != "global" {
			return e.authorizeACL(acl, c, write)
		}
		// Global-scope container: fall through to the scope decision below.
	}
	need := AccessRead
	if write {
		need = AccessWrite
	}
	if EvaluateScope(t, c) < need {
		return ErrNotFound
	}
	return nil
}

// authorizeACL applies the loaded project ACL rows to the caller.
func (e *ACLEvaluator) authorizeACL(acl *ProjectACL, c Caller, write bool) error {
	got := Evaluate(acl, c)
	need := AccessRead
	if write {
		need = AccessWrite
	}
	if got < need {
		return ErrForbidden
	}
	return nil
}

// EvaluateScope resolves the caller's access level on a project-less task.
// The creator keeps full control; a team scope opens to the task's team;
// an agent scope stays with the agent; a principal scope is creator-only,
// except that a row materialized by the system (creator = system actor)
// with a dispatch team (team_id) opens to that team's members .
func EvaluateScope(t *Task, c Caller) Access {
	if c.IsAdmin() {
		return AccessAdmin
	}
	if t.CreatorID != "" && (t.CreatorID == c.ActorID || t.CreatorID == c.OnBehalfOfID) {
		return AccessAdmin
	}
	switch t.ScopeType {
	case ScopeAgent:
		if t.ScopeID != "" && (t.ScopeID == c.ActorID || t.ScopeID == c.OnBehalfOfID) {
			return AccessAdmin
		}
	case ScopeTeam:
		teamID := t.TeamID
		if teamID == "" {
			teamID = t.ScopeID
		}
		if teamID != "" && c.TeamUID == teamID {
			return AccessWrite
		}
	case ScopePrincipal:
		// System-materialized row: the scope_id is the system actor, so the
		// dispatch team is the effective access boundary for team members.
		if t.TeamID != "" && c.TeamUID != "" && c.TeamUID == t.TeamID {
			return AccessWrite
		}
	}
	return AccessNone
}

// Authorize returns nil when the caller has at least the required access.
func (e *ACLEvaluator) Authorize(ctx context.Context, projectUID string, c Caller, write bool) error {
	if projectUID == "" {
		return ErrForbidden
	}
	acl, err := e.Store.LoadProjectACL(ctx, projectUID)
	if errors.Is(err, ErrProjectNotFound) {
		// Unknown project: authorization stays closed, and the handlers
		// surface 404 not_found (writeTaskError maps ErrProjectNotFound);
		// a denied read of an existing project stays 403 forbidden.
		return ErrProjectNotFound
	}
	if err != nil {
		return err
	}
	return e.authorizeACL(acl, c, write)
}

// AuthorizeCreateProject enforces the creation rule (F1, user ruling
// 2026-11-21): admins may create anywhere; a Manager (trusted coordinator)
// may create even without a team; a team leader may create for their own
// team (or with no owner team, defaulting to the caller's team); any actor
// may create for the team they belong to. A worker without a team cannot
// create.
func (e *ACLEvaluator) AuthorizeCreateProject(c Caller, ownerTeamID string) error {
	if c.IsAdmin() {
		return nil
	}
	// F1: a Manager is a trusted coordinator and may create projects even
	// without a team (standalone Manager, TeamUID="").
	if c.ActorType == "manager" {
		return nil
	}
	// F1: a team leader may create projects for their own team, or with no
	// owner team specified (ownerTeamID="" defaults to the caller's team).
	if c.ActorType == "team-leader" && c.TeamUID != "" &&
		(ownerTeamID == "" || ownerTeamID == c.TeamUID) {
		return nil
	}
	// Compatibility: any actor may create for the team they belong to.
	if ownerTeamID != "" && c.TeamUID != "" && ownerTeamID == c.TeamUID {
		return nil
	}
	return ErrForbidden
}

// authorizeTask loads the task's project and evaluates write/read access.
func (h *Handler) authorizeTask(ctx context.Context, r *http.Request, taskID string, write bool) error {
	if h.ACL == nil {
		return nil
	}
	t, err := h.Store.Get(ctx, taskID)
	if err != nil {
		return err
	}
	return h.ACL.AuthorizeTask(ctx, t, CallerFromRequest(r), write)
}

// authorizeProject evaluates access to a project id from the path.
func (h *Handler) authorizeProject(ctx context.Context, r *http.Request, projectUID string, write bool) error {
	if h.ACL == nil {
		return nil
	}
	return h.ACL.Authorize(ctx, projectUID, CallerFromRequest(r), write)
}
