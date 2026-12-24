package task

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// A2/A3 unit tests (13/30 sections 4/5): loop scope rules, the two-segment
// trigger payload, and the accepted -> delivered -> answered machine.

func TestValidLoopScope(t *testing.T) {
	cases := []struct {
		name, team, project string
		want                bool
	}{
		{"legacy team+project", "t1", "p1", true},
		{"team only", "t1", "", true},
		{"independent plan", "", "", true},
		{"project without team rejected", "", "p1", false},
	}
	for _, c := range cases {
		if got := validLoopScope(&Loop{TeamUID: c.team, ProjectUID: c.project}); got != c.want {
			t.Errorf("validLoopScope(team=%q, project=%q) = %v, want %v", c.team, c.project, got, c.want)
		}
	}
}

func TestTriggerPayloadSegments(t *testing.T) {
	l := &Loop{ID: "loop-1", TargetKind: "worker", TargetID: "worker-9", TargetRoomID: "!room:mx", SenderType: "agent", SenderID: "agent-1", Prompt: "check the board", TaskID: "task-9"}
	occ := &Occurrence{ID: "occ-1", WindowStart: plannerNow}
	it := &Iteration{ID: "it-1", N: 2, DispatchRef: "ref-1"}
	p := triggerPayload(l, occ, it, "exec-task-9")
	msg := p["message"].(map[string]any)
	disp := p["dispatch"].(map[string]any)
	if msg["room_id"] != "!room:mx" || msg["sender_type"] != "agent" || msg["sender_id"] != "agent-1" || msg["prompt"] != "check the board" {
		t.Errorf("message segment = %v", msg)
	}
	if disp["target_kind"] != "worker" || disp["target_id"] != "worker-9" || disp["task_id"] != "exec-task-9" || disp["dispatch_ref"] != "ref-1" {
		t.Errorf("dispatch segment = %v", disp)
	}
	legacy := triggerPayload(&Loop{ID: "loop-2"}, &Occurrence{ID: "occ-2"}, &Iteration{ID: "it-2"}, "")
	if legacy["message"] == nil || legacy["dispatch"] == nil {
		t.Error("legacy loop must still carry both (empty) segments")
	}
}

func occurrenceRow17(status, taskID string, deliveredAt any) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "loop_id", "trigger_kind", "window_start", "window_end", "status", "attempt", "lease_until", "created_at", "updated_at",
		"task_id", "sender_type", "sender_id", "room_id", "owner_type", "owner_id", "delivered_at",
	}).AddRow("occ-1", "loop-1", "manual", plannerNow, nil, status, 1, nil, plannerNow, plannerNow,
		taskID, "agent", "agent-1", "!room:mx", "user", "h-1", deliveredAt)
}

func TestOccurrenceStateMachine(t *testing.T) {
	cases := []struct {
		name, from, to, wantErr string
	}{
		{"accepted to delivered ok", "accepted", "delivered", ""},
		{"accepted to answered ok", "accepted", "answered", ""},
		{"delivered to answered ok", "delivered", "answered", ""},
		{"pending to delivered rejected", "pending", "delivered", "transition"},
		{"pending to answered rejected", "pending", "answered", "transition"},
		{"delivered to delivered rejected", "delivered", "delivered", "transition"},
		{"answered is terminal", "answered", "answered", "transition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s := fixedStore(t, db)
			mock.ExpectBegin()
			mock.ExpectQuery(regexp.QuoteMeta("FROM loop_occurrences WHERE id = ? FOR UPDATE")).
				WithArgs("occ-1").
				WillReturnRows(sqlmock.NewRows([]string{"status", "task_id"}).AddRow(c.from, ""))
			if c.wantErr == "" {
				if c.to == "answered" {
					// 13/30 section 5: an unknown execution task is a
					// controller-side reference (sql.ErrNoRows is accepted).
					mock.ExpectQuery(regexp.QuoteMeta("SELECT status FROM tasks WHERE id = ?")).
						WithArgs("task-x").
						WillReturnError(sql.ErrNoRows)
				}
				mock.ExpectExec(regexp.QuoteMeta("UPDATE loop_occurrences SET status")).
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(l.project_uid,''), COALESCE(l.team_uid,'') FROM loop_occurrences o JOIN loops l ON l.id = o.loop_id WHERE o.id = ?")).
					WithArgs("occ-1").
					WillReturnRows(sqlmock.NewRows([]string{"project_uid", "team_uid"}).AddRow("p-1", "t-1"))
				mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
				mock.ExpectCommit()
				var deliveredAt any
				if c.to == "delivered" {
					deliveredAt = plannerNow
				}
				mock.ExpectQuery(regexp.QuoteMeta("FROM loop_occurrences WHERE id = ?")).
					WithArgs("occ-1").
					WillReturnRows(occurrenceRow17(c.to, "", deliveredAt))
				o, err := s.UpdateOccurrenceStatus(context.Background(), "occ-1", c.to, "task-x", Actor{Type: "system", ID: "it"}, plannerNow)
				if err != nil {
					t.Fatalf("UpdateOccurrenceStatus: %v", err)
				}
				if o.Status != c.to {
					t.Errorf("status = %q, want %q", o.Status, c.to)
				}
				if c.to == "delivered" && (o.DeliveredAt == nil || !o.DeliveredAt.Equal(plannerNow)) {
					t.Error("delivered must backfill delivered_at")
				}
			} else {
				mock.ExpectRollback()
				_, err := s.UpdateOccurrenceStatus(context.Background(), "occ-1", c.to, "task-x", Actor{Type: "system", ID: "it"}, plannerNow)
				if !errors.Is(err, ErrOccurrenceTransition) {
					t.Fatalf("err = %v, want ErrOccurrenceTransition", err)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOccurrenceAnswerRequiresTerminalTask(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM loop_occurrences WHERE id = ? FOR UPDATE")).
		WithArgs("occ-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "task_id"}).AddRow("accepted", ""))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT status FROM tasks WHERE id = ?")).
		WithArgs("task-open").
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("planned"))
	mock.ExpectRollback()
	if _, err := s.UpdateOccurrenceStatus(context.Background(), "occ-1", "answered", "task-open", Actor{Type: "system", ID: "it"}, plannerNow); !errors.Is(err, ErrOccurrenceAnswerOpen) {
		t.Fatalf("err = %v, want ErrOccurrenceAnswerOpen", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
