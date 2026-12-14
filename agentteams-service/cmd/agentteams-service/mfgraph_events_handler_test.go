package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestMFGraphEventsHandler(t *testing.T) {
	payload := `{"v":1,"event_id":"e1","occurred_at":"2026-11-18T10:00:00Z","project_id":"P1","actor":{"type":"svc","id":"acceptance-host"},"data":{"workspace_id":"W1","main_branch_id":"B1"}}`

	t.Run("project scoped page", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		rows := sqlmock.NewRows([]string{"id", "event_id", "event_kind", "payload_json", "created_at"})
		rows.AddRow(int64(7), "e1", "mfgraph.workspace_created", payload, time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC))
		rows.AddRow(int64(6), "e0", "mfgraph.branch_created", `{"v":1,"event_id":"e0","data":{"workspace_id":"W1"}}`, time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC))
		rows.AddRow(int64(5), "e-1", "mfgraph.workspace_created", `{"v":1,"event_id":"e-1","data":{"workspace_id":"W0"}}`, time.Date(2026, 11, 18, 8, 0, 0, 0, time.UTC))
		mock.ExpectQuery(`SELECT id, event_id, event_kind, payload_json, created_at FROM .*module_outbox.* WHERE module = 'mfgraph' AND scope_kind = 'project' AND scope_id = \? ORDER BY id DESC LIMIT \?`).
			WithArgs("P1", 3).
			WillReturnRows(rows)

		h := &mfgraphEventsHandler{db: db}
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/modules/mfgraph/events?limit=2", nil)
		req.Header.Set("X-Atf-Project", "P1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp mfgraphEventsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.ProjectID != "P1" || len(resp.Events) != 2 || resp.NextCursor != "5" {
			t.Fatalf("resp = %+v", resp)
		}
		if resp.Events[0].Kind != "mfgraph.workspace_created" || resp.Events[0].ActorID != "acceptance-host" {
			t.Fatalf("first event = %+v", resp.Events[0])
		}
		var data map[string]string
		if err := json.Unmarshal(resp.Events[0].Data, &data); err != nil || data["workspace_id"] != "W1" {
			t.Fatalf("data = %s (%v)", resp.Events[0].Data, err)
		}
		if !strings.Contains(string(resp.Events[0].Data), `"main_branch_id":"B1"`) {
			t.Fatalf("data passthrough = %s", resp.Events[0].Data)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("before cursor appended", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		rows := sqlmock.NewRows([]string{"id", "event_id", "event_kind", "payload_json", "created_at"})
		mock.ExpectQuery(`SELECT id, event_id, event_kind, payload_json, created_at FROM .*module_outbox.* WHERE module = 'mfgraph' AND scope_kind = 'project' AND scope_id = \? AND id < \? ORDER BY id DESC LIMIT \?`).
			WithArgs("P1", int64(6), 51).
			WillReturnRows(rows)
		h := &mfgraphEventsHandler{db: db}
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/modules/mfgraph/events?before=6", nil)
		req.Header.Set("X-Atf-Project", "P1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var resp mfgraphEventsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Events) != 0 || resp.NextCursor != "" {
			t.Fatalf("resp = %+v (%v)", resp, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("missing project rejected", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()
		h := &mfgraphEventsHandler{db: db}
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/modules/mfgraph/events", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "project context required") {
			t.Fatalf("body = %s", rec.Body.String())
		}
	})
}
