package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestNormalizeLoopPauseSources(t *testing.T) {
	got := normalizeLoopPauseSources([]string{" User ", "project", "user", "", "  ", "PROJECT"})
	want := []string{"project", "user"}
	if len(got) != len(want) {
		t.Fatalf("sources = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sources = %v, want %v", got, want)
		}
	}
}

func TestLoopPauseMetaDocument(t *testing.T) {
	base := []byte(`{"name":"proj","loop":{"goal":"g","status":"running","pause_sources":["project"],"paused_by_project":true,"tasks":[{"task_id":"t1"}]},"custom":1}`)
	decodeLoop := func(t *testing.T, raw []byte) map[string]any {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		loop, _ := doc["loop"].(map[string]any)
		if loop == nil {
			t.Fatalf("document has no loop block: %s", raw)
		}
		return loop
	}

	t.Run("pause adds a source and preserves the rest of the document", func(t *testing.T) {
		out, changed, err := loopPauseMetaDocument(base, []string{"project", "user"}, "user", true)
		if err != nil || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		loop := decodeLoop(t, out)
		if got := loop["pause_sources"]; !equalStrings(got, []string{"project", "user"}) {
			t.Fatalf("pause_sources = %v", got)
		}
		if _, ok := loop["paused_by_project"]; !ok {
			t.Fatalf("existing paused_by_project lost: %v", loop)
		}
		if loop["goal"] != "g" || loop["status"] != "running" || loop["tasks"] == nil {
			t.Fatalf("loop fields lost: %v", loop)
		}
		var doc map[string]any
		_ = json.Unmarshal(out, &doc)
		if doc["name"] != "proj" || doc["custom"] == nil {
			t.Fatalf("project fields lost: %v", doc)
		}
	})

	t.Run("resume project clears the legacy flag and keeps the user veto", func(t *testing.T) {
		out, changed, err := loopPauseMetaDocument(base, []string{"user"}, "project", false)
		if err != nil || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		loop := decodeLoop(t, out)
		if got := loop["pause_sources"]; !equalStrings(got, []string{"user"}) {
			t.Fatalf("pause_sources = %v", got)
		}
		if flag, _ := loop["paused_by_project"].(bool); flag {
			t.Fatalf("paused_by_project = %v, want false", loop["paused_by_project"])
		}
	})

	t.Run("idempotent pause is a no-op", func(t *testing.T) {
		out, changed, err := loopPauseMetaDocument(base, []string{"project"}, "user", true)
		if err != nil || changed {
			t.Fatalf("changed=%v err=%v out=%s", changed, err, out)
		}
		if string(out) != string(base) {
			t.Fatalf("no-op write changed the document: %s", out)
		}
	})

	t.Run("project without a loop block is untouched", func(t *testing.T) {
		raw := []byte(`{"name":"proj","status":"active"}`)
		out, changed, err := loopPauseMetaDocument(raw, []string{"user"}, "user", true)
		if err != nil || changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if string(out) != string(raw) {
			t.Fatalf("document changed: %s", out)
		}
	})

	t.Run("malformed document is an error, never a silent drop", func(t *testing.T) {
		if _, _, err := loopPauseMetaDocument([]byte(`{`), []string{"user"}, "user", true); err == nil {
			t.Fatal("expected decode error")
		}
	})
}

func equalStrings(got any, want []string) bool {
	raw, ok := got.([]any)
	if !ok {
		if s, ok := got.([]string); ok {
			raw = make([]any, len(s))
			for i := range s {
				raw[i] = s[i]
			}
		} else {
			return false
		}
	}
	if len(raw) != len(want) {
		return false
	}
	for i := range want {
		if raw[i] != want[i] {
			return false
		}
	}
	return true
}

func TestMirrorLoopPauseToProjectMeta(t *testing.T) {
	now := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)

	t.Run("existing loop block is updated", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(loopPauseMetaSelectSQL)).
			WithArgs("proj-1").
			WillReturnRows(sqlmock.NewRows([]string{"metadata_json"}).
				AddRow([]byte(`{"loop":{"goal":"g","pause_sources":[]}}`)))
		mock.ExpectExec(regexp.QuoteMeta(loopPauseMetaUpdateSQL)).
			WithArgs(sqlmock.AnyArg(), now, "proj-1").
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := mirrorLoopPauseToProjectMeta(context.Background(), tx, "proj-1", []string{"user"}, "user", true, now); err != nil {
			t.Fatalf("mirror: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("project without a loop block writes nothing", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(loopPauseMetaSelectSQL)).
			WithArgs("proj-1").
			WillReturnRows(sqlmock.NewRows([]string{"metadata_json"}).AddRow([]byte(`{"name":"p"}`)))
		mock.ExpectCommit()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := mirrorLoopPauseToProjectMeta(context.Background(), tx, "proj-1", []string{"user"}, "user", true, now); err != nil {
			t.Fatalf("mirror: %v", err)
		}
		_ = tx.Commit()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("missing project row is a legitimate no-op", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta(loopPauseMetaSelectSQL)).
			WithArgs("proj-x").
			WillReturnError(sql.ErrNoRows)
		mock.ExpectCommit()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := mirrorLoopPauseToProjectMeta(context.Background(), tx, "proj-x", []string{"user"}, "user", true, now); err != nil {
			t.Fatalf("mirror: %v", err)
		}
		_ = tx.Commit()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})

	t.Run("empty project uid skips the query", func(t *testing.T) {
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
		if err := mirrorLoopPauseToProjectMeta(context.Background(), tx, "", []string{"user"}, "user", true, now); err != nil {
			t.Fatalf("mirror: %v", err)
		}
		_ = tx.Commit()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet: %v", err)
		}
	})
}

// TestLoopActionMirrorsProjectMeta pins the R3-1 contract end to end on the
// store: a loop pause writes BOTH the authoritative work.loops row and the
// project meta loop.pause_sources mirror in one transaction, and the audit row
// lands in that same transaction.
func TestLoopActionMirrorsProjectMeta(t *testing.T) {
	now := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	s.Now = func() time.Time { return now }

	loopCols := []string{
		"id", "team_uid", "project_uid", "name", "goal", "trigger_json", "status", "pause_sources_json",
		"max_iterations", "current_iteration", "max_human_touch", "human_touch_used",
		"min_interval_seconds", "max_interval_seconds", "version", "created_at", "updated_at",
		"task_id", "owner_type", "owner_id", "target_kind", "target_id", "target_room_id",
		"sender_type", "sender_id", "prompt", "workflow_instance_id", "workflow_node_key",
	}
	loopRow := sqlmock.NewRows(loopCols).AddRow(
		"loop-1", "team-a", "proj-1", "loop-one", nil, []byte(`{"kind":"interval"}`), "active", []byte(`["project"]`),
		3, 0, 0, 0, 0, 0, int64(1), now, now,
		"", "", "", "", "", "", "", "", "", "", "",
	)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM loops WHERE id = \\? FOR UPDATE").
		WithArgs("loop-1").WillReturnRows(loopRow)
	mock.ExpectExec("UPDATE loops SET status = \\?, pause_sources_json = \\?, version = version \\+ 1, updated_at = \\? WHERE id = \\?").
		WithArgs("paused", sqlmock.AnyArg(), now, "loop-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(loopPauseMetaSelectSQL)).
		WithArgs("proj-1").
		WillReturnRows(sqlmock.NewRows([]string{"metadata_json"}).
			AddRow([]byte(`{"name":"proj","loop":{"goal":"g","status":"running","pause_sources":["project"],"paused_by_project":true}}`)))
	mock.ExpectExec(regexp.QuoteMeta(loopPauseMetaUpdateSQL)).
		WithArgs(sqlmock.AnyArg(), now, "proj-1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WithArgs(
		sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
	).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	got, err := s.LoopAction(context.Background(), "loop-1", "pause", "user", Actor{Type: "human", ID: "alice"})
	if err != nil {
		t.Fatalf("LoopAction: %v", err)
	}
	if got.Status != "paused" || len(got.PauseSources) != 2 {
		t.Fatalf("loop = status=%q sources=%v", got.Status, got.PauseSources)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestLoopActionMirrorFailureRollsBack pins that a project-meta mirror failure
// aborts the loop action instead of leaving the two stores divergent.
func TestLoopActionMirrorFailureRollsBack(t *testing.T) {
	now := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	s.Now = func() time.Time { return now }
	loopCols := []string{
		"id", "team_uid", "project_uid", "name", "goal", "trigger_json", "status", "pause_sources_json",
		"max_iterations", "current_iteration", "max_human_touch", "human_touch_used",
		"min_interval_seconds", "max_interval_seconds", "version", "created_at", "updated_at",
		"task_id", "owner_type", "owner_id", "target_kind", "target_id", "target_room_id",
		"sender_type", "sender_id", "prompt", "workflow_instance_id", "workflow_node_key",
	}
	loopRow := sqlmock.NewRows(loopCols).AddRow(
		"loop-1", "team-a", "proj-1", "loop-one", nil, []byte(`{}`), "active", nil,
		3, 0, 0, 0, 0, 0, int64(1), now, now,
		"", "", "", "", "", "", "", "", "", "", "",
	)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM loops WHERE id = \\? FOR UPDATE").
		WithArgs("loop-1").WillReturnRows(loopRow)
	mock.ExpectExec("UPDATE loops SET status = .*").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(loopPauseMetaSelectSQL)).
		WithArgs("proj-1").
		WillReturnRows(sqlmock.NewRows([]string{"metadata_json"}).
			AddRow([]byte(`{"loop":{"goal":"g","pause_sources":[]}}`)))
	mock.ExpectExec(regexp.QuoteMeta(loopPauseMetaUpdateSQL)).
		WillReturnError(errors.New("boom"))
	mock.ExpectRollback()

	if _, err := s.LoopAction(context.Background(), "loop-1", "pause", "user", Actor{Type: "human", ID: "alice"}); err == nil {
		t.Fatal("expected mirror failure to abort the loop action")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}
