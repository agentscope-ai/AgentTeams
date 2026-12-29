package task

// G1 round-trip tests: the controller meta.json (file protocol) keys must be
// accepted by the service meta commit, and the raw persist sub-object must be
// writable through that lane (the controller state backend commits the watch
// as part of the full document, mirroring upstream #2095 where persist lives
// inside meta.json).

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestExtractMetaCommitFieldsSpecAlias(t *testing.T) {
	tk := &Task{ID: "task-1", Title: "live title", Description: "old spec", TaskKind: "main",
		TeamID: "team-1", Status: StateInProgress, Priority: 2}
	// Protocol documents carry the description column as `spec`.
	_, _, nextDesc, _, _, _, _, _, _, _, err := extractMetaCommitFields(tk, map[string]any{
		"status": "submitted", "spec": "new spec",
	})
	if err != nil {
		t.Fatalf("extractMetaCommitFields: %v", err)
	}
	if nextDesc != "new spec" {
		t.Fatalf("nextDesc = %q, want the protocol spec alias applied", nextDesc)
	}
	// Row key wins when both are present (row is the write authority).
	_, _, nextDesc, _, _, _, _, _, _, _, err = extractMetaCommitFields(tk, map[string]any{
		"status": "submitted", "description": "row desc", "spec": "stale spec",
	})
	if err != nil {
		t.Fatalf("extractMetaCommitFields (both): %v", err)
	}
	if nextDesc != "row desc" {
		t.Fatalf("nextDesc = %q, want row description to win over spec", nextDesc)
	}
}

func TestCommitTaskMetaProtocolIdentityGuards(t *testing.T) {
	// task_id alias of the document id: mismatch rejected before any DB work.
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := metaStore(t, db)
	_, _, err = s.CommitTaskMeta(context.Background(), "task-1", map[string]any{
		"task_id": "other-task", "status": "in_progress",
	}, 5, Actor{Type: "manager", ID: "m1"})
	if err == nil {
		t.Fatal("task_id mismatch: want error")
	}
	if !stringsContains(err.Error(), "task_id") {
		t.Fatalf("task_id mismatch err = %v, want invalid_request on task_id", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("task_id mismatch must not touch the DB: %v", err)
	}

	// project_id alias of project_uid: mismatch rejected inside the tx.
	db2, mock2, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	s2 := metaStore(t, db2)
	mock2.ExpectBegin()
	mock2.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(taskRow("in_progress", 5))
	mock2.ExpectRollback()
	_, _, err = s2.CommitTaskMeta(context.Background(), "task-1", map[string]any{
		"id": "task-1", "project_id": "proj-other", "status": "in_progress",
	}, 5, Actor{Type: "manager", ID: "m1"})
	if err == nil || !stringsContains(err.Error(), "project_id") {
		t.Fatalf("project_id mismatch err = %v, want invalid_request on project_id", err)
	}
	if err := mock2.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestCommitTaskMetaPersistWritable(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := metaStore(t, db)
	curPersist := json.RawMessage(`{"mode":"follow_up","goal":"g","generation":"gen-1"}`)
	body := map[string]any{
		"id": "task-1", "project_uid": "proj-1", "status": "in_progress", "title": "live title",
		"persist": map[string]any{"mode": "follow_up", "goal": "g2", "generation": "gen-1"},
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, project_uid, parent_task_id, .* FROM tasks WHERE id").
		WillReturnRows(persistTaskRow("in_progress", 5, curPersist))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET status = ?, title = ?, description = ?, task_kind = ?, team_id = ?, main_task_id = ?, assignee_type = ?, assignee_id = ?, submission_id = ?")).
		WithArgs("in_progress", "live title", "live desc", "main", "team-1", nil, nil, nil, nil, 2, nil, metaNow, "task-1", int64(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	wantPersist, _ := json.Marshal(map[string]any{"mode": "follow_up", "goal": "g2", "generation": "gen-1"})
	mock.ExpectExec(regexp.QuoteMeta("UPDATE tasks SET persist_json = ? WHERE id = ?")).
		WithArgs(string(wantPersist), "task-1").
		WillReturnResult(sqlmock.NewResult(1, 1))
	metaCommitTail(t, mock)

	tk, etag, err := s.CommitTaskMeta(context.Background(), "task-1", body, 5, Actor{Type: "team_leader", ID: "leader-1"})
	if err != nil {
		t.Fatalf("CommitTaskMeta: %v", err)
	}
	if tk.Version != 6 {
		t.Fatalf("version = %d, want 6 (persist-only change still bumps the row version)", tk.Version)
	}
	var got map[string]any
	if err := json.Unmarshal(tk.PersistJSON, &got); err != nil {
		t.Fatalf("returned PersistJSON: %v", err)
	}
	if got["goal"] != "g2" || got["generation"] != "gen-1" {
		t.Fatalf("returned PersistJSON = %v, want the committed watch", got)
	}
	if etag == "" {
		t.Fatal("missing document ETag")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestTaskViewExposesRawPersistJSON(t *testing.T) {
	raw := json.RawMessage(`{"mode":"follow_up","goal":"g","generation":"gen-1","state":"tracking","deadline":"2020-01-01T00:00:00Z"}`)
	tk := &Task{ID: "task-1", Status: StateInProgress, TaskKind: TaskKindMain, PersistJSON: raw, Priority: 2}
	v := toView(tk)
	if len(v.PersistJSON) == 0 {
		t.Fatal("taskView must expose the raw persist_json for the r1 state backend")
	}
	var rawView, derived map[string]any
	if err := json.Unmarshal(v.PersistJSON, &rawView); err != nil {
		t.Fatalf("raw persist_json: %v", err)
	}
	if rawView["state"] != "tracking" {
		t.Fatalf("raw persist_json must stay raw (no derived state): %v", rawView)
	}
	if err := json.Unmarshal(v.Persist, &derived); err != nil {
		t.Fatalf("derived persist: %v", err)
	}
	if derived["state"] != "expired" {
		t.Fatalf("derived persist state = %v, want expired (past deadline)", derived["state"])
	}
	// No watch -> no raw field injected.
	v2 := toView(&Task{ID: "task-2", Status: StateInProgress, TaskKind: TaskKindMain})
	if len(v2.PersistJSON) != 0 {
		t.Fatalf("empty persist_json must be omitted: %s", v2.PersistJSON)
	}
}

func stringsContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
