package sess

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func newMockStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := &Store{DB: db, Now: func() time.Time { return testNow }}
	return store, mock
}

func checkMock(t *testing.T, mock sqlmock.Sqlmock) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func sessionRow(s *Session) *sqlmock.Rows {
	rows := sqlmock.NewRows(strings.Split(sessionColumns, ", "))
	rows.AddRow(sessionValues(s)...)
	return rows
}

func sessionValues(s *Session) []driver.Value {
	var expires, archived, deleted, lastEvent driver.Value
	if s.ExpiresAt != nil {
		expires = s.ExpiresAt.UTC()
	}
	if s.ArchivedAt != nil {
		archived = s.ArchivedAt.UTC()
	}
	if s.DeletedAt != nil {
		deleted = s.DeletedAt.UTC()
	}
	if s.LastEventAt != nil {
		lastEvent = s.LastEventAt.UTC()
	}
	var generation driver.Value
	if s.CurrentGeneration != nil {
		generation = *s.CurrentGeneration
	}
	return []driver.Value{
		s.SessionID, s.SchemaVersion, s.WorkKey, s.WorkKind, s.WorkerIdentity,
		nullIfEmpty(s.ParentSessionID), nullIfEmpty(s.AgentUID), nullIfEmpty(s.HumanUID),
		nullIfEmpty(s.TeamID), nullIfEmpty(s.ProjectUID), nullIfEmpty(s.TaskID), nullIfEmpty(s.RoomID),
		nullIfEmpty(s.Title), s.Status, s.LastSeq, s.EventCount, s.ContentBytes,
		nullIfEmpty(s.CurrentRuntime), nullIfEmpty(s.CurrentInstanceID), nullIfEmpty(s.CurrentProcessID),
		generation, s.E2EERoom, s.ContentMode, s.RetentionClass, s.LegalHold, expires, archived,
		deleted, s.RedactionState, s.CreatedAt.UTC(), s.UpdatedAt.UTC(), lastEvent,
	}
}

func mockActiveSession(id string) *Session {
	gen := int64(1)
	return &Session{
		SessionID: id, SchemaVersion: 1, WorkKey: "wk", WorkKind: "task", WorkerIdentity: "worker-a",
		Status: StatusActive, CurrentRuntime: "dsh", CurrentInstanceID: "inst-1", CurrentProcessID: "proc-7",
		CurrentGeneration: &gen, ContentMode: ContentModePlaintext, RetentionClass: RetentionDefault,
		RedactionState: "none", CreatedAt: testNow, UpdatedAt: testNow,
	}
}

func TestCreateSessionIdempotentStart(t *testing.T) {
	store, mock := newMockStore(t)
	store.NewID = func(prefix string) string { return prefix + "1" }
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO sessions").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	got, created, err := store.CreateSession(context.Background(), CreateSessionInput{
		WorkKey: "wk", WorkKind: "task", WorkerIdentity: "worker-a", TaskID: "task-1", TeamID: "team-1",
		Fence: &testFence,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if !created || got.SessionID != "ses_1" || got.Status != StatusActive {
		t.Fatalf("created session = %+v, created=%v", got, created)
	}
	if got.ContentMode != ContentModePlaintext || got.RedactionState != "none" {
		t.Errorf("content mode = %q redaction = %q", got.ContentMode, got.RedactionState)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(testNow.AddDate(0, 0, DefaultRetentionDays)) {
		t.Errorf("expires_at = %v", got.ExpiresAt)
	}
	if got.CurrentRuntime != "dsh" || got.CurrentGeneration == nil || *got.CurrentGeneration != 1 {
		t.Errorf("fence = %+v", got)
	}
	checkMock(t, mock)

	// Duplicate (worker_identity, work_key) returns the existing row.
	existing := mockActiveSession("ses_existing")
	store, mock = newMockStore(t)
	store.NewID = func(prefix string) string { return prefix + "2" }
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO sessions").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+sessionColumns+" FROM sessions WHERE worker_identity = ? AND work_key = ?")).
		WithArgs("worker-a", "wk").WillReturnRows(sessionRow(existing))
	mock.ExpectCommit()
	got2, created2, err := store.CreateSession(context.Background(), CreateSessionInput{
		WorkKey: "wk", WorkKind: "task", WorkerIdentity: "worker-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created2 || got2.SessionID != "ses_existing" {
		t.Fatalf("idempotent start = %+v created=%v", got2, created2)
	}
	checkMock(t, mock)
}

func TestCreateSessionLegalHoldAndE2EE(t *testing.T) {
	store, mock := newMockStore(t)
	store.NewID = func(prefix string) string { return prefix + "1" }
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO sessions").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	got, created, err := store.CreateSession(context.Background(), CreateSessionInput{
		WorkKey: "wk2", WorkKind: "message", WorkerIdentity: "worker-a",
		E2EERoom: true, RetentionClass: RetentionLegalHold,
	})
	if err != nil || !created {
		t.Fatalf("CreateSession: created=%v err=%v", created, err)
	}
	if got.ContentMode != ContentModeMetadataOnly || got.RedactionState != "metadata_only" {
		t.Errorf("E2EE content mode = %q redaction = %q", got.ContentMode, got.RedactionState)
	}
	if !got.LegalHold || got.ExpiresAt != nil {
		t.Errorf("legal hold = %v expires = %v", got.LegalHold, got.ExpiresAt)
	}
	checkMock(t, mock)

	store, _ = newMockStore(t)
	if _, _, err := store.CreateSession(context.Background(), CreateSessionInput{
		WorkKey: "wk3", WorkKind: "message", WorkerIdentity: "worker-a",
		E2EERoom: true, ContentMode: ContentModePlaintext,
	}); !errors.Is(err, ErrPlaintextNotAllowed) {
		t.Fatalf("E2EE plaintext err = %v", err)
	}
}

func TestAppendEventsAssignsSeq(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_append")
	ev1 := testUserEvent()
	ev1.EventID = "e1"
	ev2 := testUserEvent()
	ev2.EventID = "e2"
	ev2.Kind = KindAssistant
	ev2.Role = "assistant"
	ev2.Actor = Actor{Type: "agent", ID: "w1"}
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_append").WillReturnRows(sessionRow(session))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT event_id, payload_sha256 FROM session_events WHERE session_id = ? AND event_id IN (?,?)")).
		WithArgs("ses_append", "e1", "e2").WillReturnRows(sqlmock.NewRows([]string{"event_id", "payload_sha256"}))
	mock.ExpectExec("INSERT INTO session_events").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("UPDATE sessions SET last_seq = ?").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	res, err := store.AppendEvents(context.Background(), "ses_append", testFence, []IngestEvent{ev1, ev2})
	if err != nil {
		t.Fatalf("AppendEvents: %v", err)
	}
	if len(res.Accepted) != 2 || res.Accepted[0].Seq != 1 || res.Accepted[1].Seq != 2 || res.LastSeq != 2 {
		t.Fatalf("append result = %+v", res)
	}
	if len(res.Duplicates) != 0 {
		t.Errorf("duplicates = %v", res.Duplicates)
	}
	checkMock(t, mock)
}

func TestAppendEventsDuplicateAndConflict(t *testing.T) {
	session := mockActiveSession("ses_dup")
	session.LastSeq = 2
	ev := testUserEvent()
	ev.EventID = "e1"
	norm, err := NormalizeEvent(session, testFence, ev, testNow)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := eventPayloadHash(norm)
	if err != nil {
		t.Fatal(err)
	}

	store, mock := newMockStore(t)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_dup").WillReturnRows(sessionRow(session))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT event_id, payload_sha256 FROM session_events WHERE session_id = ? AND event_id IN (?)")).
		WithArgs("ses_dup", "e1").
		WillReturnRows(sqlmock.NewRows([]string{"event_id", "payload_sha256"}).AddRow("e1", hash))
	mock.ExpectCommit()
	res, err := store.AppendEvents(context.Background(), "ses_dup", testFence, []IngestEvent{ev})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accepted) != 0 || len(res.Duplicates) != 1 || res.Duplicates[0] != "e1" || res.LastSeq != 2 {
		t.Fatalf("duplicate result = %+v", res)
	}
	checkMock(t, mock)

	// Same event_id with a different payload is a conflict, not an overwrite.
	store, mock = newMockStore(t)
	conflictEv := ev
	conflictEv.Content = json.RawMessage(`[{"type":"text","text":"different"}]`)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_dup").WillReturnRows(sessionRow(session))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT event_id, payload_sha256 FROM session_events WHERE session_id = ? AND event_id IN (?)")).
		WithArgs("ses_dup", "e1").
		WillReturnRows(sqlmock.NewRows([]string{"event_id", "payload_sha256"}).AddRow("e1", "deadbeef"))
	mock.ExpectRollback()
	if _, err := store.AppendEvents(context.Background(), "ses_dup", testFence, []IngestEvent{conflictEv}); !errors.Is(err, ErrEventConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	checkMock(t, mock)
}

func TestAppendEventsStaleFenceAndEnded(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_stale")
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_stale").WillReturnRows(sessionRow(session))
	mock.ExpectRollback()
	staleGen := int64(0)
	stale := Fence{Runtime: "dsh", InstanceID: "inst-1", ProcessID: "proc-7", Generation: &staleGen}
	if _, err := store.AppendEvents(context.Background(), "ses_stale", stale, []IngestEvent{testUserEvent()}); !errors.Is(err, ErrStaleExecution) {
		t.Fatalf("stale err = %v", err)
	}
	checkMock(t, mock)

	store, mock = newMockStore(t)
	ended := mockActiveSession("ses_ended")
	ended.Status = StatusEnded
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_ended").WillReturnRows(sessionRow(ended))
	mock.ExpectRollback()
	if _, err := store.AppendEvents(context.Background(), "ses_ended", testFence, []IngestEvent{testUserEvent()}); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("ended err = %v", err)
	}
	checkMock(t, mock)
}

func TestAppendEventsDeduplicatesWithinBatch(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_batch")
	ev := testUserEvent()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_batch").WillReturnRows(sessionRow(session))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT event_id, payload_sha256 FROM session_events WHERE session_id = ? AND event_id IN (?)")).
		WithArgs("ses_batch", "e1").WillReturnRows(sqlmock.NewRows([]string{"event_id", "payload_sha256"}))
	mock.ExpectExec("INSERT INTO session_events").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE sessions SET last_seq = ?").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	res, err := store.AppendEvents(context.Background(), "ses_batch", testFence, []IngestEvent{ev, ev})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accepted) != 1 || res.Accepted[0].Seq != 1 || len(res.Duplicates) != 1 || res.LastSeq != 1 {
		t.Fatalf("batch dedupe result = %+v", res)
	}
	checkMock(t, mock)
}

func TestEndSessionIdempotent(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_end")
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_end").WillReturnRows(sessionRow(session))
	mock.ExpectExec("UPDATE sessions SET status = ?").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := store.EndSession(context.Background(), "ses_end", testFence); err != nil {
		t.Fatal(err)
	}
	checkMock(t, mock)

	store, mock = newMockStore(t)
	ended := mockActiveSession("ses_end2")
	ended.Status = StatusEnded
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_end2").WillReturnRows(sessionRow(ended))
	mock.ExpectCommit()
	if err := store.EndSession(context.Background(), "ses_end2", testFence); err != nil {
		t.Fatal(err)
	}
	checkMock(t, mock)
}

func TestListEventsScansAndOrders(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_list")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ?")).
		WithArgs("ses_list").WillReturnRows(sessionRow(session))
	rows := sqlmock.NewRows(strings.Split(eventReadColumns, ", "))
	rows.AddRow(mockEventValues(1, "e1", `[{"type":"text","text":"first"}]`, nil)...)
	rows.AddRow(mockEventValues(2, "e2", `[{"type":"text","text":"second"}]`, nil)...)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+eventReadColumns+" FROM session_events WHERE session_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?")).
		WithArgs("ses_list", int64(0), 100).WillReturnRows(rows)
	events, err := store.ListEvents(context.Background(), "ses_list", ListEventsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Seq != 1 || events[1].Seq != 2 {
		t.Fatalf("events = %+v", events)
	}
	if string(events[0].Content) != `[{"type":"text","text":"first"}]` {
		t.Errorf("content = %s", events[0].Content)
	}
	if events[0].Visibility.Scope != "session" || events[0].Visibility.ACLTags == nil {
		t.Errorf("visibility = %+v", events[0].Visibility)
	}
	checkMock(t, mock)
}

func mockEventValues(seq int64, eventID, content string, occurred interface{}) []driver.Value {
	var occurredVal driver.Value
	if occurred != nil {
		occurredVal = occurred
	}
	return []driver.Value{
		"ses_list", seq, 1, eventID, nil, "user", "user", "human", "h1",
		nil, nil, nil, nil, content, nil, nil, int64(len(content)), false,
		nil, nil, nil, "dsh", "inst-1", "proc-7", int64(1), nil, nil, nil, nil, nil,
		nil, "session", "[]", "none", occurredVal, testNow.UTC(),
	}
}

func TestRetentionListsAndSoftDelete(t *testing.T) {
	store, mock := newMockStore(t)
	session := mockActiveSession("ses_exp")
	expires := testNow.AddDate(0, 0, -1)
	session.ExpiresAt = &expires
	mock.ExpectQuery(regexp.QuoteMeta("SELECT "+sessionColumns+" FROM sessions WHERE expires_at IS NOT NULL AND expires_at <= ? AND legal_hold = 0 AND deleted_at IS NULL AND archived_at IS NULL AND status IN ('active','ended') ORDER BY expires_at ASC, session_id ASC LIMIT ?")).
		WithArgs(testNow, 100).WillReturnRows(sessionRow(session))
	expired, err := store.ExpiredSessions(context.Background(), testNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0].SessionID != "ses_exp" {
		t.Fatalf("expired = %+v", expired)
	}
	checkMock(t, mock)

	store, mock = newMockStore(t)
	store.NewID = func(prefix string) string { return prefix + "1" }
	active := mockActiveSession("ses_soft")
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_soft").WillReturnRows(sessionRow(active))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE sessions SET status = ?, deleted_at = ?, updated_at = ? WHERE session_id = ?")).
		WithArgs(StatusDeleted, testNow, testNow, "ses_soft").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_deletions").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := store.SoftDeleteSession(context.Background(), "ses_soft", "admin", "user request"); err != nil {
		t.Fatal(err)
	}
	checkMock(t, mock)
}

func TestPurgeSessionHonorsLegalHoldAndPurges(t *testing.T) {
	store, mock := newMockStore(t)
	held := mockActiveSession("ses_hold")
	held.LegalHold = true
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_hold").WillReturnRows(sessionRow(held))
	mock.ExpectRollback()
	if err := store.PurgeSession(context.Background(), "ses_hold", "admin", "purge"); !errors.Is(err, ErrLegalHold) {
		t.Fatalf("legal hold err = %v", err)
	}
	checkMock(t, mock)

	store, mock = newMockStore(t)
	store.NewID = func(prefix string) string { return prefix + "1" }
	target := mockActiveSession("ses_purge")
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT " + sessionColumns + " FROM sessions WHERE session_id = ? FOR UPDATE")).
		WithArgs("ses_purge").WillReturnRows(sessionRow(target))
	for _, stmt := range []string{
		"DELETE FROM session_events WHERE session_id = ?",
		"DELETE FROM session_gaps WHERE session_id = ?",
		"DELETE FROM session_grants WHERE session_id = ?",
		"DELETE FROM session_handoffs WHERE session_id = ?",
	} {
		mock.ExpectExec(regexp.QuoteMeta(stmt)).WithArgs("ses_purge").WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectExec(regexp.QuoteMeta("UPDATE sessions SET status = ?, title = NULL")).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_deletions").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO session_outbox").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	if err := store.PurgeSession(context.Background(), "ses_purge", "admin", "purge"); err != nil {
		t.Fatal(err)
	}
	checkMock(t, mock)
}

func TestRetentionPolicyDefaultsAndExpiry(t *testing.T) {
	policy := RetentionPolicy{}
	if policy.hotDays() != DefaultRetentionDays || policy.softDeleteGraceDays() != DefaultSoftDeleteGraceDays {
		t.Fatalf("defaults = %+v", policy)
	}
	got := computeExpiresAt(testNow, RetentionDefault, false, 0)
	if got == nil || !got.Equal(testNow.AddDate(0, 0, DefaultRetentionDays)) {
		t.Fatalf("expires_at = %v", got)
	}
	if computeExpiresAt(testNow, RetentionLegalHold, true, DefaultRetentionDays) != nil {
		t.Fatal("legal hold must have no TTL")
	}
	if computeExpiresAt(testNow, RetentionLong, false, DefaultRetentionDays) != nil {
		t.Fatal("long retention must have no automatic TTL")
	}
	if got := computeExpiresAt(testNow, RetentionHot, false, 7); got == nil || !got.Equal(testNow.AddDate(0, 0, 7)) {
		t.Fatalf("custom hot days = %v", got)
	}
}
