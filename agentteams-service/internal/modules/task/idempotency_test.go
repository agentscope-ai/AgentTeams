package task

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// B13-8 tests: 413 request_too_large, non-failing capture past the 1MiB
// limit, reference replay, byte replay regression, and same-key
// different-payload conflicts.

var (
	idemGetKeyQuery = `FROM ops.idempotency_keys WHERE idem_key = \? AND expires_at > \?`
	idemPutQuery    = `INSERT INTO ops.idempotency_keys`
)

func newIdemTestHandler(t *testing.T) (*Handler, *sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	work, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { work.Close() })
	ops, opsMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ops.Close() })
	s := NewStore(work)
	s.Ops = ops
	return &Handler{Store: s}, ops, opsMock
}

func idemRequest(target, key, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Atf-Actor-Type", "system")
	req.Header.Set("X-Atf-Actor", "svc-test")
	return req
}

func mustJSONString(t *testing.T, b []byte) []byte {
	t.Helper()
	raw, err := json.Marshal(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func idemGetRows(t *testing.T, hash string, status int, body []byte, replayable int, ref, respHash string) *sqlmock.Rows {
	t.Helper()
	cols := []string{"worker_name", "request_hash", "response_status", "response_body", "replayable", "resource_ref", "response_hash", "created_at", "expires_at"}
	var storedBody any
	if body != nil {
		storedBody = mustJSONString(t, body)
	}
	var storedRef any
	if ref != "" {
		storedRef = ref
	}
	return sqlmock.NewRows(cols).AddRow("task", hash, status, storedBody, replayable, storedRef, respHash, plannerNow, plannerNow)
}

// TestRequestTooLargeReturns413: a body over the 1MiB limit answers 413
// request_too_large as problem+json carrying the limit — both through the
// idempotent middleware (keyed route) and a plain decodeBody route.
func TestRequestTooLargeReturns413(t *testing.T) {
	h, opsDB, opsMock := newIdemTestHandler(t)
	_ = opsDB
	// The 413 fires before any idem lookup: no ops expectations at all.
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	big := make([]byte, DefaultBodyLimit+1)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, idemRequest("/internal/v1/tasks", "key-413", string(big)))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("keyed route status = %d, want 413, body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "\"request_too_large\"") || !strings.Contains(body, "\"limit\":1048576") {
		t.Fatalf("problem body = %s, want request_too_large with limit 1048576", body)
	}

	// Plain route (no Idempotency-Key): the same 413 via decodeBody.
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/internal/v1/tasks/task-1/checkpoints", bytes.NewReader(big)))
	if w2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("plain route status = %d, want 413, body=%s", w2.Code, w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "request_too_large") {
		t.Fatalf("plain route body = %s", w2.Body.String())
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unexpected ops expectations: %v", err)
	}
}

// TestByteReplayRegression: the pre-B13-8 behaviour — a captured first
// response replays byte-for-byte with its recorded status and the
// Idempotent-Replayed header.
func TestByteReplayRegression(t *testing.T) {
	h, _, opsMock := newIdemTestHandler(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks/{id}/capture", h.idempotent(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"id": r.PathValue("id"), "seq": 1})
	}))

	body := `{}`
	path := "/tasks/task-9/capture"
	hash := requestHash("POST", path, []byte(body))

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnError(sql.ErrNoRows)
	opsMock.ExpectExec(idemPutQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))

	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, idemRequest(path, "k1", body))
	if w1.Code != http.StatusCreated {
		t.Fatalf("first request = %d %s", w1.Code, w1.Body.String())
	}
	first := w1.Body.Bytes()
	respHash := sha256.Sum256(first)

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnRows(idemGetRows(t, hash, http.StatusCreated, first, 1, "task-9", hex.EncodeToString(respHash[:])))
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, idemRequest(path, "k1", body))
	if w2.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201, body=%s", w2.Code, w2.Body.String())
	}
	if !bytes.Equal(w2.Body.Bytes(), first) {
		t.Fatalf("replay body = %q, want byte-identical %q", w2.Body.String(), string(first))
	}
	if got := w2.Header().Get("Idempotent-Replayed"); got != "true" {
		t.Fatalf("Idempotent-Replayed = %q, want true", got)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestReferenceReplayForOversizedResponse: a first response over the 1MiB
// capture limit still reaches the client fully (no failure), is stored
// replayable=false with a resource reference, and the replay answers 200
// {replayed:true, resource_ref:…} instead of the bytes.
func TestReferenceReplayForOversizedResponse(t *testing.T) {
	h, _, opsMock := newIdemTestHandler(t)
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = 'x'
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks/{id}/big", h.idempotent(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(big)
	}))

	body := `{}`
	path := "/tasks/task-9/big"
	hash := requestHash("POST", path, []byte(body))
	respHash := sha256.Sum256(big)

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnError(sql.ErrNoRows)
	opsMock.ExpectExec(idemPutQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))

	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, idemRequest(path, "k1", body))
	if w1.Code != http.StatusOK {
		t.Fatalf("first request = %d (an oversized response must not fail)", w1.Code)
	}
	if len(w1.Body.Bytes()) != len(big) {
		t.Fatalf("client got %d bytes, want the full %d (capture stops, streaming continues)", len(w1.Body.Bytes()), len(big))
	}

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnRows(idemGetRows(t, hash, http.StatusOK, nil, 0, "task-9", hex.EncodeToString(respHash[:])))
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, idemRequest(path, "k1", body))
	if w2.Code != http.StatusOK {
		t.Fatalf("reference replay status = %d, want 200, body=%s", w2.Code, w2.Body.String())
	}
	if got := w2.Header().Get("Idempotent-Replayed"); got != "true" {
		t.Fatalf("Idempotent-Replayed = %q, want true", got)
	}
	var got map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &got); err != nil {
		t.Fatalf("reference replay body: %v", err)
	}
	if got["replayed"] != true || got["resource_ref"] != "task-9" || got["original_status"] != float64(200) {
		t.Fatalf("reference replay body = %v", got)
	}
	if got["response_hash"] != hex.EncodeToString(respHash[:]) {
		t.Fatalf("response_hash = %v, want %s", got["response_hash"], hex.EncodeToString(respHash[:]))
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestReplayUnavailableWithoutReference: a record with no captured body and no
// resource reference answers 409 idempotency_replay_unavailable with
// Retry-After — never a 500.
func TestReplayUnavailableWithoutReference(t *testing.T) {
	h, _, opsMock := newIdemTestHandler(t)
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = 'y'
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /bulk", h.idempotent(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(big)
	}))

	body := `{}`
	path := "/bulk"
	hash := requestHash("POST", path, []byte(body))
	respHash := sha256.Sum256(big)

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnError(sql.ErrNoRows)
	opsMock.ExpectExec(idemPutQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))

	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, idemRequest(path, "k1", body))
	if w1.Code != http.StatusOK {
		t.Fatalf("first request = %d", w1.Code)
	}

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnRows(idemGetRows(t, hash, http.StatusOK, nil, 0, "", hex.EncodeToString(respHash[:])))
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, idemRequest(path, "k1", body))
	if w2.Code != http.StatusConflict {
		t.Fatalf("unavailable replay status = %d, want 409, body=%s", w2.Code, w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "idempotency_replay_unavailable") {
		t.Fatalf("body = %s, want idempotency_replay_unavailable", w2.Body.String())
	}
	if got := w2.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30", got)
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}

// TestSameKeyDifferentPayloadConflicts: reusing an Idempotency-Key with a
// different payload is a 409 idempotency_conflict and must not touch the
// route handler.
func TestSameKeyDifferentPayloadConflicts(t *testing.T) {
	h, _, opsMock := newIdemTestHandler(t)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks/{id}/capture", h.idempotent(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"id": r.PathValue("id")})
	}))

	path := "/tasks/task-9/capture"
	hashA := requestHash("POST", path, []byte(`{}`))

	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnError(sql.ErrNoRows)
	opsMock.ExpectExec(idemPutQuery).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, idemRequest(path, "k1", `{}`))
	if w1.Code != http.StatusCreated {
		t.Fatalf("first request = %d", w1.Code)
	}

	// Same key, different payload: the recorded hash differs → conflict.
	opsMock.ExpectQuery(idemGetKeyQuery).WillReturnRows(idemGetRows(t, hashA, http.StatusCreated, []byte(`{"id":"task-9"}`), 1, "task-9", "deadbeef"))
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, idemRequest(path, "k1", `{"x":1}`))
	if w2.Code != http.StatusConflict {
		t.Fatalf("different payload status = %d, want 409, body=%s", w2.Code, w2.Body.String())
	}
	if !strings.Contains(w2.Body.String(), "idempotency_conflict") {
		t.Fatalf("body = %s, want idempotency_conflict", w2.Body.String())
	}
	if err := opsMock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
