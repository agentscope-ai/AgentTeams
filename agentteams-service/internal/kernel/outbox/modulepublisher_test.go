package outbox

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

var publisherNow = time.Date(2026, 11, 17, 15, 0, 0, 0, time.UTC)

const validEventID = "d7edd4b6d9dbae7c84acf6bb5789df53633ed8259af5a61a3b518b5bf4042076"

// fakeModuleSink records deliveries and returns the configured errors.
type fakeModuleSink struct {
	mu   sync.Mutex
	errs []error
	got  []ModuleEvent
}

func (f *fakeModuleSink) PublishModuleEvent(_ context.Context, ev ModuleEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, ev)
	if len(f.errs) == 0 {
		return nil
	}
	err := f.errs[0]
	f.errs = f.errs[1:]
	return err
}

// fakeLease is a ModuleLease test double.
type fakeLease struct {
	ok    bool
	err   error
	calls int
}

func (f *fakeLease) Acquire(context.Context, string, string, time.Duration) (bool, error) {
	f.calls++
	return f.ok, f.err
}

func newTestPublisher(t *testing.T, sink ModuleEventSink) (*ModulePublisher, sqlmock.Sqlmock, *fakeLease) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	lease := &fakeLease{ok: true}
	p := &ModulePublisher{
		DB: db, Sink: sink, Lease: lease, LeaseHolder: "test-holder",
		Interval: time.Hour,
		Now:      func() time.Time { return publisherNow },
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return p, mock, lease
}

func moduleEnvelopeJSON(eventID, project string, v int) []byte {
	env := map[string]any{
		"v": v, "event_id": eventID, "occurred_at": "2026-11-17T14:57:44.589501Z",
		"project_id": project,
		"actor":      map[string]string{"type": "human", "id": "acceptance-user"},
		"data":       map[string]any{"workspace_id": "01M7KDK0YF9TB58K67J4CBHYJY"},
	}
	raw, _ := json.Marshal(env)
	return raw
}

func moduleOutboxRowSet(rows ...[]driver.Value) *sqlmock.Rows {
	cols := strings.Split(ModuleOutboxColumns, ", ")
	r := sqlmock.NewRows(cols)
	for _, row := range rows {
		r.AddRow(row...)
	}
	return r
}

func moduleRow(id int64, payload []byte, attempts int64) []driver.Value {
	return []driver.Value{
		id, validEventID, "mfgraph", "mfgraph.workspace_created", "project",
		"01M7K943SH6K5W7N4F1K3J000G", "human", "acceptance-user", payload, attempts,
	}
}

func expectPending(mock sqlmock.Sqlmock, rows *sqlmock.Rows) {
	mock.ExpectQuery(regexp.QuoteMeta(pendingModuleOutboxSQL())).
		WithArgs("mfgraph", int64(defaultModuleOutboxBatch)).
		WillReturnRows(rows)
}

func expectPublished(mock sqlmock.Sqlmock, id int64) {
	mock.ExpectExec(regexp.QuoteMeta(markModuleOutboxPublishedSQL())).
		WithArgs(publisherNow, publisherNow, id).
		WillReturnResult(sqlmock.NewResult(0, 1))
}

// TestModulePublisherPendingToPublished covers the W5 exit: a pending row is
// validated, delivered to the sink and marked published (attempts/status/
// published_at), read by id order.
func TestModulePublisherPendingToPublished(t *testing.T) {
	sink := &fakeModuleSink{}
	p, mock, _ := newTestPublisher(t, sink)
	expectPending(mock, moduleOutboxRowSet(moduleRow(7, moduleEnvelopeJSON(validEventID, "01M7K943SH6K5W7N4F1K3J000G", 1), 0)))
	expectPublished(mock, 7)
	n, err := p.Tick(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("tick = %d, %v", n, err)
	}
	if len(sink.got) != 1 || sink.got[0].EventKind != "mfgraph.workspace_created" || sink.got[0].Envelope.ProjectID == "" {
		t.Fatalf("sink events = %+v", sink.got)
	}
	if st := p.Status(); st.Published != 1 || st.Stalled || st.LastError != "" {
		t.Fatalf("status = %+v", st)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
	// The read is ordered by id, never by created_at (memo §4.5).
	if !strings.Contains(pendingModuleOutboxSQL(), "ORDER BY id ASC") || strings.Contains(pendingModuleOutboxSQL(), "created_at") {
		t.Fatalf("pending SQL must order by id only: %s", pendingModuleOutboxSQL())
	}
}

// TestModulePublisherRetryThenPublish: a sink failure keeps the row pending
// with attempts+1, available_at pushed out and last_error recorded; the next
// tick publishes it.
func TestModulePublisherRetryThenPublish(t *testing.T) {
	sink := &fakeModuleSink{errs: []error{errors.New("temporary transport failure")}}
	p, mock, _ := newTestPublisher(t, sink)
	expectPending(mock, moduleOutboxRowSet(moduleRow(7, moduleEnvelopeJSON(validEventID, "01M33D6N7T5R7G3M4Z8Y7Q6P2K", 1), 0)))
	mock.ExpectExec(regexp.QuoteMeta(markModuleOutboxRetrySQL())).
		WithArgs(sqlmock.AnyArg(), "temporary transport failure", publisherNow, int64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	n, err := p.Tick(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("first tick = %d, %v", n, err)
	}
	if st := p.Status(); st.Retried != 1 || st.Failed != 0 || st.Published != 0 {
		t.Fatalf("status after retry = %+v", st)
	}
	// Second tick: the same row (attempts=1) publishes.
	expectPending(mock, moduleOutboxRowSet(moduleRow(7, moduleEnvelopeJSON(validEventID, "01M33D6N7T5R7G3M4Z8Y7Q6P2K", 1), 1)))
	expectPublished(mock, 7)
	if n, err := p.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("second tick = %d, %v", n, err)
	}
	if st := p.Status(); st.Published != 1 {
		t.Fatalf("status = %+v", st)
	}
}

// TestModulePublisherExhaustedRetriesDeadLetter: after MaxAttempts the row is
// marked failed with last_error, not retried forever.
func TestModulePublisherExhaustedRetriesDeadLetter(t *testing.T) {
	sink := &fakeModuleSink{errs: []error{errors.New("permanent sink failure")}}
	p, mock, _ := newTestPublisher(t, sink)
	p.MaxAttempts = 2
	expectPending(mock, moduleOutboxRowSet(moduleRow(9, moduleEnvelopeJSON(validEventID, "01M33D6N7T5R7G3M4Z8Y7Q6P2K", 1), 1)))
	mock.ExpectExec(regexp.QuoteMeta(markModuleOutboxFailedSQL())).
		WithArgs("permanent sink failure", publisherNow, int64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if n, err := p.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("tick = %d, %v", n, err)
	}
	if st := p.Status(); st.Failed != 1 {
		t.Fatalf("status = %+v", st)
	}
}

// TestModulePublisherDeadLettersInvalidRows: module/kind/envelope mismatches
// are undeliverable and marked failed without reaching the sink.
func TestModulePublisherDeadLettersInvalidRows(t *testing.T) {
	cases := []struct {
		name string
		row  []driver.Value
	}{
		{"wrong module", []driver.Value{int64(1), validEventID, "other", "mfgraph.x", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "p", 1), int64(0)}},
		{"wrong kind prefix", []driver.Value{int64(2), validEventID, "mfgraph", "snapshot.created", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "p", 1), int64(0)}},
		{"payload not JSON", []driver.Value{int64(3), validEventID, "mfgraph", "mfgraph.x", "project", "p", nil, nil, []byte("not-json"), int64(0)}},
		{"wrong envelope version", []driver.Value{int64(4), validEventID, "mfgraph", "mfgraph.x", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "p", 2), int64(0)}},
		{"event id mismatch", []driver.Value{int64(5), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "mfgraph", "mfgraph.x", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "p", 1), int64(0)}},
		{"empty project", []driver.Value{int64(6), validEventID, "mfgraph", "mfgraph.x", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "", 1), int64(0)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &fakeModuleSink{}
			p, mock, _ := newTestPublisher(t, sink)
			expectPending(mock, moduleOutboxRowSet(tc.row))
			mock.ExpectExec(regexp.QuoteMeta(markModuleOutboxFailedSQL())).
				WithArgs(sqlmock.AnyArg(), publisherNow, tc.row[0]).
				WillReturnResult(sqlmock.NewResult(0, 1))
			if n, err := p.Tick(context.Background()); err != nil || n != 0 {
				t.Fatalf("tick = %d, %v", n, err)
			}
			if len(sink.got) != 0 {
				t.Fatalf("invalid row reached the sink: %+v", sink.got)
			}
			if st := p.Status(); st.Failed != 1 {
				t.Fatalf("status = %+v", st)
			}
		})
	}
}

// TestModulePublisherStalledVisible: repeated failure to read
// ops.module_outbox (renamed table / broken OPS connection) becomes a visible
// stalled state after a few ticks and clears on recovery.
func TestModulePublisherStalledVisible(t *testing.T) {
	p, mock, _ := newTestPublisher(t, nil)
	for i := 0; i < moduleOutboxStalledAfter; i++ {
		mock.ExpectQuery(regexp.QuoteMeta(pendingModuleOutboxSQL())).WillReturnError(errors.New("Error 1146: Table 'ops.module_outbox' doesn't exist"))
		p.tick(context.Background())
	}
	st := p.Status()
	if !st.Stalled || st.ConsecutiveFailures < moduleOutboxStalledAfter || !strings.Contains(st.LastError, "module_outbox") {
		t.Fatalf("stalled status = %+v", st)
	}
	// Recovery: a successful (empty) tick clears the stall.
	expectPending(mock, moduleOutboxRowSet())
	p.tick(context.Background())
	if st := p.Status(); st.Stalled || st.ConsecutiveFailures != 0 || st.LastError != "" {
		t.Fatalf("status after recovery = %+v", st)
	}
}

// TestModulePublisherLeaseGuardsSingleWriter: without the lease the publisher
// does not touch the table (another replica owns the writer role).
func TestModulePublisherLeaseGuardsSingleWriter(t *testing.T) {
	p, mock, lease := newTestPublisher(t, nil)
	lease.ok = false
	if n, err := p.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("tick = %d, %v", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected SQL without lease: %v", err)
	}
	lease.err = errors.New("lease store down")
	if _, err := p.Tick(context.Background()); err == nil {
		t.Fatal("lease error must fail the tick")
	}
}

// TestModulePublisherAcceptsNullActorColumns: the table's actor columns are
// nullable and are not trusted for decisions; a NULL pair must not break the
// viewer (the envelope keeps the actor).
func TestModulePublisherAcceptsNullActorColumns(t *testing.T) {
	sink := &fakeModuleSink{}
	p, mock, _ := newTestPublisher(t, sink)
	row := []driver.Value{int64(11), validEventID, "mfgraph", "mfgraph.branch_created", "project", "p", nil, nil, moduleEnvelopeJSON(validEventID, "p", 1), int64(0)}
	expectPending(mock, moduleOutboxRowSet(row))
	expectPublished(mock, 11)
	if n, err := p.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick = %d, %v", n, err)
	}
	if sink.got[0].ActorType != "" || sink.got[0].ActorID != "" {
		t.Fatalf("null actor columns = %q %q", sink.got[0].ActorType, sink.got[0].ActorID)
	}
}
