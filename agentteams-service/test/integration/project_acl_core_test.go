//go:build integration

package integration

import (
	"context"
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
