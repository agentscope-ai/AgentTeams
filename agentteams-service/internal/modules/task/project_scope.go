package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrProjectAmbiguous marks a project reference whose key or alias matches
// more than one project row in the scopes the caller may address. Resolution
// is fail-closed: the caller must disambiguate with the canonical project_uid
// (or pin the target scope) instead of letting the first row win.
var ErrProjectAmbiguous = errors.New("task: ambiguous project reference")

// ProjectScope is one owner-scope namespace of a work.projects row: the
// (owner_scope, owner_team_key) pair. Global scope has an empty TeamUID.
type ProjectScope struct {
	OwnerScope string
	TeamUID    string
}

// ProjectRefScope selects the namespaces a project key or alias may resolve
// in. The zero value is unrestricted (system/admin): any row may match and a
// key with more than one candidate is ErrProjectAmbiguous.
//
// CallerTeams adds the caller's teams while keeping the shared global
// namespace. Exact pins one target namespace (create/import target scope).
// The canonical project_uid is always a global identity; a project ACL still
// decides whether the caller may use the resolved project.
type ProjectRefScope struct {
	CallerTeams  []string
	Unrestricted bool
	Exact        *ProjectScope
}

// CallerProjectRefScope derives the key/alias resolution scope from the
// signed caller. System/admin and Manager (trusted coordinator, possibly
// teamless) callers are unrestricted; team callers may address the shared
// global namespace plus their own teams; a teamless non-admin caller is
// limited to the global namespace.
func CallerProjectRefScope(c Caller) ProjectRefScope {
	if c.IsAdmin() || strings.EqualFold(strings.TrimSpace(c.ActorType), "manager") {
		return ProjectRefScope{Unrestricted: true}
	}
	return ProjectRefScope{CallerTeams: c.teamRefs()}
}

// projectScopeFilter is the resolved form of ProjectRefScope: caller team refs
// expand once to uid+slug aliases so the SQL predicate and the in-memory
// alias-target validation address the same namespaces.
type projectScopeFilter struct {
	unrestricted bool
	exact        *ProjectScope
	teams        map[string]bool
	hasTeams     bool
}

func (s *Store) resolveProjectScopeFilter(ctx context.Context, scope ProjectRefScope) projectScopeFilter {
	if scope.Exact != nil {
		return projectScopeFilter{exact: scope.Exact}
	}
	if scope.Unrestricted {
		return projectScopeFilter{unrestricted: true}
	}
	teams := map[string]bool{}
	for _, ref := range scope.CallerTeams {
		for _, value := range s.expandTeamRefs(ctx, ref) {
			teams[value] = true
		}
	}
	return projectScopeFilter{teams: teams, hasTeams: len(teams) > 0}
}

// predicate builds the SQL predicate over (owner_scope, owner_team_key) for a
// table that carries both columns: work.projects (owner_team_key is the
// generated owner_team_id key) and work.project_aliases (stored scope pair).
func (f projectScopeFilter) predicate() (string, []any) {
	switch {
	case f.unrestricted:
		return "", nil
	case f.exact != nil:
		return "owner_scope = ? AND owner_team_key = ?", []any{f.exact.OwnerScope, f.exact.TeamUID}
	case !f.hasTeams:
		return "owner_scope = 'global' AND owner_team_key = ''", nil
	default:
		teams := make([]string, 0, len(f.teams))
		for team := range f.teams {
			teams = append(teams, team)
		}
		sort.Strings(teams)
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(teams)), ",")
		args := make([]any, len(teams))
		for i, team := range teams {
			args[i] = team
		}
		return "( (owner_scope = 'global' AND owner_team_key = '') OR (owner_scope IN ('team', 'cross_team') AND owner_team_key IN (" + placeholders + ")) )", args
	}
}

// allows reports whether a project in (ownerScope, teamKey) belongs to the
// namespaces this filter addresses. It is the in-memory twin of predicate and
// validates alias targets whose row scope may disagree with the project row.
func (f projectScopeFilter) allows(ownerScope, teamKey string) bool {
	switch {
	case f.unrestricted:
		return true
	case f.exact != nil:
		return ownerScope == f.exact.OwnerScope && teamKey == f.exact.TeamUID
	case !f.hasTeams:
		return ownerScope == "global" && teamKey == ""
	default:
		if ownerScope == "global" {
			return teamKey == ""
		}
		if ownerScope != "team" && ownerScope != "cross_team" {
			return false
		}
		return f.teams[teamKey]
	}
}

// projectRefUIDs returns the project_uid values that ref matches in table
// (work.projects.project_key or work.project_aliases.alias_key) within the
// scope filter. LIMIT 2 is enough to distinguish "one" from "ambiguous".
func (s *Store) projectRefUIDs(ctx context.Context, table, keyColumn, ref string, f projectScopeFilter) ([]string, error) {
	pred, args := f.predicate()
	query := "SELECT project_uid FROM " + table + " WHERE " + keyColumn + " = ?"
	qargs := []any{ref}
	if pred != "" {
		query += " AND " + pred
		qargs = append(qargs, args...)
	}
	query += " LIMIT 2"
	rows, err := s.DB.QueryContext(ctx, query, qargs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// dedupeProjectUIDs collapses repeated alias targets (a global and a team
// alias row may carry the same old key for the same project). Two distinct
// targets stay two entries and remain ambiguous.
func dedupeProjectUIDs(uids []string) []string {
	if len(uids) < 2 {
		return uids
	}
	seen := make(map[string]bool, len(uids))
	out := make([]string, 0, len(uids))
	for _, uid := range uids {
		if seen[uid] {
			continue
		}
		seen[uid] = true
		out = append(out, uid)
	}
	return out
}

// projectAmbiguousError reports a key/alias ref that matches several rows in
// the caller's resolvable scopes. It never reveals the other project uids.
func projectAmbiguousError(ref string, matches int) error {
	return fmt.Errorf("%w: project reference %q matches %d projects in scope; address it by project_uid or pin the target scope", ErrProjectAmbiguous, ref, matches)
}

// projectScopeOf reads one project row's owner-scope namespace.
func (s *Store) projectScopeOf(ctx context.Context, uid string) (ProjectScope, error) {
	var scope ProjectScope
	err := s.DB.QueryRowContext(ctx, "SELECT owner_scope, COALESCE(owner_team_id, '') FROM projects WHERE project_uid = ?", uid).
		Scan(&scope.OwnerScope, &scope.TeamUID)
	if errors.Is(err, sql.ErrNoRows) {
		return ProjectScope{}, ErrProjectNotFound
	}
	if err != nil {
		return ProjectScope{}, err
	}
	return scope, nil
}
