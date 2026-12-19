package task

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// LegacyACLBackfillAction is one planned/applied add-only backfill step.
type LegacyACLBackfillAction struct {
	Action         string `json:"action"`
	ProjectUID     string `json:"project_uid"`
	PrincipalUID   string `json:"principal_uid,omitempty"`
	TeamUID        string `json:"team_uid,omitempty"`
	Role           string `json:"role,omitempty"`
	AccessMode     string `json:"access_mode,omitempty"`
	WorkspaceScope string `json:"workspace_scope,omitempty"`
	Source         string `json:"source,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// LegacyACLBackfillReport is the dry-run/apply result of the 1.2.8 -> work
// ACL backfill. Every ACL write it describes is an INSERT (or an audit
// INSERT); nothing is deleted or overwritten. An owner.insert also
// synchronizes projects.owner_type/owner_id when the row is not already
// synchronized.
type LegacyACLBackfillReport struct {
	GeneratedAt             string                    `json:"generated_at"`
	DryRun                  bool                      `json:"dry_run"`
	Projects                int                       `json:"projects"`
	Excluded                int                       `json:"excluded"`
	OwnerInserted           int                       `json:"owner_inserted"`
	TeamInserted            int                       `json:"team_inserted"`
	AlreadyOwner            int                       `json:"already_owner"`
	AlreadyTeam             int                       `json:"already_team"`
	NeedsOwner              int                       `json:"needs_owner"`
	NeedsTeam               int                       `json:"needs_team"`
	ExistingMemberConflicts int                       `json:"existing_member_conflicts"`
	Actions                 []LegacyACLBackfillAction `json:"actions"`
	NeedsOwnerProjects      []string                  `json:"needs_owner_projects"`
	ExcludedProjects        []string                  `json:"excluded_projects"`
	UnmatchedExclusions     []string                  `json:"unmatched_exclusions"`
	OwnerMapEntries         int                       `json:"owner_map_entries,omitempty"`
	OwnerMapProjects        int                       `json:"owner_map_projects,omitempty"`
	OwnerMapInserted        int                       `json:"owner_map_inserted,omitempty"`
	OwnerMapConflicts       int                       `json:"owner_map_conflicts,omitempty"`
	OwnerMapIgnoredProjects []string                  `json:"owner_map_ignored_projects,omitempty"`
}

// LegacyACLBackfillOptions filters which work.projects rows the backfill
// examines. Empty options preserve the original scan-all behavior.
type LegacyACLBackfillOptions struct {
	// ExcludeProjects lists project_uid or project_key values to skip. A
	// project matched by either identifier is removed before any ACL rows are
	// planned or written. project_key is only unique within an owner scope, so
	// every row with a matching key is excluded; prefer project_uid when the
	// value is known.
	ExcludeProjects []string
	// OwnerMap maps a project identifier to a human principal (username or
	// human_uid). Prefer project_uid; project_key is accepted only when it
	// identifies exactly one work.projects row. Every effective entry must
	// resolve to a live res.humans row (excluding human_deletions); unknown,
	// unmatched or ambiguous entries return an error before planning or
	// writing. Entries for projects named by ExcludeProjects are ignored.
	// An explicit mapping takes precedence over the legacy requester for
	// owner selection, but an existing owner member is never overwritten.
	OwnerMap map[string]string
}

type legacyACLProject struct {
	UID, Key, OwnerScope, OwnerTeamID string
	OwnerType, OwnerID                string
	CreatedByType, CreatedByID        string
}

type legacyOwnerMapEntry struct {
	Key        string
	ProjectUID string
	HumanRef   string
}

// resolveLegacyOwnerMapProjects maps operator-supplied project identifiers to
// work.projects rows. A project_uid match wins over a project_key match. A
// project_key is accepted only when it identifies exactly one project, and a
// project may be named by at most one mapping entry.
func resolveLegacyOwnerMapProjects(projects []legacyACLProject, ownerMap map[string]string) ([]legacyOwnerMapEntry, error) {
	if len(ownerMap) == 0 {
		return nil, nil
	}
	byUID := make(map[string]bool, len(projects))
	byKey := make(map[string][]string, len(projects))
	for _, p := range projects {
		byUID[p.UID] = true
		if p.Key != "" {
			byKey[p.Key] = append(byKey[p.Key], p.UID)
		}
	}
	rawKeys := make([]string, 0, len(ownerMap))
	for rawKey := range ownerMap {
		rawKeys = append(rawKeys, rawKey)
	}
	sort.Strings(rawKeys)
	entries := make([]legacyOwnerMapEntry, 0, len(ownerMap))
	seenKey := map[string]bool{}
	seenTarget := map[string]string{}
	for _, rawKey := range rawKeys {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return nil, fmt.Errorf("task: acl backfill owner map: project identifier must not be empty")
		}
		if seenKey[key] {
			return nil, fmt.Errorf("task: acl backfill owner map: duplicate project identifier %q", key)
		}
		seenKey[key] = true
		human := strings.TrimSpace(ownerMap[rawKey])
		if human == "" {
			return nil, fmt.Errorf("task: acl backfill owner map: owner for project %q must not be empty", key)
		}
		var uid string
		if byUID[key] {
			uid = key
		} else {
			matches := byKey[key]
			switch len(matches) {
			case 0:
				return nil, fmt.Errorf("task: acl backfill owner map: project %q did not match any work.projects row", key)
			case 1:
				uid = matches[0]
			default:
				return nil, fmt.Errorf("task: acl backfill owner map: project_key %q matches %d work.projects rows; use project_uid", key, len(matches))
			}
		}
		if previous, ok := seenTarget[uid]; ok {
			return nil, fmt.Errorf("task: acl backfill owner map: project %q is mapped more than once (also by %q)", uid, previous)
		}
		seenTarget[uid] = key
		entries = append(entries, legacyOwnerMapEntry{Key: key, ProjectUID: uid, HumanRef: human})
	}
	return entries, nil
}

// loadLegacyHumanUIDIndex returns every live human keyed by both human_uid
// and username. Tombstoned humans are excluded, matching the resources read
// face. A reference can map to more than one uid when a username collides
// with another human's human_uid; callers must treat that as ambiguous.
func (s *Store) loadLegacyHumanUIDIndex(ctx context.Context) (map[string][]string, error) {
	if s.Res == nil {
		return nil, fmt.Errorf("task: acl backfill owner map: resources schema pool is required to resolve humans")
	}
	rows, err := s.Res.QueryContext(ctx,
		`SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid WHERE d.human_uid IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill owner map human lookup: %w", err)
	}
	defer rows.Close()
	index := map[string][]string{}
	for rows.Next() {
		var uid, username string
		if err := rows.Scan(&uid, &username); err != nil {
			return nil, err
		}
		uid = strings.TrimSpace(uid)
		username = strings.TrimSpace(username)
		if uid == "" {
			continue
		}
		for _, ref := range []string{uid, username} {
			if ref == "" {
				continue
			}
			duplicate := false
			for _, existing := range index[ref] {
				if existing == uid {
					duplicate = true
					break
				}
			}
			if !duplicate {
				index[ref] = append(index[ref], uid)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return index, nil
}

func resolveLegacyOwnerMapHumans(entries []legacyOwnerMapEntry, index map[string][]string) (map[string]string, error) {
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		human := strings.TrimSpace(e.HumanRef)
		uids := index[human]
		switch len(uids) {
		case 0:
			return nil, fmt.Errorf("task: acl backfill owner map: human %q for project %q did not resolve to a live res.humans row", human, e.ProjectUID)
		case 1:
			out[e.ProjectUID] = uids[0]
		default:
			return nil, fmt.Errorf("task: acl backfill owner map: human %q for project %q is ambiguous in res.humans", human, e.ProjectUID)
		}
	}
	return out, nil
}

// planLegacyACLBackfill is the pure decision function: inputs are the
// already-loaded work ACL rows plus the resources team_ref -> team_uid map.
func planLegacyACLBackfill(projects []legacyACLProject, members map[string]map[string]string, teams map[string]map[string]bool, teamRefs map[string]string, needsOwnerMarked map[string]bool, dryRun bool) *LegacyACLBackfillReport {
	return planLegacyACLBackfillWithOwnerMap(projects, members, teams, teamRefs, needsOwnerMarked, nil, dryRun)
}

// planLegacyACLBackfillWithOwnerMap is planLegacyACLBackfill with an optional
// resolved owner map (project_uid -> live human_uid).
func planLegacyACLBackfillWithOwnerMap(projects []legacyACLProject, members map[string]map[string]string, teams map[string]map[string]bool, teamRefs map[string]string, needsOwnerMarked map[string]bool, ownerMap map[string]string, dryRun bool) *LegacyACLBackfillReport {
	rep := &LegacyACLBackfillReport{
		DryRun:             dryRun,
		Projects:           len(projects),
		Actions:            []LegacyACLBackfillAction{},
		NeedsOwnerProjects: []string{},
	}
	add := func(a LegacyACLBackfillAction) { rep.Actions = append(rep.Actions, a) }
	for _, p := range projects {
		pm := members[p.UID]
		hasOwner := false
		for _, role := range pm {
			if canonicalRole(role) == "owner" {
				hasOwner = true
				break
			}
		}
		// Human requester: created_by is the primary 1.2.8 attribution; the
		// legacy projects.owner_* columns are the fallback when created_by
		// was not populated.
		requester := ""
		if strings.EqualFold(strings.TrimSpace(p.CreatedByType), "human") {
			requester = strings.TrimSpace(p.CreatedByID)
		}
		if requester == "" && strings.EqualFold(strings.TrimSpace(p.OwnerType), "human") {
			requester = strings.TrimSpace(p.OwnerID)
		}
		mappedOwner, mapped := ownerMap[p.UID]
		mappedOwner = strings.TrimSpace(mappedOwner)
		if mappedOwner == "" {
			mapped = false
		}
		if mapped {
			rep.OwnerMapProjects++
		}

		needOwner := false
		needOwnerReason := ""
		switch {
		case hasOwner:
			rep.AlreadyOwner++
			if mapped && canonicalRole(pm[mappedOwner]) != "owner" {
				rep.ExistingMemberConflicts++
				rep.OwnerMapConflicts++
				add(LegacyACLBackfillAction{
					Action: "owner.conflict", ProjectUID: p.UID, PrincipalUID: mappedOwner,
					Source: "owner_map",
					Reason: "explicit owner map target differs from the project's existing owner; add-only kept the existing owner",
				})
			}
		case mapped:
			if role, exists := pm[mappedOwner]; exists {
				// Add-only: never overwrite an existing direct role row to
				// fabricate ownership. Report the conflict and mark the
				// project for an operator decision.
				rep.ExistingMemberConflicts++
				rep.OwnerMapConflicts++
				needOwner = true
				needOwnerReason = "explicit owner map target already has a non-owner project_members row (" + role + "); add-only kept it"
				add(LegacyACLBackfillAction{
					Action: "owner.conflict", ProjectUID: p.UID, PrincipalUID: mappedOwner,
					Source: "owner_map", Reason: needOwnerReason,
				})
			} else {
				rep.OwnerInserted++
				rep.OwnerMapInserted++
				add(LegacyACLBackfillAction{
					Action: "owner.insert", ProjectUID: p.UID, PrincipalUID: mappedOwner, Role: "owner",
					Source: "owner_map", Reason: "explicit owner map selects owner",
				})
			}
		case requester != "":
			if role, exists := pm[requester]; exists {
				// Add-only: never overwrite an existing direct role row to
				// fabricate ownership. Report the conflict and mark the
				// project for an operator decision.
				rep.ExistingMemberConflicts++
				needOwner = true
				needOwnerReason = "human requester already has a non-owner project_members row (" + role + "); add-only kept it"
				add(LegacyACLBackfillAction{
					Action: "owner.conflict", ProjectUID: p.UID, PrincipalUID: requester,
					Reason: needOwnerReason,
				})
			} else {
				rep.OwnerInserted++
				add(LegacyACLBackfillAction{
					Action: "owner.insert", ProjectUID: p.UID, PrincipalUID: requester, Role: "owner",
					Reason: "human requester becomes owner",
				})
			}
		default:
			needOwner = true
			needOwnerReason = "no human requester recorded; owner must be supplied by an operator"
		}
		if needOwner {
			rep.NeedsOwner++
			rep.NeedsOwnerProjects = append(rep.NeedsOwnerProjects, p.UID)
			if !needsOwnerMarked[p.UID] {
				add(LegacyACLBackfillAction{
					Action: "needs_owner.mark", ProjectUID: p.UID, Reason: needOwnerReason,
				})
			}
		}

		// Team grant: old global projects stay L1-only (no team grant).
		if strings.TrimSpace(p.OwnerScope) == "global" {
			continue
		}
		teamRef := strings.TrimSpace(p.OwnerTeamID)
		if teamRef == "" {
			continue
		}
		target, ok := teamRefs[teamRef]
		if !ok || strings.TrimSpace(target) == "" {
			rep.NeedsTeam++
			add(LegacyACLBackfillAction{
				Action: "team.unresolved", ProjectUID: p.UID, TeamUID: teamRef,
				Reason: "owner team reference did not resolve to a res.teams team_uid; no grant fabricated",
			})
			continue
		}
		if teams[p.UID][target] || teams[p.UID][teamRef] {
			rep.AlreadyTeam++
			continue
		}
		scope := "workstreams/" + target + "/"
		rep.TeamInserted++
		add(LegacyACLBackfillAction{
			Action: "team.insert", ProjectUID: p.UID, TeamUID: target, AccessMode: "rw", WorkspaceScope: scope,
			Reason: "owner team rw grant preserves legacy visibility (contributor, not admin)",
		})
	}
	return rep
}

// BackfillLegacyProjectACL is the idempotent, add-only, dry-run-capable
// backfill for 1.2.8 projects. It reads work.projects plus the existing ACL
// rows and res.teams, plans the inserts, and only writes when apply=true.
// Re-running with apply is safe: rows that already exist are counted and
// never re-inserted.
func (s *Store) BackfillLegacyProjectACL(ctx context.Context, apply bool) (*LegacyACLBackfillReport, error) {
	return s.BackfillLegacyProjectACLWithOptions(ctx, apply, LegacyACLBackfillOptions{})
}

// BackfillLegacyProjectACLWithOptions is BackfillLegacyProjectACL with
// optional project exclusions. Excluded rows are filtered out immediately
// after work.projects is read, before the ACL-row reads, plan, or writes; the
// report keeps the excluded project_uids and any exclusion values that matched
// no row.
func (s *Store) BackfillLegacyProjectACLWithOptions(ctx context.Context, apply bool, opts LegacyACLBackfillOptions) (*LegacyACLBackfillReport, error) {
	projects, err := s.loadLegacyACLProjects(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := resolveLegacyOwnerMapProjects(projects, opts.OwnerMap)
	if err != nil {
		return nil, err
	}
	projects, excludedProjects, unmatched := excludeLegacyACLProjects(projects, opts.ExcludeProjects)
	excludedSet := make(map[string]bool, len(excludedProjects))
	for _, uid := range excludedProjects {
		excludedSet[uid] = true
	}
	effectiveEntries := make([]legacyOwnerMapEntry, 0, len(entries))
	ignoredProjects := []string{}
	for _, e := range entries {
		if excludedSet[e.ProjectUID] {
			ignoredProjects = append(ignoredProjects, e.ProjectUID)
			continue
		}
		effectiveEntries = append(effectiveEntries, e)
	}
	sort.Strings(ignoredProjects)
	var ownerMap map[string]string
	if len(effectiveEntries) > 0 {
		index, err := s.loadLegacyHumanUIDIndex(ctx)
		if err != nil {
			return nil, err
		}
		ownerMap, err = resolveLegacyOwnerMapHumans(effectiveEntries, index)
		if err != nil {
			return nil, err
		}
	}
	members, err := s.loadAllProjectMembers(ctx)
	if err != nil {
		return nil, err
	}
	teams, err := s.loadAllProjectTeams(ctx)
	if err != nil {
		return nil, err
	}
	marked, err := s.loadNeedsOwnerMarkers(ctx)
	if err != nil {
		return nil, err
	}
	teamRefs, err := s.loadTeamUIDMap(ctx)
	if err != nil {
		return nil, err
	}
	rep := planLegacyACLBackfillWithOwnerMap(projects, members, teams, teamRefs, marked, ownerMap, !apply)
	rep.Excluded = len(excludedProjects)
	rep.ExcludedProjects = excludedProjects
	rep.UnmatchedExclusions = unmatched
	rep.OwnerMapEntries = len(entries)
	rep.OwnerMapIgnoredProjects = ignoredProjects
	rep.GeneratedAt = s.now().UTC().Format(time.RFC3339)
	if !apply {
		return rep, nil
	}
	if err := s.applyLegacyACLBackfill(ctx, rep); err != nil {
		return nil, err
	}
	return rep, nil
}

// excludeLegacyACLProjects splits projects into kept rows and excluded
// project_uids. Exclusions match project_uid or project_key; duplicate and
// blank values are ignored. Unmatched values are returned separately so the
// report can show typo-like exclusions.
func excludeLegacyACLProjects(projects []legacyACLProject, exclusions []string) (kept []legacyACLProject, excludedUIDs, unmatched []string) {
	kept = []legacyACLProject{}
	excludedUIDs = []string{}
	unmatched = []string{}
	tokens := make([]string, 0, len(exclusions))
	seen := map[string]bool{}
	for _, raw := range exclusions {
		token := strings.TrimSpace(raw)
		if token == "" || seen[token] {
			continue
		}
		seen[token] = true
		tokens = append(tokens, token)
	}
	if len(tokens) == 0 {
		return projects, excludedUIDs, unmatched
	}
	matched := map[string]bool{}
	excludedSet := map[string]bool{}
	for _, p := range projects {
		uidMatch := seen[p.UID]
		keyMatch := p.Key != "" && seen[p.Key]
		if !uidMatch && !keyMatch {
			kept = append(kept, p)
			continue
		}
		if uidMatch {
			matched[p.UID] = true
		}
		if keyMatch {
			matched[p.Key] = true
		}
		if !excludedSet[p.UID] {
			excludedSet[p.UID] = true
			excludedUIDs = append(excludedUIDs, p.UID)
		}
	}
	for _, token := range tokens {
		if !matched[token] {
			unmatched = append(unmatched, token)
		}
	}
	return kept, excludedUIDs, unmatched
}

func (s *Store) loadLegacyACLProjects(ctx context.Context) ([]legacyACLProject, error) {
	rows, err := s.DB.QueryContext(ctx,
		"SELECT project_uid, project_key, COALESCE(owner_scope,''), COALESCE(owner_team_id,''), COALESCE(owner_type,''), COALESCE(owner_id,''), COALESCE(created_by_type,''), COALESCE(created_by_id,'') FROM projects ORDER BY project_uid")
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill projects: %w", err)
	}
	defer rows.Close()
	var out []legacyACLProject
	for rows.Next() {
		var p legacyACLProject
		if err := rows.Scan(&p.UID, &p.Key, &p.OwnerScope, &p.OwnerTeamID, &p.OwnerType, &p.OwnerID, &p.CreatedByType, &p.CreatedByID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) loadAllProjectMembers(ctx context.Context) (map[string]map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT project_uid, principal_uid, role FROM project_members")
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill members: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]string{}
	for rows.Next() {
		var p, uid, role string
		if err := rows.Scan(&p, &uid, &role); err != nil {
			return nil, err
		}
		if out[p] == nil {
			out[p] = map[string]string{}
		}
		out[p][uid] = role
	}
	return out, rows.Err()
}

func (s *Store) loadAllProjectTeams(ctx context.Context) (map[string]map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT project_uid, team_uid FROM project_teams")
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill teams: %w", err)
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var p, team string
		if err := rows.Scan(&p, &team); err != nil {
			return nil, err
		}
		if out[p] == nil {
			out[p] = map[string]bool{}
		}
		out[p][team] = true
	}
	return out, rows.Err()
}

func (s *Store) loadNeedsOwnerMarkers(ctx context.Context) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill markers: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out[p] = true
	}
	return out, rows.Err()
}

func (s *Store) loadTeamUIDMap(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	if s.Res == nil {
		return out, nil
	}
	rows, err := s.Res.QueryContext(ctx, "SELECT team_uid, team_slug FROM teams")
	if err != nil {
		return nil, fmt.Errorf("task: acl backfill team lookup: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uid, slug string
		if err := rows.Scan(&uid, &slug); err != nil {
			return nil, err
		}
		if uid != "" {
			out[uid] = uid
			if slug != "" {
				out[slug] = uid
			}
		}
	}
	return out, rows.Err()
}

func (s *Store) applyLegacyACLBackfill(ctx context.Context, rep *LegacyACLBackfillReport) error {
	subject := Actor{Type: "system", ID: "acl-backfill"}
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		for i := range rep.Actions {
			a := &rep.Actions[i]
			switch a.Action {
			case "owner.insert":
				res, err := tx.ExecContext(ctx,
					"INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)",
					a.ProjectUID, a.PrincipalUID, now, now)
				if err != nil {
					return fmt.Errorf("task: acl backfill owner %s/%s: %w", a.ProjectUID, a.PrincipalUID, err)
				}
				if n, _ := res.RowsAffected(); n == 0 {
					continue
				}
				// Keep the project-row attribution aligned with the inserted
				// owner without rewriting an already synchronized row.
				if _, err := tx.ExecContext(ctx,
					"UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ? AND NOT (COALESCE(owner_type,'') = 'human' AND COALESCE(owner_id,'') = ?)",
					a.PrincipalUID, now, a.ProjectUID, a.PrincipalUID); err != nil {
					return fmt.Errorf("task: acl backfill project owner %s/%s: %w", a.ProjectUID, a.PrincipalUID, err)
				}
				after := map[string]any{"project_uid": a.ProjectUID, "member": ACLMember{PrincipalUID: a.PrincipalUID, Role: "owner"}}
				if err := insertProjectACLAuditRowTx(ctx, tx, a.ProjectUID, subject, "acl.backfill.owner", "project", a.ProjectUID, map[string]any{"project_uid": a.ProjectUID}, after, now); err != nil {
					return err
				}
			case "team.insert":
				res, err := tx.ExecContext(ctx,
					"INSERT IGNORE INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?)",
					a.ProjectUID, a.TeamUID, a.WorkspaceScope, a.AccessMode, now, now)
				if err != nil {
					return fmt.Errorf("task: acl backfill team %s/%s: %w", a.ProjectUID, a.TeamUID, err)
				}
				if n, _ := res.RowsAffected(); n == 0 {
					continue
				}
				after := map[string]any{"project_uid": a.ProjectUID, "team": ACLTeam{TeamUID: a.TeamUID, AccessMode: a.AccessMode, WorkspaceScope: a.WorkspaceScope}}
				if err := insertProjectACLAuditRowTx(ctx, tx, a.ProjectUID, subject, "acl.backfill.team", "project", a.ProjectUID, map[string]any{"project_uid": a.ProjectUID}, after, now); err != nil {
					return err
				}
			case "needs_owner.mark":
				after := map[string]any{"needs_owner": true, "reason": a.Reason}
				if err := insertProjectACLAuditRowTx(ctx, tx, a.ProjectUID, subject, "acl.backfill.needs_owner", "project", a.ProjectUID, map[string]any{"project_uid": a.ProjectUID}, after, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// backfillActionProjectUIDs returns the unique project ids touched by a
// report (stable order). Exposed for tests/report consumers.
func backfillActionProjectUIDs(rep *LegacyACLBackfillReport) []string {
	set := map[string]bool{}
	for _, a := range rep.Actions {
		set[a.ProjectUID] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
