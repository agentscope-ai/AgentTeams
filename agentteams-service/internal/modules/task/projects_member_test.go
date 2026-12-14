package task

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestInsertProjectCreatorMember(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 23, 0, 0, 0, time.UTC)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT IGNORE INTO project_members")).
		WithArgs("p1", "alice", now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	if err := s.insertProjectCreatorMemberTx(ctx, tx, "p1", Actor{Type: "human", ID: "alice"}, now); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestInsertProjectCreatorMemberSkipsUnrepresentable(t *testing.T) {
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
	if err := s.insertProjectCreatorMemberTx(context.Background(), tx, "p1", Actor{Type: "human", ID: "@alice:matrix-local.agentteams.io:20080"}, time.Now()); err != nil {
		t.Fatalf("long MXID should be skipped, got %v", err)
	}
	if err := s.insertProjectCreatorMemberTx(context.Background(), tx, "p1", Actor{Type: "system", ID: "controller"}, time.Now()); err != nil {
		t.Fatalf("system should be skipped, got %v", err)
	}
	if err := s.insertProjectCreatorMemberTx(context.Background(), tx, "p1", Actor{Type: "team_leader", ID: "deepworker"}, time.Now()); err != nil {
		t.Fatalf("agent should be skipped (v1 human-only), got %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
