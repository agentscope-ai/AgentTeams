package task

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListProjectRoomAccessExpandsMembersAndTeams(t *testing.T) {
	workDB, workMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer workDB.Close()
	resDB, resMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer resDB.Close()
	store := NewStore(workDB)
	store.Res = resDB

	resMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRoomsQuery)).
		WillReturnRows(sqlmock.NewRows([]string{"room_id", "project_uid"}).
			AddRow("!room-a:mtx", "proj-a"))
	workMock.ExpectQuery(regexp.QuoteMeta(projectRoomInviteRefsQuery)).
		WithArgs("proj-a").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "principal_uid"}).
			AddRow("proj-a", "alice"))
	workMock.ExpectQuery(regexp.QuoteMeta("SELECT project_uid, team_uid FROM project_teams WHERE project_uid IN (?) ORDER BY project_uid, team_uid")).
		WithArgs("proj-a").
		WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}).
			AddRow("proj-a", "team-uid"))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1")).
		WithArgs("alice", "alice").
		WillReturnRows(sqlmock.NewRows([]string{"human_uid", "username"}).
			AddRow("h-alice", "alice"))
	resMock.ExpectQuery(regexp.QuoteMeta("SELECT team_uid, team_slug FROM teams WHERE team_uid = ? OR team_slug = ? LIMIT 1")).
		WithArgs("team-uid", "team-uid").
		WillReturnRows(sqlmock.NewRows([]string{"team_uid", "team_slug"}).
			AddRow("team-uid", "team-a"))

	rooms, err := store.ListProjectRoomAccess(context.Background())
	if err != nil {
		t.Fatalf("ListProjectRoomAccess: %v", err)
	}
	if len(rooms) != 1 || rooms[0].RoomID != "!room-a:mtx" || rooms[0].ProjectUID != "proj-a" {
		t.Fatalf("rooms = %+v", rooms)
	}
	wantMembers := []string{"alice", "h-alice"}
	if len(rooms[0].Members) != len(wantMembers) {
		t.Fatalf("members = %v, want %v", rooms[0].Members, wantMembers)
	}
	for i, want := range wantMembers {
		if rooms[0].Members[i] != want {
			t.Fatalf("members = %v, want %v", rooms[0].Members, wantMembers)
		}
	}
	wantTeams := []string{"team-a", "team-uid"}
	if len(rooms[0].Teams) != len(wantTeams) {
		t.Fatalf("teams = %v, want %v", rooms[0].Teams, wantTeams)
	}
	for i, want := range wantTeams {
		if rooms[0].Teams[i] != want {
			t.Fatalf("teams = %v, want %v", rooms[0].Teams, wantTeams)
		}
	}
	if err := workMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("work mock expectations: %v", err)
	}
	if err := resMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("res mock expectations: %v", err)
	}
}
