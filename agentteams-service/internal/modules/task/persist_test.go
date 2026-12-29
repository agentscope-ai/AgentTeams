package task

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func persistTaskRow(status string, version int64, persistJSON []byte) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{
		"id", "project_uid", "parent_task_id", "executing_team_id", "title", "description", "status", "priority",
		"assignee_type", "assignee_id", "creator_type", "creator_id", "blocked_reason", "submission_id", "attempt", "version",
		"decision_class", "submitted_by_type", "submitted_by_id", "submitted_at", "result_status", "result_json",
		"result_digest", "cancel_reason", "replacement_task_id", "cancelled_at", "decision_status", "created_at",
		"updated_at", "lease_id", "lease_holder_type", "lease_holder_id", "lease_until",
		"checklist_json", "checklist_done", "checklist_total",
		"task_kind", "team_id", "main_task_id", "scope_type", "scope_id",
		"reviewers_json", "max_review_rounds", "review_status", "review_round",
		"workflow_instance_id", "workflow_node_key",
		"metadata_json", "retry_of_task_id", "source_event_id", "final_recipient_type", "final_recipient_id", "dispatch_agent_id", "acceptance_ref", "persist_json",
	}).AddRow(
		"task-1", "proj-1", nil, nil, "live title", "live desc", status, 2,
		nil, nil, nil, nil, nil, nil, 1, version,
		"", "", "", nil, "", []byte("null"), "", "dup", "task-2", plannerNow, "", plannerNow, plannerNow,
		nil, nil, nil, nil, nil, 0, 0,
		"main", "team-1", "", "team", "team-1",
		[]byte("[]"), 3, "none", 0,
		"", "",
		[]byte("null"), "", "", "", "", "", "", persistJSON,
	)
	return rows
}

var persistNow = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

func TestPersistPausedDerivation(t *testing.T) {
	past := persistNow.Add(-time.Hour).Format(time.RFC3339Nano)
	future := persistNow.Add(time.Hour).Format(time.RFC3339Nano)
	cases := []struct {
		name   string
		task   *Task
		want   bool
		wantSt string
	}{
		{"budget_reached pauses", &Task{TaskKind: "main", Status: StateInProgress, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"budget_reached","generation":"g1"}`)}, true, "paused"},
		{"deadline passed pauses", &Task{TaskKind: "main", Status: StateAssigned, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"tracking","deadline":"` + past + `"}`)}, true, "paused"},
		{"unparsable deadline counts expired", &Task{TaskKind: "main", Status: StateAssigned, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"tracking","deadline":"bogus"}`)}, true, "paused"},
		{"future deadline not paused", &Task{TaskKind: "main", Status: StateAssigned, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"tracking","deadline":"` + future + `"}`)}, false, "assigned"},
		{"execution kind never paused", &Task{TaskKind: "execution", Status: StateAssigned, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"budget_reached"}`)}, false, "assigned"},
		{"terminal never paused", &Task{TaskKind: "main", Status: StateCompleted, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"budget_reached"}`)}, false, "completed"},
		{"no watch not paused", &Task{TaskKind: "main", Status: StateInProgress}, false, "in_progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := persistPausedTask(tc.task, persistNow); got != tc.want {
				t.Fatalf("persistPausedTask = %v, want %v", got, tc.want)
			}
			if got := taskPublicStatus(tc.task, persistNow); got != tc.wantSt {
				t.Fatalf("taskPublicStatus = %q, want %q", got, tc.wantSt)
			}
		})
	}
}

func TestPersistViewExpiredDerivation(t *testing.T) {
	w, _ := parsePersistWatch(json.RawMessage(`{"mode":"follow_up","state":"tracking","deadline":"2026-12-29T11:00:00Z","generation":"g1"}`))
	got := persistView(w, persistNow)
	if got == nil || got.State != "expired" {
		t.Fatalf("persistView state = %+v, want expired", got)
	}
	if w.State != "tracking" {
		t.Fatalf("persistView mutated the stored watch: %+v", w)
	}
	budget, _ := parsePersistWatch(json.RawMessage(`{"mode":"follow_up","state":"budget_reached","deadline":"2026-12-29T11:00:00Z"}`))
	if persistView(budget, persistNow).State != "budget_reached" {
		t.Fatal("budget_reached must not be rewritten to expired")
	}
}

func TestSetPersistGenerationCASAndLimits(t *testing.T) {
	// Stale generation → 409 persist conflict, no write.
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("task-1").
		WillReturnRows(persistTaskRow("in_progress", 3, json.RawMessage(`{"mode":"follow_up","goal":"g","generation":"gen-A","state":"pending"}`)))
	mock.ExpectRollback()
	_, err = s.SetPersist(context.Background(), "task-1", PersistInput{Mode: "follow_up", Goal: "g", Generation: "gen-B"}, Actor{Type: "human", ID: "h1"}, 3)
	if !errors.Is(err, ErrPersistConflict) {
		t.Fatalf("err = %v, want ErrPersistConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSetPersistBudgetRequiresLangfuse(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db) // LangfuseConfigured=false
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("task-1").
		WillReturnRows(persistTaskRow("in_progress", 3, nil))
	mock.ExpectRollback()
	budget := int64(1000)
	_, err = s.SetPersist(context.Background(), "task-1", PersistInput{Mode: "follow_up", Goal: "g", MaxTokens: &budget}, Actor{Type: "human", ID: "h1"}, 3)
	if !errors.Is(err, ErrPersistConflict) || !strings.Contains(err.Error(), "Langfuse") {
		t.Fatalf("err = %v, want Langfuse persist conflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTransitionPersistFenceRejectsDispatch(t *testing.T) {
	// A paused main task refuses assign (dispatch); submit stays allowed
	// by design (fence applies only to assign/start/reject).
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := fixedStore(t, db)
	stopped := json.RawMessage(`{"mode":"follow_up","state":"budget_reached","generation":"g1"}`)
	for _, action := range []Action{ActionAssign, ActionStart, ActionReject} {
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ? FOR UPDATE")).WithArgs("task-1").
			WillReturnRows(persistTaskRow("assigned", 3, stopped))
		mock.ExpectRollback()
		_, err := s.Transition(context.Background(), "task-1", action, Actor{Type: "human", ID: "h1"}, TransitionOpts{})
		if !errors.Is(err, ErrPersistPaused) {
			t.Fatalf("%s: err = %v, want ErrPersistPaused", action, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestLoopsWriteFrozen(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/internal/v1/loops"},
		{http.MethodPost, "/internal/v1/loops/l1/resume"},
		{http.MethodPost, "/internal/v1/loops/l1/trigger"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.Header.Set("X-Atf-Actor-Type", "human")
		req.Header.Set("X-Atf-Actor", "h1")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusGone {
			t.Fatalf("%s %s: status=%d body=%s, want 410", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

func TestToViewDerivesPausedStatus(t *testing.T) {
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	tk := &Task{ID: "t1", TaskKind: "main", Status: StateInProgress, PersistJSON: json.RawMessage(`{"mode":"follow_up","state":"tracking","deadline":"` + past + `"}`)}
	v := toView(tk)
	if v.Status != "paused" {
		t.Fatalf("view status = %q, want paused", v.Status)
	}
	var p map[string]any
	if err := json.Unmarshal(v.Persist, &p); err != nil || p["state"] != "expired" {
		t.Fatalf("view persist = %s (err %v), want derived expired", v.Persist, err)
	}
	if tk.Status != StateInProgress {
		t.Fatal("toView must not mutate the canonical status")
	}
}
