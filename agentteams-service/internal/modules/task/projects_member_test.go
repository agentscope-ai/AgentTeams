package task

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestSeedProjectACLHumanOwner pins the creation seeds: the human owner row,
// a different human creator as admin, and the owner-team rw grant with its
// workspace scope — plus the acl.create audit row, all in the create tx.
func TestSeedProjectACLHumanOwner(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)")).
		WithArgs("p1", "alice", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'admin', 1, ?, ?)")).
		WithArgs("p1", "bob", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, 'rw', 1, ?, ?)")).
		WithArgs("p1", "team-uid", "workstreams/team-uid/", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
		WithArgs("p1", "human", "bob", "acl.create", "project", "p1", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	p := &Project{UID: "p1", OwnerScope: "team", OwnerTeamID: "team-uid", OwnerHumanUID: "alice"}
	if err := s.seedProjectACLTx(ctx, tx, p, Actor{Type: "human", ID: "bob"}, "alice", "bob", now); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestSeedProjectACLSkipsNonHumanAndLong pins the non-fabrication rule: no
// owner/admin row is invented for a missing or unrepresentable human id,
// and a global project gets no team grant.
func TestSeedProjectACLSkipsNonHumanAndLong(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectCommit()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	p := &Project{UID: "p2", OwnerScope: "global"}
	if err := s.seedProjectACLTx(ctx, tx, p, Actor{Type: "system", ID: "controller"}, "", "", now); err != nil {
		t.Fatalf("global ownerless seed: %v", err)
	}
	if err := s.seedProjectACLTx(ctx, tx, &Project{UID: "p3", OwnerScope: "global"}, Actor{Type: "system", ID: "controller"}, "@alice:matrix-local.agentteams.io:20080", "", now); err != nil {
		t.Fatalf("long id should be skipped, got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
