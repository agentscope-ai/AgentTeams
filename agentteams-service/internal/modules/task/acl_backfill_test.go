package task

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPlanLegacyACLBackfill(t *testing.T) {
	projects := []legacyACLProject{
		{UID: "p-human", Key: "k1", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "human", CreatedByID: "h1"},
		{UID: "p-nonhuman-team", Key: "k2", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "system", CreatedByID: "admin"},
		{UID: "p-conflict", Key: "k3", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "human", CreatedByID: "h3"},
		{UID: "p-already", Key: "k4", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "human", CreatedByID: "h4"},
		{UID: "p-global", Key: "k5", OwnerScope: "global", CreatedByType: "system", CreatedByID: "admin"},
		{UID: "p-unresolved", Key: "k6", OwnerScope: "team", OwnerTeamID: "unknown", CreatedByType: "human", CreatedByID: "h6"},
		{UID: "p-marked", Key: "k7", OwnerScope: "global", CreatedByType: "system", CreatedByID: "admin"},
	}
	members := map[string]map[string]string{
		"p-conflict": {"h3": "viewer"},
		"p-already":  {"h4": "owner"},
	}
	teams := map[string]map[string]bool{
		"p-already": {"01TEAM": true},
	}
	teamRefs := map[string]string{"team-a": "01TEAM", "01TEAM": "01TEAM"}
	marked := map[string]bool{"p-marked": true}
	rep := planLegacyACLBackfill(projects, members, teams, teamRefs, marked, true)
	if rep.Projects != 7 || rep.OwnerInserted != 2 || rep.TeamInserted != 3 ||
		rep.AlreadyOwner != 1 || rep.AlreadyTeam != 1 || rep.NeedsOwner != 4 ||
		rep.NeedsTeam != 1 || rep.ExistingMemberConflicts != 1 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
	if len(rep.NeedsOwnerProjects) != 4 {
		t.Fatalf("needs_owner projects = %v", rep.NeedsOwnerProjects)
	}
	var ownerInsert, teamInsert, needsMark, conflict, unresolved int
	for _, a := range rep.Actions {
		switch a.Action {
		case "owner.insert":
			ownerInsert++
		case "team.insert":
			teamInsert++
			if a.AccessMode != "rw" || a.WorkspaceScope != "workstreams/01TEAM/" {
				t.Fatalf("team action = %+v", a)
			}
		case "needs_owner.mark":
			needsMark++
		case "owner.conflict":
			conflict++
		case "team.unresolved":
			unresolved++
		}
	}
	if ownerInsert != 2 || teamInsert != 3 || needsMark != 3 || conflict != 1 || unresolved != 1 {
		t.Fatalf("actions owner=%d team=%d mark=%d conflict=%d unresolved=%d: %+v", ownerInsert, teamInsert, needsMark, conflict, unresolved, rep.Actions)
	}
	if rep.Actions[0].Action != "owner.insert" || rep.Actions[0].PrincipalUID != "h1" {
		t.Fatalf("first action = %+v", rep.Actions[0])
	}
}

func TestPlanLegacyACLBackfillIdempotent(t *testing.T) {
	projects := []legacyACLProject{
		{UID: "p1", Key: "k1", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "human", CreatedByID: "h1"},
		{UID: "p2", Key: "k2", OwnerScope: "team", OwnerTeamID: "team-a", CreatedByType: "system", CreatedByID: "admin"},
	}
	// State after the first apply: owner + team rows exist and the
	// needs_owner marker is present.
	members := map[string]map[string]string{"p1": {"h1": "owner"}}
	teams := map[string]map[string]bool{"p1": {"01TEAM": true}, "p2": {"01TEAM": true}}
	marked := map[string]bool{"p2": true}
	teamRefs := map[string]string{"team-a": "01TEAM"}
	rep := planLegacyACLBackfill(projects, members, teams, teamRefs, marked, true)
	if rep.OwnerInserted != 0 || rep.TeamInserted != 0 {
		t.Fatalf("rerun planned inserts: %+v", rep)
	}
	for _, a := range rep.Actions {
		switch a.Action {
		case "owner.insert", "team.insert", "needs_owner.mark":
			t.Fatalf("rerun emitted a write action: %+v", a)
		}
	}
	if rep.NeedsOwner != 1 || rep.AlreadyOwner != 1 || rep.AlreadyTeam != 2 {
		t.Fatalf("rerun counts = %+v", rep)
	}
}

func TestBackfillLegacyProjectACLDryRunAndApply(t *testing.T) {
	const uid = "p-legacy"
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	newStore := func(t *testing.T, apply bool) (*Store, sqlmock.Sqlmock) {
		t.Helper()
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		s := NewStore(db)
		s.Now = func() time.Time { return now }
		mock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
			WillReturnRows(sqlmock.NewRows([]string{"project_uid", "project_key", "owner_scope", "owner_team_id", "owner_type", "owner_id", "created_by_type", "created_by_id"}).
				AddRow(uid, "k", "global", "", "human", "h1", "human", "h1"))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).
			WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).
			WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).
			WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
		if apply {
			mock.ExpectBegin()
			mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)")).
				WithArgs(uid, "h1", now, now).
				WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
				WithArgs(uid, "system", "acl-backfill", "acl.backfill.owner", "project", uid, sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
				WillReturnResult(sqlmock.NewResult(1, 1))
			mock.ExpectCommit()
		}
		return s, mock
	}

	s, mock := newStore(t, false)
	rep, err := s.BackfillLegacyProjectACL(context.Background(), false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !rep.DryRun || rep.OwnerInserted != 1 || len(rep.Actions) != 1 || rep.Actions[0].Action != "owner.insert" {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("dry-run wrote unexpectedly: %v", err)
	}

	s, mock = newStore(t, true)
	rep, err = s.BackfillLegacyProjectACL(context.Background(), true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if rep.DryRun || rep.OwnerInserted != 1 {
		t.Fatalf("apply report = %+v", rep)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("apply expectations: %v", err)
	}
}
