package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

const eventsSelect = "SELECT seq, aggregate_type, aggregate_id, anchor_type, anchor_id, event_type, payload, created_at, published_at, attempts, last_error FROM memory_outbox WHERE seq > ? ORDER BY seq ASC LIMIT ?"

func eventsRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"seq", "aggregate_type", "aggregate_id", "anchor_type", "anchor_id",
		"event_type", "payload", "created_at", "published_at", "attempts", "last_error"})
}

func TestEventsHandlerCursor(t *testing.T) {
	t.Run("default paging", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()
		rows := eventsRows().
			AddRow(int64(1), "entry", "e1", "agent", "a1", EventEntryCreated, []byte(`{"event_type":"memory.entry.created"}`), testNow, nil, 0, nil).
			AddRow(int64(2), "entry", "e1", "agent", "a1", EventEntryUpdated, []byte(`{"event_type":"memory.entry.updated"}`), testNow, nil, 0, nil)
		mock.ExpectQuery(regexp.QuoteMeta(eventsSelect)).WithArgs(int64(0), 20).WillReturnRows(rows)
		h := &EventsHandler{DB: db}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/modules/memory/events", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
		}
		var resp EventsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Events) != 2 || resp.NextAfterSeq != 2 || resp.Events[0].EventType != EventEntryCreated {
			t.Fatalf("resp = %+v", resp)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("after seq and cap", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()
		mock.ExpectQuery(regexp.QuoteMeta(eventsSelect)).WithArgs(int64(5), 200).WillReturnRows(eventsRows())
		h := &EventsHandler{DB: db}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/modules/memory/events?after_seq=5&limit=999", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
		}
		var resp EventsResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.NextAfterSeq != 5 || len(resp.Events) != 0 {
			t.Fatalf("empty page resp = %+v", resp)
		}
	})

	t.Run("invalid params", func(t *testing.T) {
		h := &EventsHandler{DB: nil}
		for _, url := range []string{
			"/internal/v1/modules/memory/events?after_seq=abc",
			"/internal/v1/modules/memory/events?limit=0",
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s with nil DB = %d, want 503", url, rec.Code)
			}
		}
	})
}

// TestGatewayWriteThenEventsReplay is the fake-PC httptest end-to-end: a
// successful gateway write fills the outbox, and the events cursor replays
// the same rows in order.
func TestGatewayWriteThenEventsReplay(t *testing.T) {
	out := &fakeOutbox{}
	gw, err := New(Config{
		Backend: &stubBackend{}, Registry: newStubRegistry(map[string]string{agentAnchor: "scp_a"}),
		Meta: out, BearerToken: testBearer, ClaimsSecret: testSecret, Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := doSigned(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries", `{"content_type":"fact","text":"hello"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	rec = doSigned(t, gw, http.MethodPut, Prefix+"/anchors/"+agentAnchor+"/entries/e1", `{"text":"v2"}`, map[string]string{"If-Match": "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("replace = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(out.events) != 2 {
		t.Fatalf("events = %d, want 2", len(out.events))
	}
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	rows := eventsRows()
	for i, e := range out.events {
		rows.AddRow(int64(i+1), e.AggregateType, e.AggregateID, string(e.Anchor.Kind), e.Anchor.ID, e.EventType,
			[]byte(e.Payload), e.CreatedAt, nil, 0, nil)
	}
	mock.ExpectQuery(regexp.QuoteMeta(eventsSelect)).WithArgs(int64(0), 20).WillReturnRows(rows)
	rec = httptest.NewRecorder()
	(&EventsHandler{DB: db}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/modules/memory/events", nil))
	var resp EventsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Events) != 2 || resp.NextAfterSeq != 2 {
		t.Fatalf("replay = %+v", resp)
	}
	if resp.Events[0].EventType != EventEntryCreated || resp.Events[1].EventType != EventEntryUpdated {
		t.Fatalf("replay order = %+v", resp.Events)
	}
	if !strings.Contains(string(resp.Events[1].Payload), `"entry_id":"e1"`) {
		t.Fatalf("replay payload = %s", resp.Events[1].Payload)
	}
}
