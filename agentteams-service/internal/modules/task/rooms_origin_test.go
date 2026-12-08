package task

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestResolveTaskOriginRoom pins the D1 rooms provenance resolution on
// the create path: the explicit typed field wins, then the legacy
// protocol meta.json residual shapes (room_id / source_room_id /
// task_origin.room_id). Malformed residuals never fail the create -
// the task proceeds unbound. Documents are built with json.Marshal so
// no nested string literals are needed.
func TestResolveTaskOriginRoom(t *testing.T) {
	doc := func(fields ...string) string {
		m := map[string]any{}
		for i := 0; i+1 < len(fields); i += 2 {
			m[fields[i]] = fields[i+1]
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	nested := func() string {
		b, _ := json.Marshal(map[string]any{"task_origin": map[string]any{"room_id": "!to:mx"}})
		return string(b)
	}
	cases := []struct {
		name     string
		explicit string
		meta     string
		want     string
	}{
		{"explicit wins over document", "!explicit:mx", doc("room_id", "!doc:mx"), "!explicit:mx"},
		{"legacy task meta room_id", "", doc("room_id", "!doc:mx"), "!doc:mx"},
		{"controller handoff source_room_id", "", doc("source_room_id", "!src:mx"), "!src:mx"},
		{"controller handoff task_origin.room_id", "", nested(), "!to:mx"},
		{"room_id beats source_room_id", "", doc("room_id", "!r:mx", "source_room_id", "!s:mx"), "!r:mx"},
		{"no room anywhere", "", doc("title", "x"), ""},
		{"empty meta", "", "", ""},
		{"null meta", "", "null", ""},
		{"garbage meta", "", "not-json", ""},
		{"whitespace explicit is blank", "   ", doc("room_id", "!doc:mx"), "!doc:mx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveTaskOriginRoom(tc.explicit, json.RawMessage([]byte(tc.meta)))
			if got != tc.want {
				t.Fatalf("resolveTaskOriginRoom(%q, %s) = %q, want %q", tc.explicit, tc.meta, got, tc.want)
			}
		})
	}
}

// TestCreateTaskPersistsOriginRoomID pins the create-path write of
// tasks.origin_room_id (16-data-model section 4.4 rule 5): the room a
// task is discussed in must reach the column in the same INSERT as the
// task row.
func TestCreateTaskPersistsOriginRoomID(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO tasks")).
		WithArgs(
			"task-29", nil, nil, nil, // id / project_uid / parent_task_id / executing_team_id
			"main", nil, nil, "team", nil, // task_kind / team_id / main_task_id / scope_type / scope_id
			"room bound", nil, "planned", 0, // title / description / status / priority
			nil, nil, "user", "u1", "r4", // assignee_type / assignee_id / creator_type / creator_id / decision_class
			metaNow, metaNow, // created_at / updated_at
			nil, nil, nil, nil, nil, // retry_of / source_event / final_recipient_type / final_recipient_id / dispatch_agent
			"!r1:matrix", // origin_room_id (D1 rooms)
			nil,          // metadata_json (not supplied here)
		).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO task_events")).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	created, err := s.Create(context.Background(), &Task{ID: "task-29", Title: "room bound", CreatorType: "user", CreatorID: "u1", OriginRoomID: "!r1:matrix"}, Actor{Type: "user", ID: "u1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.OriginRoomID != "!r1:matrix" {
		t.Fatalf("returned row OriginRoomID = %q, want %q", created.OriginRoomID, "!r1:matrix")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
