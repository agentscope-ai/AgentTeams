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

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// The #1506 decision-options guard counts NMH nested options exactly like
// top-level options, and the validated envelope round-trips on the record's
// attention[].nmh (contracts/attention.json nmh). These cases cover the
// accepted shapes; expectAttentionRaiseCreated proves a new record is written.
func TestRequestAttentionNMHNestedOptionsAccepted(t *testing.T) {
	cases := []struct {
		name          string
		req           AttentionRequest
		enforce       bool
		wantOptions   []AttentionOption
		wantSuggested string
		wantDeadline  string
		wantNMH       string // canonical persisted envelope; "" when absent
	}{
		{
			name: "decision with nmh nested options is accepted while enforced",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				NMH: json.RawMessage(`{"kind":"nmh_question","node":"D3","index":2,"total":5,"phase":"explore","options_echo":true,` +
					`"options":[{"id":"pg","label":"Postgres"},{"id":"sqlite","label":"SQLite"}],"suggested":"pg","expires_at":"2026-11-19T00:00:00Z"}`),
			},
			enforce:       true,
			wantOptions:   []AttentionOption{{ID: "pg", Label: "Postgres"}, {ID: "sqlite", Label: "SQLite"}},
			wantSuggested: "pg",
			wantDeadline:  "2026-11-19T00:00:00Z",
			wantNMH:       `{"kind":"nmh_question","node":"D3","index":2,"total":5,"phase":"explore","options_echo":true}`,
		},
		{
			name: "nmh envelope with top-level options is accepted and persisted",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				Options:  []AttentionOption{{ID: "pg", Label: "Postgres"}},
				NMH:      json.RawMessage(`{"kind":"nmh_question","node":"D1"}`),
			},
			enforce:     true,
			wantOptions: []AttentionOption{{ID: "pg", Label: "Postgres"}},
			wantNMH:     `{"kind":"nmh_question","node":"D1"}`,
		},
		{
			name: "nested options accepted while the switch is off",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				NMH:      json.RawMessage(`{"kind":"nmh_question","options_echo":["pg"],"options":[{"id":"pg","label":"Postgres"}]}`),
			},
			enforce:     false,
			wantOptions: []AttentionOption{{ID: "pg", Label: "Postgres"}},
			wantNMH:     `{"kind":"nmh_question","options_echo":["pg"]}`,
		},
		{
			name: "nmh without options keeps the switch-off legacy behaviour",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				NMH:      json.RawMessage(`{"kind":"nmh_question","phase":"lock"}`),
			},
			enforce: false,
			wantNMH: `{"kind":"nmh_question","phase":"lock"}`,
		},
		{
			name: "matching top-level and nested options are accepted while enforced",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				Options:  []AttentionOption{{ID: "pg", Label: "Postgres"}},
				NMH:      json.RawMessage(`{"kind":"nmh_question","options":[{"id":"pg","label":"Postgres"}]}`),
			},
			enforce:     true,
			wantOptions: []AttentionOption{{ID: "pg", Label: "Postgres"}},
			wantNMH:     `{"kind":"nmh_question"}`,
		},
		{
			name: "null nmh is treated as absent",
			req: AttentionRequest{
				Kind:     "decision",
				Question: "Which node next?",
				Options:  []AttentionOption{{ID: "pg", Label: "Postgres"}},
				NMH:      json.RawMessage(`null`),
			},
			enforce:     true,
			wantOptions: []AttentionOption{{ID: "pg", Label: "Postgres"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			store := fixedStore(t, db)
			expectAttentionRaiseCreated(mock, tc.req.Kind)

			res, err := store.RequestAttention(context.Background(), "task-1", tc.req,
				Actor{Type: "worker", ID: "w1"}, tc.enforce)
			if err != nil {
				t.Fatalf("RequestAttention err=%v, want accepted", err)
			}
			rec := res.Record
			if len(rec.Options) != len(tc.wantOptions) {
				t.Fatalf("record options = %+v, want %+v", rec.Options, tc.wantOptions)
			}
			for i := range tc.wantOptions {
				if rec.Options[i] != tc.wantOptions[i] {
					t.Fatalf("record options[%d] = %+v, want %+v", i, rec.Options[i], tc.wantOptions[i])
				}
			}
			if rec.Suggested != tc.wantSuggested {
				t.Fatalf("record suggested = %q, want %q", rec.Suggested, tc.wantSuggested)
			}
			gotDeadline := ""
			if !rec.TimeoutAt.IsZero() {
				gotDeadline = rec.TimeoutAt.UTC().Format(time.RFC3339)
			}
			if gotDeadline != tc.wantDeadline {
				t.Fatalf("record timeout_at = %q, want %q", gotDeadline, tc.wantDeadline)
			}
			if string(rec.NMH) != tc.wantNMH {
				t.Fatalf("record nmh = %s, want %s", rec.NMH, tc.wantNMH)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Rejections all happen before the transaction, so a zero Store (nil DB)
// proves the ordering; they cover the guard and the NMH contract validation.
func TestRequestAttentionNMHValidation(t *testing.T) {
	pg := []AttentionOption{{ID: "pg", Label: "Postgres"}}
	cases := []struct {
		name    string
		req     AttentionRequest
		enforce bool
		wantErr error
		wantMsg string
	}{
		{
			name:    "decision without options and without nmh.options is rejected when enforced",
			req:     AttentionRequest{Kind: "decision", Question: "pick one", NMH: json.RawMessage(`{"kind":"nmh_question","node":"D1"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "requires options[]",
		},
		{
			name:    "decision without any options or nmh is rejected when enforced",
			req:     AttentionRequest{Kind: "decision", Question: "pick one"},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "requires options[]",
		},
		{
			name:    "conflicting nmh.options and top-level options are rejected",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"kind":"nmh_question","options":[{"id":"sqlite","label":"SQLite"}]}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.options must match",
		},
		{
			name:    "nmh.kind must be nmh_question",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"kind":"decision"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.kind",
		},
		{
			name:    "the attention kind stays one of the four; nmh_question is only the envelope kind",
			req:     AttentionRequest{Kind: "nmh_question", Question: "q", NMH: json.RawMessage(`{"kind":"nmh_question","options":[{"id":"pg","label":"Postgres"}]}`)},
			enforce: true, wantErr: ErrAttentionKindInvalid, wantMsg: "attention kind",
		},
		{
			name:    "nmh.suggested not in the option set is rejected",
			req:     AttentionRequest{Kind: "decision", Question: "q", NMH: json.RawMessage(`{"kind":"nmh_question","options":[{"id":"pg","label":"Postgres"}],"suggested":"zz"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "suggested must be the id",
		},
		{
			name:    "nmh.node rejects whitespace",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"node":"D 3"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.node",
		},
		{
			name:    "nmh.index must not exceed nmh.total",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"index":3,"total":2}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.index must be less than or equal",
		},
		{
			name:    "nmh.phase must be explore or lock",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"phase":"interrogate"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.phase",
		},
		{
			name:    "nmh.options_echo entries must be non-empty",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`{"options_echo":[""]}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "options_echo",
		},
		{
			name:    "nested options require unique ids",
			req:     AttentionRequest{Kind: "decision", Question: "q", NMH: json.RawMessage(`{"options":[{"id":"a","label":"A"},{"id":"a","label":"B"}]}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "options ids must be unique",
		},
		{
			name:    "nested options require non-empty id and label",
			req:     AttentionRequest{Kind: "decision", Question: "q", NMH: json.RawMessage(`{"options":[{"id":"a"}]}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "non-empty string id and label",
		},
		{
			name:    "nested options are capped at ten entries",
			req:     AttentionRequest{Kind: "decision", Question: "q", NMH: json.RawMessage(`{"options":[{"id":"o1","label":"O"},{"id":"o2","label":"O"},{"id":"o3","label":"O"},{"id":"o4","label":"O"},{"id":"o5","label":"O"},{"id":"o6","label":"O"},{"id":"o7","label":"O"},{"id":"o8","label":"O"},{"id":"o9","label":"O"},{"id":"o10","label":"O"},{"id":"o11","label":"O"}]}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "at most 10",
		},
		{
			name:    "nmh.expires_at must agree with the top-level deadline",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, TimeoutAt: "2026-11-19T00:00:00Z", NMH: json.RawMessage(`{"expires_at":"2026-11-20T00:00:00Z"}`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.expires_at must match",
		},
		{
			name:    "nmh must be an object",
			req:     AttentionRequest{Kind: "decision", Question: "q", Options: pg, NMH: json.RawMessage(`"not-an-object"`)},
			enforce: true, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh must be an object",
		},
		{
			name:    "malformed nmh is rejected even with the switch off",
			req:     AttentionRequest{Kind: "decision", Question: "q", NMH: json.RawMessage(`{"kind":"decision"}`)},
			enforce: false, wantErr: ErrAttentionOptionsInvalid, wantMsg: "nmh.kind",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{}
			_, err := store.RequestAttention(context.Background(), "task-1", tc.req,
				Actor{Type: "worker", ID: "w1"}, tc.enforce)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err=%v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error message = %q, want %q", err.Error(), tc.wantMsg)
			}
		})
	}
}

// The HTTP handler decodes nmh (it is now a known request field) and returns
// the persisted envelope and merged options on the attention record.
func TestRequestAttentionHandlerDecodesNMH(t *testing.T) {
	t.Setenv("AGENTTEAMS_SERVICE_D78_WORKFLOW_EVENTS", "0")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := fixedStore(t, db)
	h := &Handler{Store: store, ProtocolEnforce: true}
	expectAttentionRaiseCreated(mock, "decision")

	body := `{"kind":"decision","question":"Which node?","nmh":{"kind":"nmh_question","node":"D3","index":2,"total":5,` +
		`"options":[{"id":"pg","label":"Postgres"},{"id":"sqlite","label":"SQLite"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/task-1/attention", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w1")
	req.SetPathValue("id", "task-1")
	w := httptest.NewRecorder()
	h.requestAttention(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("request_attention = %d %s, want 200", w.Code, w.Body.String())
	}
	var resp struct {
		Attention map[string]any `json:"attention"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	nmh, ok := resp.Attention["nmh"].(map[string]any)
	if !ok || nmh["kind"] != "nmh_question" || nmh["node"] != "D3" {
		t.Fatalf("response nmh = %v, want the decoded nmh_question envelope", resp.Attention["nmh"])
	}
	opts, ok := resp.Attention["options"].([]any)
	if !ok || len(opts) != 2 {
		t.Fatalf("response options = %v, want the two nested nmh.options entries", resp.Attention["options"])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The nmh rejection also reaches the handler as 400 invalid_request, before
// any write (zero Store: no transaction is reachable).
func TestRequestAttentionHandlerRejectsNMHWithoutOptions(t *testing.T) {
	h := &Handler{Store: &Store{}, ProtocolEnforce: true}
	body := `{"kind":"decision","question":"Which node?","nmh":{"kind":"nmh_question","node":"D1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/task-1/attention", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atf-Actor-Type", "worker")
	req.Header.Set("X-Atf-Actor", "w1")
	req.SetPathValue("id", "task-1")
	w := httptest.NewRecorder()
	h.requestAttention(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("http mapping = %d %s, want 400 invalid_request", w.Code, w.Body.String())
	}
}

// scanAttention/attentionView round-trip the stored envelope: a record read
// back from attention_records returns attention[].nmh unchanged.
func TestAttentionNMHScanAndView(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := fixedStore(t, db)
	mock.ExpectQuery(regexp.QuoteMeta("FROM attention_records WHERE task_id = ? ORDER BY created_at DESC")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows(strings.Split(attentionColumns, ", ")).AddRow(
			"att-1", "task-1", "proj-1", "decision", "Which node?", 1,
			[]byte(`[{"id":"pg","label":"Postgres"}]`), "pg", nil, true,
			"dashboard", "alice", "human:alice", "human", plannerNow,
			"pg", "", []byte("null"), 0, plannerNow, plannerNow,
			[]byte(`{"kind":"nmh_question","node":"D3","index":2,"total":5}`),
		))
	records, err := store.ListAttention(context.Background(), "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	wantNMH := `{"kind":"nmh_question","node":"D3","index":2,"total":5}`
	if string(records[0].NMH) != wantNMH {
		t.Fatalf("scanned nmh = %s, want %s", records[0].NMH, wantNMH)
	}
	view := attentionView(records[0])
	raw, ok := view["nmh"].(json.RawMessage)
	if !ok || string(raw) != wantNMH {
		t.Fatalf("view nmh = %v, want %s", view["nmh"], wantNMH)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
