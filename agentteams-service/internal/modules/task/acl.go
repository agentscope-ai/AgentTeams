package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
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

// ErrForbidden marks a denied project ACL decision for a known member whose
// role is too weak for the requested write.
var ErrForbidden = errors.New("task: forbidden")

// ErrACLHidden marks a read/write denied because the caller is not a
// member (or the task is outside its scope): the public response is the
// same 404 as a missing resource, but the internal service adds
// X-Atf-ACL-Hidden: 1 so the controller never treats an ACL-hidden project
// as "not yet imported" and falls back to legacy storage (which would
// re-expose it).
var ErrACLHidden = errors.New("task: acl hidden")

// Caller is the authenticated principal carried by the internal claims.
type Caller struct {
	ActorType    string
	ActorID      string
	OnBehalfOfID string
	TeamUID      string
	Teams        []string
	ProjectUID   string
}

// CallerFromRequest extracts the caller from the verified claims headers.
func CallerFromRequest(r *http.Request) Caller {
	raw := r.Header.Get("X-Atf-Team")
	teams := splitTeamRefs(raw)
	teamUID := strings.TrimSpace(raw)
	if len(teams) > 0 {
		teamUID = teams[0]
	}
	return Caller{
		ActorType:    r.Header.Get("X-Atf-Actor-Type"),
		ActorID:      r.Header.Get("X-Atf-Actor"),
		OnBehalfOfID: r.Header.Get("X-Atf-On-Behalf-Of"),
		TeamUID:      teamUID,
		Teams:        teams,
		ProjectUID:   r.Header.Get("X-Atf-Project"),
	}
}

// splitTeamRefs parses the gateway's comma-separated team claim. A single
// team remains the common case; multi-team L2 humans carry their full
// accessibleTeams set so project ACLs can take the highest team mode.
func splitTeamRefs(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" || seen[part] {
			continue
		}
		seen[part] = true
		out = append(out, part)
	}
	return out
}

// teamRefs returns the caller's team identities, accepting both the parsed
// multi-team claim and callers constructed with a single TeamUID in tests.
func (c Caller) teamRefs() []string {
	if len(c.Teams) > 0 {
		return c.Teams
	}
	return splitTeamRefs(c.TeamUID)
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
	Members     map[string]string // human principal -> canonical role
	// Teams is keyed by the stored team_uid and, when resources is
	// reachable, also by its team_slug alias. Controller claims carry the
	// CR name/slug while the ACL authority stores the immutable team_uid;
	// expanding both keys is what makes the grant lookup work for either
	// identity form.
	Teams map[string]string // team_uid or team_slug -> access_mode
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.expandTeamAliases(ctx, acl)
	s.expandMemberAliases(ctx, acl)
	return acl, nil
}

// expandTeamAliases adds the team_slug aliases of every stored team_uid
// (and the uid aliases of any legacy slug-keyed row) from the resources
// projection. A missing resources pool or an unknown team leaves the
// stored key untouched; ACL evaluation never invents a grant.
func (s *Store) expandTeamAliases(ctx context.Context, acl *ProjectACL) {
	if s.Res == nil || len(acl.Teams) == 0 {
		return
	}
	keys := make([]string, 0, len(acl.Teams))
	for k := range acl.Teams {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		var uid, slug sql.NullString
		err := s.Res.QueryRowContext(ctx,
			"SELECT team_uid, team_slug FROM teams WHERE team_uid = ? OR team_slug = ? LIMIT 1",
			key, key).Scan(&uid, &slug)
		if err != nil {
			continue
		}
		if uid.String != "" {
			if _, ok := acl.Teams[uid.String]; !ok {
				acl.Teams[uid.String] = acl.Teams[key]
			}
		}
		if slug.String != "" {
			if _, ok := acl.Teams[slug.String]; !ok {
				acl.Teams[slug.String] = acl.Teams[key]
			}
		}
	}
}

// expandHumanAliases returns each identity plus its resources Human
// username/human_uid counterpart. Controller claims carry the Human CR name
// while direct ACL rows may carry the stable human_uid; project list queries
// need the same alias expansion as ACL loads.
func (s *Store) expandHumanAliases(ctx context.Context, ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range ids {
		add(id)
	}
	if s.Res == nil {
		return out
	}
	for _, id := range append([]string{}, out...) {
		var uid, username sql.NullString
		err := s.Res.QueryRowContext(ctx,
			"SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1",
			id, id).Scan(&uid, &username)
		if err != nil {
			continue
		}
		add(uid.String)
		add(username.String)
	}
	return out
}

// expandMemberAliases adds the username/human_uid counterpart of each direct
// human member from the resources projection. Controller claims carry the
// Human CR name while legacy rows may carry the stable human_uid; the
// projection is the link between the two. A missing rows pool or an
// unresolvable member leaves the stored identity untouched.
func (s *Store) expandMemberAliases(ctx context.Context, acl *ProjectACL) {
	if s.Res == nil || len(acl.Members) == 0 {
		return
	}
	keys := make([]string, 0, len(acl.Members))
	for key := range acl.Members {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		var uid, username sql.NullString
		err := s.Res.QueryRowContext(ctx,
			"SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1",
			key, key).Scan(&uid, &username)
		if err != nil {
			continue
		}
		if uid.String != "" {
			if _, ok := acl.Members[uid.String]; !ok {
				acl.Members[uid.String] = acl.Members[key]
			}
		}
		if username.String != "" {
			if _, ok := acl.Members[username.String]; !ok {
				acl.Members[username.String] = acl.Members[key]
			}
		}
	}
}

// expandTeamRefs resolves a team reference (uid or slug) to the stored
// identity plus both aliases. It is used by list filters and the legacy
// ACL backfill so a slug claim and a uid grant compare equal.
func (s *Store) expandTeamRefs(ctx context.Context, ref string) []string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	set := map[string]bool{ref: true}
	if s.Res != nil {
		var uid, slug sql.NullString
		if err := s.Res.QueryRowContext(ctx,
			"SELECT team_uid, team_slug FROM teams WHERE team_uid = ? OR team_slug = ? LIMIT 1",
			ref, ref).Scan(&uid, &slug); err == nil {
			if uid.String != "" {
				set[uid.String] = true
			}
			if slug.String != "" {
				set[slug.String] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// canonicalRole maps the canonical project role vocabulary and the legacy
// 1.2.8 aliases to owner/admin/reviewer/contributor/reader. The API write
// path stores the canonical name; reads accept old rows unchanged.
func canonicalRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return "owner"
	case "admin":
		return "admin"
	case "reviewer":
		return "reviewer"
	case "contributor", "member", "write":
		return "contributor"
	case "reader", "viewer", "read":
		return "reader"
	default:
		return ""
	}
}

func roleAccess(role string) Access {
	switch canonicalRole(role) {
	case "owner", "admin":
		return AccessAdmin
	case "reviewer", "contributor":
		return AccessWrite
	case "reader":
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

// TeamRefsEquivalent reports whether two team references name the same
// team, accepting either the stable team_uid or the display slug when the
// resources projection can resolve them. Without resources it degrades to
// exact string equality.
func (s *Store) TeamRefsEquivalent(ctx context.Context, a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	as, bs := s.expandTeamRefs(ctx, a), s.expandTeamRefs(ctx, b)
	for _, x := range as {
		for _, y := range bs {
			if x == y {
				return true
			}
		}
	}
	return false
}

// Evaluate resolves the caller's access to the given ACL.
//
// The work.project_members / work.project_teams rows are the only grant
// source:
//   - system/admin actors bypass;
//   - a direct project_members row overrides any team-derived role and can
//     raise or lower it (it is not a max());
//   - a project_teams row gives its access_mode rw->contributor /
//     ro->reader;
//   - the owner team is governance/memory metadata only — it is NOT an
//     implicit admin, and projects.owner_id is not a grant either;
//   - on_behalf_of is audit-only (D130): the actor's own identity is
//     evaluated, never the represented human.
func Evaluate(acl *ProjectACL, c Caller) Access {
	if c.IsAdmin() {
		return AccessAdmin
	}
	if c.ActorID != "" {
		if role, ok := acl.Members[c.ActorID]; ok {
			return roleAccess(role)
		}
	}
	best := AccessNone
	for _, team := range c.teamRefs() {
		if mode, ok := acl.Teams[team]; ok {
			if access := teamAccess(mode); access > best {
				best = access
			}
		}
	}
	return best
}

// EffectiveRole returns the canonical effective project role of a caller
// (owner/admin/reviewer/contributor/reader, or "none"/"system"). It is the
// role-level companion to Evaluate for gates that distinguish reviewer
// from contributor (workflow approvals).
func EffectiveRole(acl *ProjectACL, c Caller) string {
	if c.IsAdmin() {
		return "system"
	}
	if c.ActorID != "" {
		if role, ok := acl.Members[c.ActorID]; ok {
			if canonical := canonicalRole(role); canonical != "" {
				return canonical
			}
		}
	}
	best := "none"
	for _, team := range c.teamRefs() {
		if mode, ok := acl.Teams[team]; ok {
			switch strings.ToLower(strings.TrimSpace(mode)) {
			case "rw", "write":
				if best != "contributor" {
					best = "contributor"
				}
			case "ro", "read":
				if best == "none" {
					best = "reader"
				}
			}
		}
	}
	return best
}

// isTeamLeaderActor reports whether the authenticated caller carries the Team
// Leader actor role. The controller's signed claims use "leader"; legacy and
// test claim shapes use the hyphen/underscore spellings. All three name the
// design's "lead" capability, which is distinct from a project ACL role.
func isTeamLeaderActor(c Caller) bool {
	switch strings.ToLower(strings.TrimSpace(c.ActorType)) {
	case "leader", "team-leader", "team_leader":
		return true
	default:
		return false
	}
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
	if write {
		_, err := e.authorizeTaskWriteRole(ctx, t, c)
		return err
	}
	// D11 (15:188, TaskForge Worker detail): a Worker may read its own
	// self-related tasks (created by, assigned to, or leased by the Worker)
	// even without a project ACL grant. This exception is read-only; writes
	// still go through the project ACL below, and unrelated tasks stay hidden.
	if c.ActorType == "worker" && taskRelatedToActor(t, c.ActorType, c.ActorID) {
		return nil
	}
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
	got := EvaluateScope(t, c)
	if got >= need {
		return nil
	}
	if got == AccessNone {
		return ErrACLHidden
	}
	return ErrForbidden
}

// authorizeTaskWriteRole applies the task write gate used by the task action
// routes and returns the caller's canonical effective project role from the
// same ACL snapshot. A scope/global task has no project ACL role and reports
// "scope"; the system actor reports "system". Hidden/forbidden errors match
// AuthorizeTask.
func (e *ACLEvaluator) authorizeTaskWriteRole(ctx context.Context, t *Task, c Caller) (string, error) {
	if t.ProjectUID != "" {
		acl, err := e.Store.LoadProjectACL(ctx, t.ProjectUID)
		if err != nil {
			return "", err
		}
		if acl.OwnerScope != "global" {
			if err := e.authorizeACL(acl, c, true); err != nil {
				return "", err
			}
			if c.IsAdmin() {
				return "system", nil
			}
			return EffectiveRole(acl, c), nil
		}
		// Global-scope container: fall through to the scope decision below.
	}
	if got := EvaluateScope(t, c); got >= AccessWrite {
		if c.IsAdmin() {
			return "system", nil
		}
		return "scope", nil
	} else if got == AccessNone {
		return "", ErrACLHidden
	}
	return "", ErrForbidden
}

// AuthorizeTaskRole is the action-role companion of AuthorizeTask: it applies
// the same write gate and returns the canonical effective project role
// ("owner"/"admin"/"reviewer"/"contributor"/"reader", "system", or "scope").
func (e *ACLEvaluator) AuthorizeTaskRole(ctx context.Context, t *Task, c Caller) (string, error) {
	return e.authorizeTaskWriteRole(ctx, t, c)
}

// authorizeACL applies the loaded project ACL rows to the caller.
func (e *ACLEvaluator) authorizeACL(acl *ProjectACL, c Caller, write bool) error {
	got := Evaluate(acl, c)
	need := AccessRead
	if write {
		need = AccessWrite
	}
	if got >= need {
		return nil
	}
	if got == AccessNone {
		// Non-members get the hiding answer (404): existence is not leaked.
		return ErrACLHidden
	}
	// A known member whose role is too weak for the write is 403.
	return ErrForbidden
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
	if t.CreatorID != "" && t.CreatorID == c.ActorID {
		return AccessAdmin
	}
	switch t.ScopeType {
	case ScopeAgent:
		if t.ScopeID != "" && t.ScopeID == c.ActorID {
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

// projectRole loads the project ACL and returns the caller's canonical
// effective role (or "system" for the admin bypass). It is used by
// route-level gates that distinguish reviewer from contributor.
func (h *Handler) projectRole(ctx context.Context, projectUID string, c Caller) (string, error) {
	if h.ACL == nil {
		return "system", nil
	}
	if c.IsAdmin() {
		return "system", nil
	}
	acl, err := h.Store.LoadProjectACL(ctx, projectUID)
	if errors.Is(err, ErrProjectNotFound) {
		return "none", err
	}
	if err != nil {
		return "none", err
	}
	return EffectiveRole(acl, c), nil
}

// authorizeProjectReview allows owner/admin/reviewer (and the system
// actor) on the project; a non-member is hidden as not-found and a member
// with a weaker role is forbidden.
func (h *Handler) authorizeProjectReview(ctx context.Context, projectUID string, c Caller) error {
	if h.ACL == nil {
		return nil
	}
	role, err := h.projectRole(ctx, projectUID, c)
	if err != nil {
		return err
	}
	switch role {
	case "system", "owner", "admin", "reviewer":
		return nil
	case "none":
		return ErrACLHidden
	default:
		return ErrForbidden
	}
}

// authorizeProjectAdmin allows owner/admin (and the system actor) on the
// project; a non-member is hidden as not-found and a member with a weaker
// role is forbidden. Project settings and project-level lifecycle actions
// use this stricter gate instead of the generic project write check.
func (h *Handler) authorizeProjectAdmin(ctx context.Context, projectUID string, c Caller) error {
	if h.ACL == nil {
		return nil
	}
	role, err := h.projectRole(ctx, projectUID, c)
	if err != nil {
		return err
	}
	switch role {
	case "system", "owner", "admin":
		return nil
	case "none":
		return ErrACLHidden
	default:
		return ErrForbidden
	}
}

// authorizeTaskActionRole enforces the A5 task-action role matrix on top of
// the task write gate. AuthorizeTaskRole keeps the existing hidden-404 /
// forbidden semantics (non-members hidden, read-only or weak members 403)
// and returns the canonical project role; this helper then accepts the
// action's explicit project roles, the system actor, a Team Leader actor
// whose write grant was already established, and scope/global tasks whose
// access is resolved by the task scope instead of a project ACL.
func (h *Handler) authorizeTaskActionRole(ctx context.Context, r *http.Request, taskID string, roles ...string) error {
	if h.ACL == nil {
		return nil
	}
	c := CallerFromRequest(r)
	t, err := h.Store.Get(ctx, taskID)
	if err != nil {
		return err
	}
	role, err := h.ACL.AuthorizeTaskRole(ctx, t, c)
	if err != nil {
		return err
	}
	if role == "system" || role == "scope" {
		return nil
	}
	for _, allowed := range roles {
		if role == allowed {
			return nil
		}
	}
	if isTeamLeaderActor(c) {
		return nil
	}
	return ErrForbidden
}

// authorizeTaskAction applies the action-role gate to transition routes:
// accept/reject are review actions and require a review role, while every
// other task action keeps the existing project write gate unchanged.
func (h *Handler) authorizeTaskAction(ctx context.Context, r *http.Request, taskID string, action Action) error {
	switch action {
	case ActionAccept, ActionReject:
		return h.authorizeTaskActionRole(ctx, r, taskID, "owner", "admin", "reviewer")
	default:
		return h.authorizeTask(ctx, r, taskID, true)
	}
}
