//go:build integration

package integration

import (
	"context"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// TestProjectCreateSeedsWorkACL pins the work-schema-only create seeds:
// owner admin member, owner-team rw grant, and an acl.create audit row.
func TestProjectCreateSeedsWorkACL(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	teamRef := task.NewID()
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAD"
	p, err := s.CreateProject(ctx, &task.Project{
		UID: project, Key: "acl-seed", Name: "ACL seed", OwnerScope: "team",
		OwnerTeamID: teamRef, OwnerHumanUID: "h-owner",
	}, task.Actor{Type: "human", ID: "h-creator"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if p.OwnerTeamID != teamRef {
		t.Fatalf("owner team = %q, want %q", p.OwnerTeamID, teamRef)
	}
	var ownerRole, adminRole string
	if err := s.DB.QueryRowContext(ctx, "SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = ?", project, "h-owner").Scan(&ownerRole); err != nil {
		t.Fatalf("owner row: %v", err)
	}
	if err := s.DB.QueryRowContext(ctx, "SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = ?", project, "h-creator").Scan(&adminRole); err != nil {
		t.Fatalf("creator admin row: %v", err)
	}
	if ownerRole != "owner" || adminRole != "admin" {
		t.Fatalf("roles owner=%q admin=%q", ownerRole, adminRole)
	}
	var mode, scope string
	if err := s.DB.QueryRowContext(ctx, "SELECT access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ? AND team_uid = ?", project, teamRef).Scan(&mode, &scope); err != nil {
		t.Fatalf("owner team grant: %v", err)
	}
	if mode != "rw" || scope != "workstreams/"+teamRef+"/" {
		t.Fatalf("team grant mode=%q scope=%q", mode, scope)
	}
	var audits int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_acl_audit WHERE project_uid = ? AND action = 'acl.create'", project).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("acl.create audit rows = %d, want 1", audits)
	}
	// No res.project_teams write: the ACL authority is work schema (the res
	// table may still exist from the legacy schema, but this create must not
	// touch it).
	var resRows int
	if s.Res != nil {
		_ = s.Res.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_teams WHERE project_uid = ?", project).Scan(&resRows)
		if resRows != 0 {
			t.Fatalf("res.project_teams rows = %d, want 0", resRows)
		}
	}
}

// TestLegacyACLBackfillIntegration pins dry-run + apply + idempotency on a
// real work/res pair: owner row and resolved team grant are inserted once.
func TestLegacyACLBackfillIntegration(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	teamUID := task.NewID()
	// projects.owner_team_id is CHAR(26): the slug-resolved legacy row must
	// fit the column (the team's stable uid is stored in the grant).
	teamSlug := "acl-backfill-" + teamUID[:8]
	now := s.Now()
	if _, err := s.Res.ExecContext(ctx, "INSERT INTO teams (team_uid, team_slug, display_name, status, created_at, updated_at) VALUES (?, ?, ?, 'active', ?, ?)", teamUID, teamSlug, teamSlug, now, now); err != nil {
		t.Fatalf("insert res team: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM teams WHERE team_uid = ?", teamUID)
	})
	project := task.NewID()
	key := "legacy-acl-" + project
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, 'team', ?, 'Legacy ACL', 'active', 'human', 'h-legacy', 1, ?, ?)",
		project, key, teamSlug, now, now); err != nil {
		t.Fatalf("insert legacy project: %v", err)
	}
	// Dry-run must not write.
	rep, err := s.BackfillLegacyProjectACL(ctx, false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !rep.DryRun || rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_members WHERE project_uid = ?", project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("dry-run wrote %d project_members rows", n)
	}
	// Apply once.
	rep, err = s.BackfillLegacyProjectACL(ctx, true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("apply report = %+v", rep)
	}
	var role string
	if err := s.DB.QueryRowContext(ctx, "SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = 'h-legacy'", project).Scan(&role); err != nil {
		t.Fatalf("backfilled owner: %v", err)
	}
	if role != "owner" {
		t.Fatalf("owner role = %q", role)
	}
	var mode, scope string
	if err := s.DB.QueryRowContext(ctx, "SELECT access_mode, COALESCE(workspace_scope,'') FROM project_teams WHERE project_uid = ? AND team_uid = ?", project, teamUID).Scan(&mode, &scope); err != nil {
		t.Fatalf("backfilled team grant: %v", err)
	}
	if mode != "rw" || scope != "workstreams/"+teamUID+"/" {
		t.Fatalf("team grant mode=%q scope=%q", mode, scope)
	}
	// Re-run: idempotent, no new inserts.
	rep, err = s.BackfillLegacyProjectACL(ctx, true)
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if rep.OwnerInserted != 0 || rep.TeamInserted != 0 {
		t.Fatalf("rerun report = %+v", rep)
	}
	// Non-human requester: needs_owner marker, no fabricated owner, team
	// grant still preserves access.
	project2 := task.NewID()
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, 'team', ?, 'Legacy no owner', 'active', 'system', 'admin', 1, ?, ?)",
		project2, "legacy-no-owner-"+project2, teamSlug, now, now); err != nil {
		t.Fatalf("insert project2: %v", err)
	}
	rep, err = s.BackfillLegacyProjectACL(ctx, true)
	if err != nil {
		t.Fatalf("apply project2: %v", err)
	}
	if rep.NeedsOwner != 1 {
		t.Fatalf("needs_owner = %d, want 1: %+v", rep.NeedsOwner, rep)
	}
	var owners int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_members WHERE project_uid = ? AND role = 'owner'", project2).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if owners != 0 {
		t.Fatalf("fabricated %d owners", owners)
	}
	var markers int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM project_acl_audit WHERE project_uid = ? AND action = 'acl.backfill.needs_owner'", project2).Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if markers != 1 {
		t.Fatalf("needs_owner markers = %d", markers)
	}
}

// TestLegacyACLBackfillExcludesProjectsIntegration pins the exclusion path on
// a real work/res pair: exclusions by project_uid and project_key receive no
// backfilled rows, other projects still receive owner/team grants, the report
// carries the excluded list, and a second apply stays idempotent.
func TestLegacyACLBackfillExcludesProjectsIntegration(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	teamUID := task.NewID()
	teamSlug := "acl-exclude-" + teamUID[:8]
	now := s.Now()
	if _, err := s.Res.ExecContext(ctx, "INSERT INTO teams (team_uid, team_slug, display_name, status, created_at, updated_at) VALUES (?, ?, ?, 'active', ?, ?)", teamUID, teamSlug, teamSlug, now, now); err != nil {
		t.Fatalf("insert res team: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM teams WHERE team_uid = ?", teamUID)
	})
	insertProject := func(prefix, requester string) (uid, key string) {
		uid = task.NewID()
		key = prefix + "-" + uid[:8]
		if _, err := s.DB.ExecContext(ctx, "INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, 'team', ?, 'Legacy ACL exclusion', 'active', 'human', ?, 1, ?, ?)",
			uid, key, teamSlug, requester, now, now); err != nil {
			t.Fatalf("insert project %s: %v", prefix, err)
		}
		return uid, key
	}
	probeUID, _ := insertProject("probe-uid", "h-probe-uid")
	probeKeyUID, probeKey := insertProject("probe-key", "h-probe-key")
	keepUID, _ := insertProject("keep", "h-keep")

	opts := task.LegacyACLBackfillOptions{ExcludeProjects: []string{probeUID, probeKey}}
	countRows := func(table, uid string) int {
		t.Helper()
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE project_uid = ?", uid).Scan(&n); err != nil {
			t.Fatalf("count %s for %s: %v", table, uid, err)
		}
		return n
	}
	requireNoACL := func(uid string) {
		t.Helper()
		for _, table := range []string{"project_members", "project_teams", "project_acl_audit"} {
			if n := countRows(table, uid); n != 0 {
				t.Fatalf("excluded project %s received %d %s rows", uid, n, table)
			}
		}
	}

	rep, err := s.BackfillLegacyProjectACLWithOptions(ctx, false, opts)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if len(rep.ExcludedProjects) != 2 {
		t.Fatalf("excluded_projects = %v", rep.ExcludedProjects)
	}
	excluded := map[string]bool{}
	for _, uid := range rep.ExcludedProjects {
		excluded[uid] = true
	}
	if !excluded[probeUID] || !excluded[probeKeyUID] || excluded[keepUID] {
		t.Fatalf("excluded_projects = %v", rep.ExcludedProjects)
	}
	for _, a := range rep.Actions {
		if a.ProjectUID != keepUID {
			t.Fatalf("excluded project received action: %+v", a)
		}
	}
	requireNoACL(probeUID)
	requireNoACL(probeKeyUID)

	rep, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("apply report = %+v", rep)
	}
	var role string
	if err := s.DB.QueryRowContext(ctx, "SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = 'h-keep'", keepUID).Scan(&role); err != nil {
		t.Fatalf("backfilled owner: %v", err)
	}
	if role != "owner" {
		t.Fatalf("owner role = %q", role)
	}
	var mode string
	if err := s.DB.QueryRowContext(ctx, "SELECT access_mode FROM project_teams WHERE project_uid = ? AND team_uid = ?", keepUID, teamUID).Scan(&mode); err != nil {
		t.Fatalf("backfilled team grant: %v", err)
	}
	if mode != "rw" {
		t.Fatalf("team access_mode = %q", mode)
	}
	keepAudits := countRows("project_acl_audit", keepUID)
	requireNoACL(probeUID)
	requireNoACL(probeKeyUID)

	rep, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 0 || rep.TeamInserted != 0 ||
		rep.AlreadyOwner != 1 || rep.AlreadyTeam != 1 || len(rep.Actions) != 0 {
		t.Fatalf("rerun report = %+v", rep)
	}
	if got := countRows("project_acl_audit", keepUID); got != keepAudits {
		t.Fatalf("rerun changed keep audit rows: %d -> %d", keepAudits, got)
	}
	requireNoACL(probeUID)
	requireNoACL(probeKeyUID)
}

// TestLegacyACLBackfillOwnerMapIntegration pins the operator owner-map path
// on a real work/res pair: username and human_uid resolution, project_uid and
// unique project_key identifiers, explicit mapping precedence over a legacy
// requester, existing-owner conflict, excluded projects, project-row owner
// synchronization, audit rows, and idempotent re-run.
func TestLegacyACLBackfillOwnerMapIntegration(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	now := s.Now()
	insertHuman := func(prefix string) (uid, username string) {
		t.Helper()
		uid = task.NewID()
		username = prefix + "-" + uid[:8]
		if _, err := s.Res.ExecContext(ctx,
			"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', ?)",
			uid, username, now); err != nil {
			t.Fatalf("insert human %s: %v", prefix, err)
		}
		t.Cleanup(func() {
			_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM humans WHERE human_uid = ?", uid)
		})
		return uid, username
	}
	h1UID, h1Name := insertHuman("owner-map-a")
	h2UID, _ := insertHuman("owner-map-b")
	insertProject := func(prefix, ownerType, ownerID, createdByType, createdByID string) (uid, key string) {
		t.Helper()
		uid = task.NewID()
		key = prefix + "-" + uid[:8]
		if _, err := s.DB.ExecContext(ctx,
			"INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, owner_type, owner_id, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, 'global', NULL, 'Owner map legacy', 'active', ?, ?, ?, ?, 1, ?, ?)",
			uid, key, ownerType, ownerID, createdByType, createdByID, now, now); err != nil {
			t.Fatalf("insert project %s: %v", prefix, err)
		}
		return uid, key
	}
	pUID, _ := insertProject("map-uid", "unknown", "ghost", "system", "admin")
	pKeyUID, pKey := insertProject("map-key", "", "", "human", "h-legacy-requester")
	pExcludedUID, _ := insertProject("map-excluded", "unknown", "ghost-excluded", "system", "admin")
	pExistingUID, _ := insertProject("map-existing-owner", "human", task.NewID(), "human", "h-legacy-requester")
	existingOwner := task.NewID()
	if _, err := s.DB.ExecContext(ctx,
		"UPDATE projects SET owner_type = 'human', owner_id = ? WHERE project_uid = ?",
		existingOwner, pExistingUID); err != nil {
		t.Fatalf("set existing project owner: %v", err)
	}
	if _, err := s.DB.ExecContext(ctx,
		"INSERT INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)",
		pExistingUID, existingOwner, now, now); err != nil {
		t.Fatalf("insert existing owner: %v", err)
	}

	opts := task.LegacyACLBackfillOptions{
		OwnerMap: map[string]string{
			pUID:         h1Name,
			pKey:         h2UID,
			pExcludedUID: h1Name,
			pExistingUID: h1Name,
		},
		ExcludeProjects: []string{pExcludedUID},
	}
	readProjectOwner := func(uid string) (ownerType, ownerID string) {
		t.Helper()
		if err := s.DB.QueryRowContext(ctx,
			"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", uid).
			Scan(&ownerType, &ownerID); err != nil {
			t.Fatalf("read project owner %s: %v", uid, err)
		}
		return ownerType, ownerID
	}
	countRows := func(table, uid string) int {
		t.Helper()
		var n int
		if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE project_uid = ?", uid).Scan(&n); err != nil {
			t.Fatalf("count %s for %s: %v", table, uid, err)
		}
		return n
	}

	rep, err := s.BackfillLegacyProjectACLWithOptions(ctx, false, opts)
	if err != nil {
		t.Fatalf("dry-run owner map: %v", err)
	}
	if rep.DryRun != true || rep.Projects != 3 || rep.Excluded != 1 ||
		rep.OwnerMapEntries != 4 || rep.OwnerMapProjects != 3 ||
		rep.OwnerMapInserted != 2 || rep.OwnerMapConflicts != 1 ||
		rep.OwnerInserted != 2 || rep.AlreadyOwner != 1 ||
		rep.ExistingMemberConflicts != 1 || rep.NeedsOwner != 0 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if len(rep.OwnerMapIgnoredProjects) != 1 || rep.OwnerMapIgnoredProjects[0] != pExcludedUID {
		t.Fatalf("owner_map_ignored_projects = %v", rep.OwnerMapIgnoredProjects)
	}
	if countRows("project_members", pUID) != 0 || countRows("project_members", pKeyUID) != 0 ||
		countRows("project_acl_audit", pUID) != 0 || countRows("project_acl_audit", pKeyUID) != 0 {
		t.Fatal("dry-run wrote ACL rows")
	}

	rep, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("apply owner map: %v", err)
	}
	if rep.OwnerMapInserted != 2 || rep.OwnerInserted != 2 || rep.OwnerMapConflicts != 1 {
		t.Fatalf("apply report = %+v", rep)
	}
	var role string
	if err := s.DB.QueryRowContext(ctx,
		"SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = ?", pUID, h1UID).
		Scan(&role); err != nil || role != "owner" {
		t.Fatalf("pUID owner role = %q err=%v", role, err)
	}
	if err := s.DB.QueryRowContext(ctx,
		"SELECT role FROM project_members WHERE project_uid = ? AND principal_uid = ?", pKeyUID, h2UID).
		Scan(&role); err != nil || role != "owner" {
		t.Fatalf("pKeyUID owner role = %q err=%v", role, err)
	}
	if got := countRows("project_members", pExcludedUID); got != 0 {
		t.Fatalf("excluded project received %d member rows", got)
	}
	if got := countRows("project_members", pExistingUID); got != 1 {
		t.Fatalf("existing owner project members = %d, want only the existing owner", got)
	}
	var existingMapOwner int
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM project_members WHERE project_uid = ? AND principal_uid = ?", pExistingUID, h1UID).
		Scan(&existingMapOwner); err != nil || existingMapOwner != 0 {
		t.Fatalf("mapped human overwrote existing owner: count=%d err=%v", existingMapOwner, err)
	}
	ownerType, ownerID := readProjectOwner(pUID)
	if ownerType != "human" || ownerID != h1UID {
		t.Fatalf("pUID project owner = %q/%q, want human/%q", ownerType, ownerID, h1UID)
	}
	ownerType, ownerID = readProjectOwner(pKeyUID)
	if ownerType != "human" || ownerID != h2UID {
		t.Fatalf("pKeyUID project owner = %q/%q, want human/%q", ownerType, ownerID, h2UID)
	}
	ownerType, ownerID = readProjectOwner(pExcludedUID)
	if ownerType != "unknown" || ownerID != "ghost-excluded" {
		t.Fatalf("excluded project owner changed to %q/%q", ownerType, ownerID)
	}
	ownerType, ownerID = readProjectOwner(pExistingUID)
	if ownerType != "human" || ownerID != existingOwner {
		t.Fatalf("existing owner project owner changed to %q/%q", ownerType, ownerID)
	}
	if got := countRows("project_acl_audit", pUID); got != 1 {
		t.Fatalf("pUID acl.backfill.owner audit rows = %d, want 1", got)
	}
	if got := countRows("project_acl_audit", pKeyUID); got != 1 {
		t.Fatalf("pKeyUID acl.backfill.owner audit rows = %d, want 1", got)
	}
	if got := countRows("project_acl_audit", pExcludedUID); got != 0 {
		t.Fatalf("excluded project audit rows = %d", got)
	}

	rep, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("rerun owner map: %v", err)
	}
	if rep.OwnerInserted != 0 || rep.OwnerMapInserted != 0 || rep.AlreadyOwner != 3 ||
		rep.OwnerMapProjects != 3 || rep.OwnerMapConflicts != 1 || rep.ExistingMemberConflicts != 1 {
		t.Fatalf("rerun report = %+v", rep)
	}
	if got := countRows("project_members", pUID); got != 1 {
		t.Fatalf("rerun changed pUID members: %d", got)
	}
	if got := countRows("project_acl_audit", pUID); got != 1 {
		t.Fatalf("rerun changed pUID audit rows: %d", got)
	}
}

// TestLegacyACLBackfillOwnerMapFailClosedIntegration pins that tombstoned or
// unknown humans, unmatched identifiers, and ambiguous project_keys error
// before any ACL or project-owner write.
func TestLegacyACLBackfillOwnerMapFailClosedIntegration(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	now := s.Now()
	suffix := task.NewID()[:8]
	tombUID := task.NewID()
	tombName := "owner-map-tomb-" + suffix
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, '{}', ?)",
		tombUID, tombName, now); err != nil {
		t.Fatalf("insert tombstoned human: %v", err)
	}
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO human_deletions (human_uid, deleted_at, reason) VALUES (?, ?, 'test')",
		tombUID, now); err != nil {
		t.Fatalf("insert human deletion: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM human_deletions WHERE human_uid = ?", tombUID)
		_, _ = s.Res.ExecContext(context.Background(), "DELETE FROM humans WHERE human_uid = ?", tombUID)
	})
	insertProject := func(scope, teamID, key string) string {
		t.Helper()
		uid := task.NewID()
		if _, err := s.DB.ExecContext(ctx,
			"INSERT INTO projects (project_uid, project_key, owner_scope, owner_team_id, name, status, owner_type, owner_id, created_by_type, created_by_id, version, created_at, updated_at) VALUES (?, ?, ?, NULLIF(?,''), 'Owner map fail closed', 'active', 'unknown', 'ghost', 'system', 'admin', 1, ?, ?)",
			uid, key, scope, teamID, now, now); err != nil {
			t.Fatalf("insert project %s: %v", key, err)
		}
		return uid
	}
	pTomb := insertProject("global", "", "tomb-"+suffix)
	assertNoACL := func(uid string) {
		t.Helper()
		for _, table := range []string{"project_members", "project_teams", "project_acl_audit"} {
			var n int
			if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE project_uid = ?", uid).Scan(&n); err != nil {
				t.Fatalf("count %s for %s: %v", table, uid, err)
			}
			if n != 0 {
				t.Fatalf("fail-closed project %s received %d %s rows", uid, n, table)
			}
		}
	}
	_, err := s.BackfillLegacyProjectACLWithOptions(ctx, true, task.LegacyACLBackfillOptions{
		OwnerMap: map[string]string{pTomb: tombName},
	})
	if err == nil || !strings.Contains(err.Error(), "did not resolve") {
		t.Fatalf("tombstoned human error = %v", err)
	}
	assertNoACL(pTomb)
	_, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, task.LegacyACLBackfillOptions{
		OwnerMap: map[string]string{pTomb: "owner-map-missing-" + suffix},
	})
	if err == nil || !strings.Contains(err.Error(), "did not resolve") {
		t.Fatalf("unknown human error = %v", err)
	}
	assertNoACL(pTomb)
	_, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, task.LegacyACLBackfillOptions{
		OwnerMap: map[string]string{"owner-map-missing-project-" + suffix: tombName},
	})
	if err == nil || !strings.Contains(err.Error(), "did not match") {
		t.Fatalf("unmatched project error = %v", err)
	}
	assertNoACL(pTomb)
	ambiguousKey := "owner-map-ambiguous-" + suffix
	ambiguousA := insertProject("team", task.NewID(), ambiguousKey)
	ambiguousB := insertProject("team", task.NewID(), ambiguousKey)
	_, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, task.LegacyACLBackfillOptions{
		OwnerMap: map[string]string{ambiguousKey: tombName},
	})
	if err == nil || !strings.Contains(err.Error(), "matches 2") {
		t.Fatalf("ambiguous project_key error = %v", err)
	}
	assertNoACL(ambiguousA)
	assertNoACL(ambiguousB)
	ownerType, ownerID := "", ""
	if err := s.DB.QueryRowContext(ctx,
		"SELECT COALESCE(owner_type,''), COALESCE(owner_id,'') FROM projects WHERE project_uid = ?", pTomb).
		Scan(&ownerType, &ownerID); err != nil || ownerType != "unknown" || ownerID != "ghost" {
		t.Fatalf("fail-closed project owner changed to %q/%q err=%v", ownerType, ownerID, err)
	}
}
