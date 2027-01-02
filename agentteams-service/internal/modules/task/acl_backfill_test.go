package task

import (
	"context"
	"regexp"
	"slices"
	"strings"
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
			mock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ? AND NOT (COALESCE(owner_type,'') = 'human' AND COALESCE(owner_id,'') = ?)")).
				WithArgs("h1", now, uid, "h1").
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
	if rep.Excluded != 0 || rep.ExcludedProjects == nil || len(rep.ExcludedProjects) != 0 ||
		len(rep.UnmatchedExclusions) != 0 {
		t.Fatalf("default report exclusions = %+v", rep)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("apply expectations: %v", err)
	}
}

func newExclusionBackfillStore(t *testing.T) (*Store, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	work, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { work.Close() })
	res, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Close() })
	s := NewStore(work)
	s.Res = res
	s.Now = func() time.Time { return now }
	return s, workMock, resMock
}

func expectExclusionBackfillLoads(workMock, resMock sqlmock.Sqlmock, members, teams, markers *sqlmock.Rows) {
	projects := sqlmock.NewRows([]string{
		"project_uid", "project_key", "owner_scope", "owner_team_id",
		"owner_type", "owner_id", "created_by_type", "created_by_id",
	}).
		AddRow("p-probe-a", "key-probe-a", "team", "team-a", "human", "h-probe-a", "human", "h-probe-a").
		AddRow("p-probe-b", "key-probe-b", "team", "team-a", "human", "h-probe-b", "human", "h-probe-b").
		AddRow("p-keep", "key-keep", "team", "team-a", "human", "h-keep", "human", "h-keep")
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).WillReturnRows(projects)
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).WillReturnRows(members)
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).WillReturnRows(teams)
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).WillReturnRows(markers)
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams")).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}).AddRow("01TEAM", "team-a"))
}

func TestBackfillLegacyProjectACLExcludesProjects(t *testing.T) {
	s, workMock, resMock := newExclusionBackfillStore(t)
	members := sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"})
	teams := sqlmock.NewRows([]string{"project_uid", "team_uid"})
	markers := sqlmock.NewRows([]string{"project_uid"})
	expectExclusionBackfillLoads(workMock, resMock, members, teams, markers)

	rep, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), false, LegacyACLBackfillOptions{
		// UID, padded project_key, and a value matching no project.
		ExcludeProjects: []string{"p-probe-a", " key-probe-b ", "missing-key"},
	})
	if err != nil {
		t.Fatalf("dry-run with exclusions: %v", err)
	}
	if !rep.DryRun || rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if want := []string{"p-probe-a", "p-probe-b"}; !slices.Equal(rep.ExcludedProjects, want) {
		t.Fatalf("excluded_projects = %v, want %v", rep.ExcludedProjects, want)
	}
	if want := []string{"missing-key"}; !slices.Equal(rep.UnmatchedExclusions, want) {
		t.Fatalf("unmatched_exclusions = %v, want %v", rep.UnmatchedExclusions, want)
	}
	if len(rep.Actions) != 2 {
		t.Fatalf("actions = %+v", rep.Actions)
	}
	for _, a := range rep.Actions {
		if a.ProjectUID != "p-keep" {
			t.Fatalf("excluded project received action: %+v", a)
		}
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work dry-run wrote unexpectedly: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res dry-run expectations: %v", err)
	}
}

func TestBackfillLegacyProjectACLExcludeApplyIdempotent(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	opts := LegacyACLBackfillOptions{ExcludeProjects: []string{"p-probe-a", "key-probe-b"}}

	// First apply: only the non-excluded project may receive owner/team rows.
	s, workMock, resMock := newExclusionBackfillStore(t)
	expectExclusionBackfillLoads(workMock, resMock,
		sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}),
		sqlmock.NewRows([]string{"project_uid", "team_uid"}),
		sqlmock.NewRows([]string{"project_uid"}))
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)")).
		WithArgs("p-keep", "h-keep", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	workMock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ? AND NOT (COALESCE(owner_type,'') = 'human' AND COALESCE(owner_id,'') = ?)")).
		WithArgs("h-keep", now, "p-keep", "h-keep").
		WillReturnResult(sqlmock.NewResult(0, 1))
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
		WithArgs("p-keep", "system", "acl-backfill", "acl.backfill.owner", "project", "p-keep", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	workMock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, ?)")).
		WithArgs("p-keep", "01TEAM", "workstreams/01TEAM/", "rw", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
		WithArgs("p-keep", "system", "acl-backfill", "acl.backfill.team", "project", "p-keep", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	workMock.ExpectCommit()

	rep, err := s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if rep.DryRun || rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 1 || rep.TeamInserted != 1 {
		t.Fatalf("first apply report = %+v", rep)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("first apply expectations: %v", err)
	}

	// Second apply: the kept project already has owner/team rows; no writes at
	// all are allowed, including for the still-excluded probe projects.
	s, workMock, resMock = newExclusionBackfillStore(t)
	expectExclusionBackfillLoads(workMock, resMock,
		sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}).AddRow("p-keep", "h-keep", "owner"),
		sqlmock.NewRows([]string{"project_uid", "team_uid"}).AddRow("p-keep", "01TEAM"),
		sqlmock.NewRows([]string{"project_uid"}))
	workMock.ExpectBegin()
	workMock.ExpectCommit()

	rep, err = s.BackfillLegacyProjectACLWithOptions(ctx, true, opts)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if rep.Projects != 1 || rep.Excluded != 2 || rep.OwnerInserted != 0 || rep.TeamInserted != 0 ||
		rep.AlreadyOwner != 1 || rep.AlreadyTeam != 1 || len(rep.Actions) != 0 {
		t.Fatalf("second apply report = %+v", rep)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("second apply wrote unexpectedly: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("second apply res expectations: %v", err)
	}
}

func TestPlanLegacyACLBackfillWithOwnerMap(t *testing.T) {
	projects := []legacyACLProject{
		{UID: "p-map", Key: "k-map", OwnerScope: "global", CreatedByType: "human", CreatedByID: "h-requester"},
		{UID: "p-existing-owner", Key: "k-eo", OwnerScope: "global", CreatedByType: "human", CreatedByID: "h-requester2"},
		{UID: "p-existing-role", Key: "k-er", OwnerScope: "global", CreatedByType: "system", CreatedByID: "admin"},
		{UID: "p-same-owner", Key: "k-so", OwnerScope: "global", CreatedByType: "human", CreatedByID: "h-requester3"},
	}
	members := map[string]map[string]string{
		"p-existing-owner": {"h-old": "owner"},
		"p-existing-role":  {"h-map2": "viewer"},
		"p-same-owner":     {"h-map3": "owner"},
	}
	ownerMap := map[string]string{
		"p-map":            "h-map",
		"p-existing-owner": "h-new",
		"p-existing-role":  "h-map2",
		"p-same-owner":     "h-map3",
	}
	rep := planLegacyACLBackfillWithOwnerMap(projects, members,
		map[string]map[string]bool{}, map[string]string{}, map[string]bool{}, ownerMap, true)
	if rep.OwnerMapProjects != 4 || rep.OwnerMapInserted != 1 || rep.OwnerMapConflicts != 2 {
		t.Fatalf("owner map counts = %+v", rep)
	}
	if rep.OwnerInserted != 1 || rep.AlreadyOwner != 2 || rep.ExistingMemberConflicts != 2 || rep.NeedsOwner != 1 {
		t.Fatalf("report counts = %+v", rep)
	}
	if len(rep.NeedsOwnerProjects) != 1 || rep.NeedsOwnerProjects[0] != "p-existing-role" {
		t.Fatalf("needs_owner_projects = %v", rep.NeedsOwnerProjects)
	}
	var inserts, conflicts, marks int
	for _, a := range rep.Actions {
		switch a.Action {
		case "owner.insert":
			inserts++
			if a.ProjectUID != "p-map" || a.PrincipalUID != "h-map" || a.Source != "owner_map" {
				t.Fatalf("owner insert = %+v", a)
			}
		case "owner.conflict":
			conflicts++
			if a.Source != "owner_map" || a.Reason == "" {
				t.Fatalf("owner conflict = %+v", a)
			}
			if a.ProjectUID != "p-existing-owner" && a.ProjectUID != "p-existing-role" {
				t.Fatalf("unexpected conflict project = %+v", a)
			}
		case "needs_owner.mark":
			marks++
			if a.ProjectUID != "p-existing-role" {
				t.Fatalf("needs_owner marker = %+v", a)
			}
		}
	}
	if inserts != 1 || conflicts != 2 || marks != 1 {
		t.Fatalf("actions inserts=%d conflicts=%d marks=%d: %+v", inserts, conflicts, marks, rep.Actions)
	}
}

func TestResolveLegacyOwnerMapProjects(t *testing.T) {
	projects := []legacyACLProject{
		{UID: "p-a", Key: "shared"},
		{UID: "p-b", Key: "shared"},
		{UID: "p-c", Key: "unique"},
	}
	entries, err := resolveLegacyOwnerMapProjects(projects, map[string]string{
		"p-a":    "alice",
		"unique": "h2",
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(entries) != 2 || entries[0].ProjectUID != "p-a" || entries[0].HumanRef != "alice" ||
		entries[1].ProjectUID != "p-c" || entries[1].HumanRef != "h2" {
		t.Fatalf("entries = %+v", entries)
	}

	// A project_uid match wins over another project's project_key.
	pref, err := resolveLegacyOwnerMapProjects([]legacyACLProject{
		{UID: "k-collision", Key: "other"},
		{UID: "p-other", Key: "k-collision"},
	}, map[string]string{"k-collision": "alice"})
	if err != nil || len(pref) != 1 || pref[0].ProjectUID != "k-collision" {
		t.Fatalf("project_uid preference = %+v, err=%v", pref, err)
	}
}

func TestResolveLegacyOwnerMapProjectsFailClosed(t *testing.T) {
	projects := []legacyACLProject{
		{UID: "p-a", Key: "shared"},
		{UID: "p-b", Key: "shared"},
		{UID: "p-c", Key: "unique"},
	}
	cases := []struct {
		name     string
		ownerMap map[string]string
		want     string
	}{
		{name: "unmatched", ownerMap: map[string]string{"missing": "alice"}, want: "did not match"},
		{name: "ambiguous project_key", ownerMap: map[string]string{"shared": "alice"}, want: "matches 2"},
		{name: "duplicate target", ownerMap: map[string]string{"p-c": "alice", "unique": "bob"}, want: "mapped more than once"},
		{name: "blank identifier", ownerMap: map[string]string{" ": "alice"}, want: "must not be empty"},
		{name: "blank owner", ownerMap: map[string]string{"p-a": " "}, want: "must not be empty"},
		{name: "duplicate trimmed identifier", ownerMap: map[string]string{"p-a": "alice", " p-a ": "bob"}, want: "duplicate project identifier"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveLegacyOwnerMapProjects(projects, tc.ownerMap)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestResolveLegacyOwnerMapHumans(t *testing.T) {
	entries := []legacyOwnerMapEntry{
		{ProjectUID: "p1", HumanRef: "alice"},
		{ProjectUID: "p2", HumanRef: "h-uid"},
	}
	index := map[string][]string{"alice": {"h-1"}, "h-uid": {"h-2"}}
	got, err := resolveLegacyOwnerMapHumans(entries, index)
	if err != nil {
		t.Fatalf("resolve humans: %v", err)
	}
	if got["p1"] != "h-1" || got["p2"] != "h-2" {
		t.Fatalf("resolved humans = %v", got)
	}
	if _, err := resolveLegacyOwnerMapHumans([]legacyOwnerMapEntry{{ProjectUID: "p", HumanRef: "ghost"}}, index); err == nil || !strings.Contains(err.Error(), "did not resolve") {
		t.Fatalf("unknown human error = %v", err)
	}
	ambiguous := map[string][]string{"collide": {"h-1", "h-2"}}
	if _, err := resolveLegacyOwnerMapHumans([]legacyOwnerMapEntry{{ProjectUID: "p", HumanRef: "collide"}}, ambiguous); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous human error = %v", err)
	}
}

func ownerMapProjectRows(uid, key, ownerType, ownerID, createdByType, createdByID string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"project_uid", "project_key", "owner_scope", "owner_team_id",
		"owner_type", "owner_id", "created_by_type", "created_by_id",
	}).AddRow(uid, key, "global", "", ownerType, ownerID, createdByType, createdByID)
}

const legacyHumanLookupQuery = "SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid WHERE d.human_uid IS NULL"

func TestBackfillLegacyProjectACLWithOwnerMapDryRun(t *testing.T) {
	s, workMock, resMock := newExclusionBackfillStore(t)
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id",
			"owner_type", "owner_id", "created_by_type", "created_by_id",
		}).
			AddRow("p-key", "key-key", "global", "", "human", "h-legacy", "human", "h-legacy").
			AddRow("p-uid", "key-uid", "global", "", "unknown", "ghost", "system", "admin"))
	resMock.ExpectQuery(regexp.QuoteMeta(legacyHumanLookupQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).
			AddRow("h-1", "alice").
			AddRow("h-2", "bob"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams")).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}))

	rep, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), false, LegacyACLBackfillOptions{
		OwnerMap: map[string]string{"p-uid": "alice", "key-key": "h-2"},
	})
	if err != nil {
		t.Fatalf("dry-run owner map: %v", err)
	}
	if rep.DryRun != true || rep.Projects != 2 || rep.OwnerMapEntries != 2 || rep.OwnerMapProjects != 2 ||
		rep.OwnerMapInserted != 2 || rep.OwnerInserted != 2 || rep.NeedsOwner != 0 {
		t.Fatalf("dry-run report = %+v", rep)
	}
	if len(rep.Actions) != 2 {
		t.Fatalf("actions = %+v", rep.Actions)
	}
	principals := map[string]string{}
	for _, a := range rep.Actions {
		if a.Action != "owner.insert" || a.Source != "owner_map" {
			t.Fatalf("action = %+v", a)
		}
		principals[a.ProjectUID] = a.PrincipalUID
	}
	if principals["p-uid"] != "h-1" || principals["p-key"] != "h-2" {
		t.Fatalf("resolved principals = %v", principals)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work dry-run wrote unexpectedly: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res dry-run expectations: %v", err)
	}
}

func TestBackfillLegacyProjectACLWithOwnerMapApply(t *testing.T) {
	s, workMock, resMock := newExclusionBackfillStore(t)
	now := s.Now()
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
		WillReturnRows(ownerMapProjectRows("p-map", "k-map", "unknown", "ghost", "system", "admin"))
	resMock.ExpectQuery(regexp.QuoteMeta(legacyHumanLookupQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("h-map", "alice"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams")).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}))
	workMock.ExpectBegin()
	workMock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)")).
		WithArgs("p-map", "h-map", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	workMock.ExpectExec(regexp.QuoteMeta("UPDATE projects SET owner_type = 'human', owner_id = ?, updated_at = ? WHERE project_uid = ? AND NOT (COALESCE(owner_type,'') = 'human' AND COALESCE(owner_id,'') = ?)")).
		WithArgs("h-map", now, "p-map", "h-map").
		WillReturnResult(sqlmock.NewResult(0, 1))
	workMock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
		WithArgs("p-map", "system", "acl-backfill", "acl.backfill.owner", "project", "p-map", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	workMock.ExpectCommit()

	rep, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
		OwnerMap: map[string]string{"p-map": "alice"},
	})
	if err != nil {
		t.Fatalf("apply owner map: %v", err)
	}
	if rep.DryRun || rep.OwnerMapInserted != 1 || rep.OwnerInserted != 1 || rep.OwnerMapProjects != 1 {
		t.Fatalf("apply report = %+v", rep)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("apply expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("apply res expectations: %v", err)
	}
}

func TestBackfillLegacyProjectACLWithOwnerMapIdempotent(t *testing.T) {
	s, workMock, resMock := newExclusionBackfillStore(t)
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
		WillReturnRows(ownerMapProjectRows("p-map", "k-map", "human", "h-map", "system", "admin"))
	resMock.ExpectQuery(regexp.QuoteMeta(legacyHumanLookupQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("h-map", "alice"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}).AddRow("p-map", "h-map", "owner"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams")).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}))
	workMock.ExpectBegin()
	workMock.ExpectCommit()

	rep, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
		OwnerMap: map[string]string{"k-map": "h-map"},
	})
	if err != nil {
		t.Fatalf("rerun owner map: %v", err)
	}
	if rep.OwnerInserted != 0 || rep.OwnerMapInserted != 0 || rep.AlreadyOwner != 1 ||
		rep.OwnerMapProjects != 1 || len(rep.Actions) != 0 {
		t.Fatalf("rerun report = %+v", rep)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("rerun wrote unexpectedly: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("rerun res expectations: %v", err)
	}
}

func TestBackfillLegacyProjectACLWithOwnerMapFailClosed(t *testing.T) {
	humanLookup := regexp.QuoteMeta(legacyHumanLookupQuery)
	t.Run("unknown human", func(t *testing.T) {
		s, workMock, resMock := newExclusionBackfillStore(t)
		workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
			WillReturnRows(ownerMapProjectRows("p-map", "k-map", "", "", "system", "admin"))
		resMock.ExpectQuery(humanLookup).
			WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}))
		_, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
			OwnerMap: map[string]string{"p-map": "ghost"},
		})
		if err == nil || !strings.Contains(err.Error(), "did not resolve") {
			t.Fatalf("unknown human error = %v", err)
		}
		if err := workMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unknown human wrote work rows: %v", err)
		}
		if err := resMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unknown human res expectations: %v", err)
		}
	})
	t.Run("ambiguous human", func(t *testing.T) {
		s, workMock, resMock := newExclusionBackfillStore(t)
		workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
			WillReturnRows(ownerMapProjectRows("p-map", "k-map", "", "", "system", "admin"))
		resMock.ExpectQuery(humanLookup).
			WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).
				AddRow("h-1", "collide").
				AddRow("collide", "other"))
		_, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
			OwnerMap: map[string]string{"p-map": "collide"},
		})
		if err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("ambiguous human error = %v", err)
		}
		if err := workMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("ambiguous human wrote work rows: %v", err)
		}
		if err := resMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("ambiguous human res expectations: %v", err)
		}
	})
	t.Run("unmatched project", func(t *testing.T) {
		s, workMock, resMock := newExclusionBackfillStore(t)
		workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
			WillReturnRows(ownerMapProjectRows("p-map", "k-map", "", "", "system", "admin"))
		_, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
			OwnerMap: map[string]string{"missing": "alice"},
		})
		if err == nil || !strings.Contains(err.Error(), "did not match") {
			t.Fatalf("unmatched project error = %v", err)
		}
		if err := workMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmatched project wrote work rows: %v", err)
		}
		if err := resMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmatched project res expectations: %v", err)
		}
	})
	t.Run("ambiguous project_key", func(t *testing.T) {
		s, workMock, resMock := newExclusionBackfillStore(t)
		workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
			WillReturnRows(sqlmock.NewRows([]string{
				"project_uid", "project_key", "owner_scope", "owner_team_id",
				"owner_type", "owner_id", "created_by_type", "created_by_id",
			}).
				AddRow("p-a", "shared", "global", "", "", "", "system", "admin").
				AddRow("p-b", "shared", "global", "", "", "", "system", "admin"))
		_, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), true, LegacyACLBackfillOptions{
			OwnerMap: map[string]string{"shared": "alice"},
		})
		if err == nil || !strings.Contains(err.Error(), "matches 2") {
			t.Fatalf("ambiguous project_key error = %v", err)
		}
		if err := workMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("ambiguous project_key wrote work rows: %v", err)
		}
		if err := resMock.ExpectationsWereMet(); err != nil {
			t.Fatalf("ambiguous project_key res expectations: %v", err)
		}
	})
}

func TestBackfillLegacyProjectACLWithOwnerMapExcludedProjectIgnored(t *testing.T) {
	s, workMock, resMock := newExclusionBackfillStore(t)
	workMock.ExpectQuery(regexp.QuoteMeta("FROM projects ORDER BY project_uid")).
		WillReturnRows(sqlmock.NewRows([]string{
			"project_uid", "project_key", "owner_scope", "owner_team_id",
			"owner_type", "owner_id", "created_by_type", "created_by_id",
		}).
			AddRow("p-excluded", "k-excluded", "global", "", "", "", "system", "admin").
			AddRow("p-keep", "k-keep", "global", "", "", "", "system", "admin"))
	resMock.ExpectQuery(regexp.QuoteMeta(legacyHumanLookupQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("h-1", "alice"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, principal_uid, role FROM project_members")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid", "role"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid FROM project_acl_audit WHERE action = 'acl.backfill.needs_owner'")).
		WillReturnRows(sqlmock.NewRows([]string{"project_uid"}))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams")).
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}))

	rep, err := s.BackfillLegacyProjectACLWithOptions(context.Background(), false, LegacyACLBackfillOptions{
		OwnerMap:        map[string]string{"p-excluded": "ghost-not-live", "k-keep": "alice"},
		ExcludeProjects: []string{"p-excluded"},
	})
	if err != nil {
		t.Fatalf("excluded owner map: %v", err)
	}
	if rep.Projects != 1 || rep.Excluded != 1 || rep.OwnerMapEntries != 2 || rep.OwnerMapProjects != 1 ||
		rep.OwnerMapInserted != 1 || len(rep.OwnerMapIgnoredProjects) != 1 || rep.OwnerMapIgnoredProjects[0] != "p-excluded" {
		t.Fatalf("excluded report = %+v", rep)
	}
	if len(rep.Actions) != 1 || rep.Actions[0].ProjectUID != "p-keep" || rep.Actions[0].PrincipalUID != "h-1" {
		t.Fatalf("excluded actions = %+v", rep.Actions)
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("dry-run wrote unexpectedly: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res expectations: %v", err)
	}
}
