package task

import (
	"context"
	"errors"
	"regexp"
	"strings"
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

// TestSeedProjectACLSkipsMissingHuman pins the non-fabrication rule: no
// owner/admin row is invented for a missing human id, and a global project
// gets no team grant.
func TestSeedProjectACLSkipsMissingHuman(t *testing.T) {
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
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestSeedProjectACLAllowsLongHumanPrincipals pins the widened actor-ref
// contract: a human name or Matrix id longer than the old 26-byte ULID
// assumption is seeded as owner/admin instead of being silently dropped.
func TestSeedProjectACLAllowsLongHumanPrincipals(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	owner := "@alice:matrix-local.agentteams.io:20080"
	creator := "@bob:matrix-local.agentteams.io:20080"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'owner', 1, ?, ?)")).
		WithArgs("p3", owner, now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, 'admin', 1, ?, ?)")).
		WithArgs("p3", creator, now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO project_acl_audit")).
		WithArgs("p3", "system", "controller", "acl.create", "project", "p3", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, now).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	if err := s.seedProjectACLTx(ctx, tx, &Project{UID: "p3", OwnerScope: "global"}, Actor{Type: "system", ID: "controller"}, owner, creator, now); err != nil {
		t.Fatalf("long principals should be seeded, got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestSeedProjectACLRejectsOverlongPrincipal pins the explicit validation
// for a principal that does not fit the widened column: the create request
// is rejected instead of writing a partial seed or dropping the grant.
func TestSeedProjectACLRejectsOverlongPrincipal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	tooLong := strings.Repeat("x", projectMemberPrincipalMaxLen+1)
	err = s.seedProjectACLTx(ctx, tx, &Project{UID: "p4", OwnerScope: "global"}, Actor{Type: "system", ID: "controller"}, tooLong, "", now)
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("err = %v, want ErrInvalidRequest", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
