package sess

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	kdb "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/migrations"
)

func applySessMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	files, err := migrations.SQLFiles(migrations.SessSQL, "sess")
	if err != nil {
		t.Fatalf("SQLFiles sess: %v", err)
	}
	for _, f := range files {
		stmt, err := migrations.SQL(migrations.SessSQL, "sess", f)
		if err != nil {
			t.Fatalf("SQL %s: %v", f, err)
		}
		if _, err := db.Exec(string(stmt)); err != nil {
			t.Fatalf("apply %s: %v", f, err)
		}
	}
}

// TestIntegrationSessionLifecycle runs against a real MySQL 8 / seekdb /
// OceanBase instance when AGENTTEAMS_TEST_SESS_DSN is set; CI without a DB
// server skips it.
func TestIntegrationSessionLifecycle(t *testing.T) {
	dsn := os.Getenv("AGENTTEAMS_TEST_SESS_DSN")
	if dsn == "" {
		t.Skip("AGENTTEAMS_TEST_SESS_DSN not set")
	}
	ctx := context.Background()
	sqlDB, err := kdb.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open sess DSN: %v", err)
	}
	defer sqlDB.Close()
	applySessMigrations(t, sqlDB)

	base := time.Date(2026, 12, 14, 22, 0, 0, 123456000, time.UTC)
	now := base
	store := &Store{DB: sqlDB, Now: func() time.Time { return now }}
	unique := fmt.Sprintf("%d", time.Now().UnixNano())
	gen := int64(1)
	fence := Fence{Runtime: "dsh", InstanceID: "inst-1", ProcessID: "proc-7", Generation: &gen}
	worker := "itest-worker-" + unique
	created, isNew, err := store.CreateSession(ctx, CreateSessionInput{
		WorkKey: "wk-" + unique, WorkKind: "task", WorkerIdentity: worker,
		TaskID: "task-1", TeamID: "team-1", Fence: &fence,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !isNew {
		t.Fatal("first create reported existing session")
	}
	again, isNew2, err := store.CreateSession(ctx, CreateSessionInput{
		WorkKey: "wk-" + unique, WorkKind: "task", WorkerIdentity: worker, Fence: &fence,
	})
	if err != nil {
		t.Fatalf("idempotent CreateSession: %v", err)
	}
	if isNew2 || again.SessionID != created.SessionID {
		t.Fatalf("idempotent start = %s created=%v, want %s", again.SessionID, isNew2, created.SessionID)
	}
	if created.ContentMode != ContentModePlaintext || created.RedactionState != "none" {
		t.Fatalf("default content policy = %q/%q", created.ContentMode, created.RedactionState)
	}

	e1 := IngestEvent{
		SchemaVersion: 1, EventID: "e1", Kind: KindUser, Role: "user",
		Actor: Actor{Type: "human", ID: "h1"}, Origin: Origin{Runtime: "dsh"},
		Content: []byte(`[{"type":"text","text":"hello"}]`),
	}
	e2 := IngestEvent{
		SchemaVersion: 1, EventID: "e2", Kind: KindAssistant, Role: "assistant",
		Actor: Actor{Type: "agent", ID: "w1"}, Origin: Origin{Runtime: "dsh"},
		Content: []byte(`[{"type":"text","text":"世界"}]`),
	}
	res, err := store.AppendEvents(ctx, created.SessionID, fence, []IngestEvent{e1, e2})
	if err != nil {
		t.Fatalf("AppendEvents: %v", err)
	}
	if len(res.Accepted) != 2 || res.Accepted[0].Seq != 1 || res.Accepted[1].Seq != 2 || res.LastSeq != 2 {
		t.Fatalf("append result = %+v", res)
	}
	dup, err := store.AppendEvents(ctx, created.SessionID, fence, []IngestEvent{e1, e2})
	if err != nil {
		t.Fatalf("duplicate append: %v", err)
	}
	if len(dup.Accepted) != 0 || len(dup.Duplicates) != 2 || dup.LastSeq != 2 {
		t.Fatalf("duplicate result = %+v", dup)
	}
	conflict := e1
	conflict.Content = []byte(`[{"type":"text","text":"changed"}]`)
	if _, err := store.AppendEvents(ctx, created.SessionID, fence, []IngestEvent{conflict}); !errors.Is(err, ErrEventConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	staleGen := int64(0)
	stale := Fence{Runtime: "dsh", InstanceID: "inst-1", ProcessID: "proc-7", Generation: &staleGen}
	if _, err := store.AppendEvents(ctx, created.SessionID, stale, []IngestEvent{e1}); !errors.Is(err, ErrStaleExecution) {
		t.Fatalf("stale err = %v", err)
	}

	events, err := store.ListEvents(ctx, created.SessionID, ListEventsOptions{AfterSeq: 1})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 1 || events[0].Seq != 2 || events[0].EventID != "e2" {
		t.Fatalf("events after seq 1 = %+v", events)
	}
	if string(events[0].Content) != `[{"text":"世界","type":"text"}]` {
		t.Fatalf("canonical content = %s", events[0].Content)
	}
	if err := store.RecordGap(ctx, created.SessionID, 2, 2, "redacted", "service", []byte(`{"field":"content"}`)); err != nil {
		t.Fatalf("RecordGap: %v", err)
	}
	gaps, err := store.ListGaps(ctx, created.SessionID)
	if err != nil {
		t.Fatalf("ListGaps: %v", err)
	}
	if len(gaps) != 1 || gaps[0].StartSeq != 2 || gaps[0].Reason != "redacted" {
		t.Fatalf("gaps = %+v", gaps)
	}
	export1, err := store.Export(ctx, created.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	export2, err := store.Export(ctx, created.SessionID, 0, 0)
	if err != nil {
		t.Fatalf("Export repeat: %v", err)
	}
	if !bytes.Equal(export1.EventsJSONL, export2.EventsJSONL) {
		t.Fatal("repeated export is not byte-identical")
	}
	if export1.Manifest.EventCount != 2 || export1.Manifest.EventsSHA256 != export2.Manifest.EventsSHA256 {
		t.Fatalf("export manifest = %+v", export1.Manifest)
	}
	if len(export1.Manifest.Gaps) != 1 || export1.Manifest.Gaps[0].StartSeq != 2 {
		t.Fatalf("export gaps = %+v", export1.Manifest.Gaps)
	}
	if err := store.EndSession(ctx, created.SessionID, fence); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	if _, err := store.AppendEvents(ctx, created.SessionID, fence, []IngestEvent{e1}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("append after end err = %v", err)
	}

	// Retention baseline: soft delete hides; purge removes events but keeps
	// the session tombstone; legal hold blocks both.
	retain, isNew, err := store.CreateSession(ctx, CreateSessionInput{
		WorkKey: "ret-" + unique, WorkKind: "message", WorkerIdentity: worker + "-ret", Fence: &fence,
	})
	if err != nil || !isNew {
		t.Fatalf("retention session create: created=%v err=%v", isNew, err)
	}
	if _, err := store.AppendEvents(ctx, retain.SessionID, fence, []IngestEvent{e1}); err != nil {
		t.Fatal(err)
	}
	if err := store.SoftDeleteSession(ctx, retain.SessionID, "admin", "retention test"); err != nil {
		t.Fatalf("SoftDeleteSession: %v", err)
	}
	if _, err := store.GetSession(ctx, retain.SessionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("soft-deleted get err = %v", err)
	}
	purgeTime := base.AddDate(0, 0, DefaultSoftDeleteGraceDays+1)
	purgeable, err := store.PurgeableSessions(ctx, purgeTime, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range purgeable {
		if s.SessionID == retain.SessionID {
			found = true
		}
	}
	if !found {
		t.Fatalf("soft-deleted session %s not purgeable after grace", retain.SessionID)
	}
	if err := store.PurgeSession(ctx, retain.SessionID, "admin", "retention test"); err != nil {
		t.Fatalf("PurgeSession: %v", err)
	}
	var count int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM session_events WHERE session_id = ?", retain.SessionID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("events after purge = %d", count)
	}
	held, isNew, err := store.CreateSession(ctx, CreateSessionInput{
		WorkKey: "hold-" + unique, WorkKind: "message", WorkerIdentity: worker + "-hold",
		LegalHold: true, Fence: &fence,
	})
	if err != nil || !isNew {
		t.Fatalf("legal hold create: created=%v err=%v", isNew, err)
	}
	if err := store.SoftDeleteSession(ctx, held.SessionID, "admin", "must fail"); !errors.Is(err, ErrLegalHold) {
		t.Fatalf("legal hold soft delete err = %v", err)
	}
}
