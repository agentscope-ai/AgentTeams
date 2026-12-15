package task

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestExpandMemberAliases(t *testing.T) {
	cases := []struct {
		name      string
		members   map[string]string
		key       string
		uid       string
		username  string
		wantAlias string
	}{
		{
			name:      "human_uid gains username",
			members:   map[string]string{"01HUM": "reader"},
			key:       "01HUM",
			uid:       "01HUM",
			username:  "alice",
			wantAlias: "alice",
		},
		{
			name:      "username gains human_uid",
			members:   map[string]string{"alice": "admin"},
			key:       "alice",
			uid:       "01HUM",
			username:  "alice",
			wantAlias: "01HUM",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery(regexp.QuoteMeta("SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1")).
				WithArgs(tc.key, tc.key).
				WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow(tc.uid, tc.username))

			acl := &ProjectACL{Members: tc.members}
			(&Store{Res: db}).expandMemberAliases(context.Background(), acl)
			if got := acl.Members[tc.wantAlias]; got != tc.members[tc.key] {
				t.Fatalf("alias role = %q, want %q", got, tc.members[tc.key])
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestExpandHumanAliases(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1")).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).AddRow("01HUM", "alice"))
	got := (&Store{Res: db}).expandHumanAliases(context.Background(), []string{"alice"})
	if len(got) != 2 || got[0] != "alice" || got[1] != "01HUM" {
		t.Fatalf("aliases = %v, want [alice 01HUM]", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if got := (&Store{}).expandHumanAliases(context.Background(), []string{"alice"}); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("no-res aliases = %v", got)
	}
}
