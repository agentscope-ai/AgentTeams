// F1 store-level tests: loop interrupts, team-scoped read (cross-team 404)
// and the event timeline keyset pagination.
package task

import (
	"context"
	"database/sql"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// Loop interrupts and loop-blocked next suppression.
func TestProjectWorkflowViewLoopInterrupts(t *testing.T) {
	cases := []struct {
		name        string
		loopStatus  string
		loopPaused  bool
		wantNext    bool
		wantLoopVal string
	}{
		{"waiting user parks dispatch", "waiting_user", false, false, "waiting for human decision"},
		{"blocked loop", "blocked", false, false, "blocked"},
		{"completed loop", "completed", false, false, ""},
		{"pause source vetoes next", "running", true, false, ""},
		{"active loop dispatches", "running", false, true, ""},
	}
	for _, tc := range cases {
		facts := WorkflowViewFacts{
			ProjectKey: "p", Status: "active", PlanType: "loop",
			LoopStatus: tc.loopStatus, LoopPaused: tc.loopPaused,
			Nodes: []viewNodeFacts{{NodeKey: "l1", Title: "L1", State: "planned"}},
		}
		_, _, next, interrupts, _ := ProjectWorkflowView(facts)
		if tc.wantNext && len(next) != 1 {
			t.Fatalf("%s: next = %v, want [l1]", tc.name, next)
		}
		if !tc.wantNext && len(next) != 0 {
			t.Fatalf("%s: next = %v, want none", tc.name, next)
		}
		if tc.wantLoopVal == "" {
			for _, i := range interrupts {
				if i.ID == "loop" {
					t.Fatalf("%s: unexpected loop interrupt %+v", tc.name, i)
				}
			}
		} else {
			found := false
			for _, i := range interrupts {
				if i.ID == "loop" && i.Value == tc.wantLoopVal {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: loop interrupt missing in %+v", tc.name, interrupts)
			}
		}
	}
}

// Cross-team read: a project owned by another team is ErrNotFound (404
// hides existence); the owning team reads normally.
func TestGetProjectWorkflowForTeam(t *testing.T) {
	t.Run("cross team is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM workflow_instances wi JOIN projects").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "owner"}).AddRow("inst-1", "team-a"))
		if _, err := s.GetProjectWorkflowForTeam(context.Background(), "p1", "team-b"); err != ErrNotFound {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("owning team reads", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM workflow_instances wi JOIN projects").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "owner"}).AddRow("inst-1", "team-a"))
		mock.ExpectQuery("SELECT status, version FROM workflow_instances").
			WithArgs("inst-1").
			WillReturnRows(sqlmock.NewRows([]string{"status", "version"}).AddRow("active", int64(1)))
		mock.ExpectQuery("FROM workflow_nodes").
			WithArgs("inst-1").
			WillReturnRows(sqlmock.NewRows([]string{"node_key", "title", "status", "task_id", "config_json", "node_type", "child_instance_id"}))
		mock.ExpectQuery("FROM workflow_edges").
			WithArgs("inst-1").
			WillReturnRows(sqlmock.NewRows([]string{"from_node", "to_node"}))
		mock.ExpectQuery("FROM projects WHERE project_uid").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"project_key", "name", "status", "metadata_json"}).AddRow("k1", "T", "active", "{}"))
		mock.ExpectQuery("FROM loops WHERE project_uid").
			WithArgs("p1").
			WillReturnError(sql.ErrNoRows)
		view, err := s.GetProjectWorkflowForTeam(context.Background(), "p1", "team-a")
		if err != nil {
			t.Fatalf("GetProjectWorkflowForTeam: %v", err)
		}
		if view.InstanceID != "inst-1" || view.ProjectID != "k1" {
			t.Fatalf("view = %+v", view)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}

// Event timeline: keyset pagination by seq, bounded and ascending; the
// team partition applies here too.
func TestListWorkflowEvents(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)

	t.Run("paginates by seq", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM workflow_instances wi JOIN projects").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "owner"}).AddRow("inst-1", "team-a"))
		mock.ExpectQuery("FROM workflow_events WHERE instance_id").
			WithArgs("inst-1", int64(3), 2).
			WillReturnRows(sqlmock.NewRows([]string{"event_id", "seq", "event_type", "node_key", "from_status", "to_status", "actor_type", "actor_id", "task_event_id", "payload_json", "source", "created_at"}).
				AddRow("ev-4", int64(4), "node_transition", "n1", "planned", "assigned", "system", "import", nil, `{"x":1}`, "import", now).
				AddRow("ev-5", int64(5), "node_transition", "n2", "planned", "completed", "worker", "w1", nil, "", "live", now))
		events, err := s.ListWorkflowEvents(context.Background(), "p1", "team-a", 3, 2)
		if err != nil {
			t.Fatalf("ListWorkflowEvents: %v", err)
		}
		if len(events) != 2 || events[0].Seq != 4 || events[1].Seq != 5 {
			t.Fatalf("events = %+v", events)
		}
		if string(events[0].Payload) != `{"x":1}` {
			t.Fatalf("payload = %s", events[0].Payload)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("cross team is 404", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		s := &Store{DB: db}
		mock.ExpectQuery("FROM workflow_instances wi JOIN projects").
			WithArgs("p1").
			WillReturnRows(sqlmock.NewRows([]string{"instance_id", "owner"}).AddRow("inst-1", "team-a"))
		if _, err := s.ListWorkflowEvents(context.Background(), "p1", "team-b", 0, 0); err != ErrNotFound {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}
