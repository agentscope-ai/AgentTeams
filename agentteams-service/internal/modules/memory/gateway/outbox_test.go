package gateway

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

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
)

// fakeOutbox is the test-only OutboxStore: Tx runs the callback and
// EnqueueEvent records the event, so handler tests can assert emission
// without a database. Production uses meta.NewMySQL through NewOutboxStore.
type fakeOutbox struct {
	events     []meta.Event
	promotions []meta.Promotion
	err        error
}

func (f *fakeOutbox) Tx(_ context.Context, fn func(OutboxTx) error) error { return fn(f) }

func (f *fakeOutbox) EnqueueEvent(_ context.Context, e meta.Event) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.events = append(f.events, e)
	return int64(len(f.events)), nil
}

func (f *fakeOutbox) RecordPromotion(_ context.Context, p meta.Promotion) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	p.ID = int64(len(f.promotions) + 1)
	f.promotions = append(f.promotions, p)
	return p.ID, nil
}

func (f *fakeOutbox) PromotionBySource(_ context.Context, a memory.Anchor, sourceRef string) (meta.Promotion, bool, error) {
	for i := len(f.promotions) - 1; i >= 0; i-- {
		p := f.promotions[i]
		if p.Anchor == a && p.SourceRef == sourceRef {
			return p, true, nil
		}
	}
	return meta.Promotion{}, false, nil
}

// EventsSince filters stored events by seq > since and the anchor
// allow-list (nil = every anchor; non-nil = only those, empty = none).
func (f *fakeOutbox) EventsSince(_ context.Context, since int64, limit int, allowed []memory.Anchor) ([]meta.Event, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []meta.Event
	for _, e := range f.events {
		if e.Seq <= since {
			continue
		}
		if allowed != nil {
			match := false
			for _, a := range allowed {
				if e.Anchor == a {
					match = true
					break
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeOutbox) MaxSeq(_ context.Context) (int64, error) {
	if len(f.events) == 0 {
		return 0, nil
	}
	return f.events[len(f.events)-1].Seq, nil
}

// PendingEvents returns unpublished rows in stored (seq) order.
func (f *fakeOutbox) PendingEvents(_ context.Context, limit int) ([]meta.Event, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []meta.Event
	for _, e := range f.events {
		if e.PublishedAt != nil {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f *fakeOutbox) MarkPublished(_ context.Context, seq int64, at time.Time) error {
	if f.err != nil {
		return f.err
	}
	for i := range f.events {
		if f.events[i].Seq == seq && f.events[i].PublishedAt == nil {
			t := at.UTC()
			f.events[i].PublishedAt = &t
			return nil
		}
	}
	return nil
}

func (f *fakeOutbox) RecordDeliveryFailure(_ context.Context, seq int64, lastError string) error {
	if f.err != nil {
		return f.err
	}
	for i := range f.events {
		if f.events[i].Seq == seq && f.events[i].PublishedAt == nil {
			f.events[i].Attempts++
			f.events[i].LastError = lastError
			return nil
		}
	}
	return nil
}

// TestWriteEmitsOneEventPerSuccessfulWrite is the table-driven emission gate:
// every successful content write appends exactly one event with the frozen
// aggregate/event fields and a compact payload that carries no content.
func TestWriteEmitsOneEventPerSuccessfulWrite(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		ifMatch    string
		wantStatus int
		wantType   string
		wantRev    uint64
	}{
		{"create", http.MethodPost, Prefix + "/anchors/" + agentAnchor + "/entries", `{"content_type":"fact","text":"hello world"}`, "", http.StatusCreated, EventEntryCreated, 1},
		{"replace", http.MethodPut, Prefix + "/anchors/" + agentAnchor + "/entries/e1", `{"text":"v2"}`, "1", http.StatusOK, EventEntryUpdated, 2},
		{"forget", http.MethodDelete, Prefix + "/anchors/" + agentAnchor + "/entries/e1", "", "2", http.StatusNoContent, EventEntryDeleted, 3},
		{"restore", http.MethodPost, Prefix + "/anchors/" + agentAnchor + "/entries/e1/restore", "", "3", http.StatusOK, EventEntryUpdated, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := &stubBackend{}
			reg := newStubRegistry(map[string]string{agentAnchor: "scp_agent_worker_1"})
			out := &fakeOutbox{}
			gw, err := New(Config{Backend: backend, Registry: reg, Meta: out, BearerToken: testBearer, ClaimsSecret: testSecret, Now: func() time.Time { return testNow }})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			mux := http.NewServeMux()
			gw.Mount(testMounter{mux})
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+testBearer)
			if tc.ifMatch != "" {
				req.Header.Set("If-Match", tc.ifMatch)
			}
			setActorHeaders(req, workerActor())
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if len(out.events) != 1 {
				t.Fatalf("events = %d, want 1", len(out.events))
			}
			e := out.events[0]
			if e.AggregateType != "entry" || e.EventType != tc.wantType || e.Anchor != (memory.Anchor{Kind: memory.KindAgent, ID: "worker-1"}) {
				t.Fatalf("event = %+v", e)
			}
			var payload struct {
				EventType string `json:"event_type"`
				EntryID   string `json:"entry_id"`
				Revision  uint64 `json:"revision"`
				ETag      string `json:"etag"`
				Timestamp string `json:"timestamp"`
				ScopeID   string `json:"scope_id"`
			}
			if err := json.Unmarshal([]byte(e.Payload), &payload); err != nil {
				t.Fatalf("payload decode: %v (%s)", err, e.Payload)
			}
			if payload.EntryID == "" || payload.EventType != tc.wantType || payload.Revision != tc.wantRev || payload.Timestamp == "" || payload.ScopeID == "" {
				t.Fatalf("payload = %+v", payload)
			}
			if strings.Contains(e.Payload, "hello world") {
				t.Fatalf("payload leaks entry content: %s", e.Payload)
			}
		})
	}
}

// TestOutboxTxCommitsWithWrite pins the same-transaction rule with sqlmock:
// the event INSERT is inside the meta transaction and commits after the PC
// write succeeds; a PC failure rolls back and inserts nothing.
func TestOutboxTxCommitsWithWrite(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).
		WithArgs("entry", "e1", "agent", "worker-1", EventEntryCreated, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	gw, err := New(Config{
		Backend: &stubBackend{}, Registry: newStubRegistry(map[string]string{agentAnchor: "scp_a"}),
		Meta: NewOutboxStore(meta.NewMySQL(db)), BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := doSigned(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries", `{"content_type":"fact","text":"x"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestOutboxNoEventWhenPCWriteFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectRollback()
	gw, err := New(Config{
		Backend:  &stubBackend{createErr: ErrUpstreamUnavailable},
		Registry: newStubRegistry(map[string]string{agentAnchor: "scp_a"}),
		Meta:     NewOutboxStore(meta.NewMySQL(db)), BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := doSigned(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries", `{"content_type":"fact","text":"x"}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

func TestOutboxEventAppendFailureRollsBack(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO memory_outbox")).WillReturnError(errors.New("db down"))
	mock.ExpectRollback()
	gw, err := New(Config{
		Backend: &stubBackend{}, Registry: newStubRegistry(map[string]string{agentAnchor: "scp_a"}),
		Meta: NewOutboxStore(meta.NewMySQL(db)), BearerToken: testBearer, ClaimsSecret: testSecret,
		Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := doSigned(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries", `{"content_type":"fact","text":"x"}`, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", rec.Code, rec.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// doSigned issues one authenticated internal request against the gateway.
func doSigned(t *testing.T, gw *Server, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	gw.Mount(testMounter{mux})
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBearer)
	setActorHeaders(req, workerActor())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}
