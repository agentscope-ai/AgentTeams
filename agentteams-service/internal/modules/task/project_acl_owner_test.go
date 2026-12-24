package task

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestValidateACLOwnerHuman(t *testing.T) {
	upd := ACLUpdate{Members: []ACLMember{{PrincipalUID: "alice", Role: "owner"}}}
	if err := (&Store{}).validateACLOwnerHuman(context.Background(), upd); err != nil {
		t.Fatalf("without resources pool: %v", err)
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid")).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("01HUM", "alice"))
	if err := (&Store{Res: db}).validateACLOwnerHuman(context.Background(), upd); err != nil {
		t.Fatalf("human owner: %v", err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT h.human_uid, h.username FROM humans h LEFT JOIN human_deletions d ON d.human_uid = h.human_uid")).
		WithArgs("worker-x", "worker-x").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}))
	err = (&Store{Res: db}).validateACLOwnerHuman(context.Background(), ACLUpdate{Members: []ACLMember{{PrincipalUID: "worker-x", Role: "owner"}}})
	if !errors.Is(err, ErrOwnerMustBeHuman) {
		t.Fatalf("worker owner err = %v, want ErrOwnerMustBeHuman", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
