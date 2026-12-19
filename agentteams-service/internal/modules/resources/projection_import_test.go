package resources

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httpapi"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

type fakeProjectionImporter struct {
	humanBatches   [][]json.RawMessage
	teamBatches    [][]json.RawMessage
	humanResult    HumanImportResult
	teamResult     TeamImportResult
	humanErr       error
	teamErr        error
	deletedHumans  []string
	deletedTeams   []string
	humanDeleteErr error
	teamDeleteErr  error
}

func (f *fakeProjectionImporter) ImportHumans(_ context.Context, docs []json.RawMessage) (HumanImportResult, error) {
	f.humanBatches = append(f.humanBatches, docs)
	return f.humanResult, f.humanErr
}

func (f *fakeProjectionImporter) ImportTeams(_ context.Context, docs []json.RawMessage) (TeamImportResult, error) {
	f.teamBatches = append(f.teamBatches, docs)
	return f.teamResult, f.teamErr
}

func (f *fakeProjectionImporter) MarkHumanDeleted(_ context.Context, username string) error {
	f.deletedHumans = append(f.deletedHumans, username)
	return f.humanDeleteErr
}

func (f *fakeProjectionImporter) MarkTeamDeleted(_ context.Context, slug string) error {
	f.deletedTeams = append(f.deletedTeams, slug)
	return f.teamDeleteErr
}

func newProjectionImportHandler(store ProjectionImporter) *ProjectionImportHandler {
	return &ProjectionImportHandler{
		Store: store,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func serveProjectionImport(h *ProjectionImportHandler, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle("POST "+ProjectionImportPath, h.ReceiveHTTP())
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ProjectionImportPath, strings.NewReader(body)))
	return rec
}

func TestProjectionImportProcessesBothKinds(t *testing.T) {
	store := &fakeProjectionImporter{
		humanResult: HumanImportResult{Created: 2, Updated: 1, Unchanged: 3, Errors: []string{"item 0: bad human"}},
		teamResult:  TeamImportResult{Created: 1, Updated: 0, Unchanged: 4},
	}
	h := newProjectionImportHandler(store)
	body := `{"humans":[` +
		`{"metadata":{"name":"alice"},"spec":{"displayName":"Alice","permissionLevel":2}},` +
		`{"metadata":{"name":"bob"},"spec":{"displayName":"Bob","permissionLevel":2}}],` +
		`"teams":[{"metadata":{"name":"team-a"},"spec":{"teamName":"A"}}]}`

	rec := serveProjectionImport(h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got ImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Humans.Created != 2 || got.Humans.Updated != 1 || got.Humans.Unchanged != 3 || len(got.Humans.Errors) != 1 {
		t.Fatalf("human result = %+v", got.Humans)
	}
	if got.Teams.Created != 1 || got.Teams.Updated != 0 || got.Teams.Unchanged != 4 || got.Teams.Errors == nil || len(got.Teams.Errors) != 0 {
		t.Fatalf("team result = %+v", got.Teams)
	}
	if len(store.humanBatches) != 1 || len(store.humanBatches[0]) != 2 {
		t.Fatalf("human batches = %d (first %d docs)", len(store.humanBatches), len(store.humanBatches[0]))
	}
	if len(store.teamBatches) != 1 || len(store.teamBatches[0]) != 1 {
		t.Fatalf("team batches = %d (first %d docs)", len(store.teamBatches), len(store.teamBatches[0]))
	}
	var firstHuman struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(store.humanBatches[0][0], &firstHuman); err != nil {
		t.Fatalf("decode imported human: %v", err)
	}
	if firstHuman.Metadata.Name != "alice" {
		t.Fatalf("first human metadata.name = %q, want alice", firstHuman.Metadata.Name)
	}
}

func TestProjectionImportRunsOtherKindAfterStoreFailure(t *testing.T) {
	store := &fakeProjectionImporter{
		humanErr:   errors.New("human table unavailable"),
		teamResult: TeamImportResult{Created: 1},
	}
	rec := serveProjectionImport(newProjectionImportHandler(store),
		`{"humans":[{"metadata":{"name":"alice"}}],"teams":[{"metadata":{"name":"team-a"}}]}`)
	hAssertError(t, rec, http.StatusInternalServerError, httputil.CodeInternal)
	if len(store.humanBatches) != 1 || len(store.teamBatches) != 1 {
		t.Fatalf("batches = human %d team %d, want both called once", len(store.humanBatches), len(store.teamBatches))
	}
}

func TestProjectionImportRejectsBadBodies(t *testing.T) {
	store := &fakeProjectionImporter{}
	h := newProjectionImportHandler(store)

	rec := serveProjectionImport(h, `{"humans":[`)
	hAssertError(t, rec, http.StatusBadRequest, httputil.CodeInvalidRequest)

	rec = serveProjectionImport(h, `{"humans":[]} {"teams":[]}`)
	hAssertError(t, rec, http.StatusBadRequest, httputil.CodeInvalidRequest)

	oversized := `{"humans":[` + strings.Repeat(" ", maxProjectionImportBytes+1) + `]}`
	rec = serveProjectionImport(h, oversized)
	hAssertError(t, rec, http.StatusRequestEntityTooLarge, httputil.CodeInvalidRequest)

	if len(store.humanBatches) != 0 || len(store.teamBatches) != 0 {
		t.Fatalf("store called for an invalid body")
	}
}

func TestProjectionImportInternalAuth(t *testing.T) {
	const token = "service-internal-token"
	store := &fakeProjectionImporter{}
	h := newProjectionImportHandler(store)
	guarded := httpapi.InternalAuth(token, 5*time.Minute, nil, h.ReceiveHTTP())
	mux := http.NewServeMux()
	mux.Handle("POST "+ProjectionImportPath, guarded)

	send := func(auth, timestamp, requestID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, ProjectionImportPath, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if timestamp != "" {
			req.Header.Set("X-AT-Timestamp", timestamp)
		}
		if requestID != "" {
			req.Header.Set("X-AT-Request-Id", requestID)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	now := time.Now().UTC().Format(time.RFC3339)
	empty := `{"humans":[],"teams":[]}`

	if rec := send("", now, "r1", empty); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token = %d, want 401", rec.Code)
	}
	if rec := send("Bearer wrong", now, "r1", empty); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token = %d, want 401", rec.Code)
	}
	if rec := send("Bearer "+token, now, "", empty); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing request id = %d, want 400", rec.Code)
	}
	if rec := send("Bearer "+token, now, "r1", empty); rec.Code != http.StatusOK {
		t.Fatalf("valid request = %d, body = %q", rec.Code, rec.Body.String())
	}
}

func TestProjectionImportDeletesRemovedResources(t *testing.T) {
	store := &fakeProjectionImporter{}
	h := newProjectionImportHandler(store)
	body := `{"deleted_humans":["alice"," "],"deleted_teams":["team-a"]}`
	rec := serveProjectionImport(h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got ImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Humans.Deleted != 1 || got.Teams.Deleted != 1 {
		t.Fatalf("deleted counts = humans %d teams %d", got.Humans.Deleted, got.Teams.Deleted)
	}
	if len(store.deletedHumans) != 1 || store.deletedHumans[0] != "alice" || len(store.deletedTeams) != 1 || store.deletedTeams[0] != "team-a" {
		t.Fatalf("delete calls = humans %v teams %v", store.deletedHumans, store.deletedTeams)
	}
}

func TestProjectionImportDeletionErrorIsReported(t *testing.T) {
	store := &fakeProjectionImporter{humanDeleteErr: errors.New("tombstone failed")}
	h := newProjectionImportHandler(store)
	rec := serveProjectionImport(h, `{"deleted_humans":["alice"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, rec.Body.String())
	}
	var got ImportResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Humans.Deleted != 0 || len(got.Humans.Errors) != 1 || !strings.Contains(got.Humans.Errors[0], "tombstone failed") {
		t.Fatalf("human result = %+v", got.Humans)
	}
}
