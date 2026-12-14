package resources

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

type fakeHumanStore struct {
	records []*HumanRecord
	err     error
}

func (f *fakeHumanStore) ListHumans(context.Context) ([]*HumanRecord, error) {
	return f.records, f.err
}

func (f *fakeHumanStore) GetHumanByUsername(_ context.Context, username string) (*HumanRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, rec := range f.records {
		if rec.Username == username {
			return rec, nil
		}
	}
	return nil, ErrNotFound
}

func TestHumanHandler(t *testing.T) {
	h := &Handler{
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Humans: &fakeHumanStore{records: []*HumanRecord{{Username: "alice", Document: []byte(humanDocJSON)}}},
	}

	rec := hServe(h, http.MethodGet, "/api/v1/humans", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) || strings.Contains(rec.Body.String(), "initialPassword") {
		t.Fatalf("list = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"systemAdmin":true`) {
		t.Fatalf("systemAdmin missing: %s", rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/humans/alice", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"initialPassword":"one-shot"`) {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/humans?fields=summary", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"displayName":"Alice"`) || strings.Contains(rec.Body.String(), "accessibleTeams") {
		t.Fatalf("summary = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/humans?fields=bogus", "", adminID(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad fields = %d", rec.Code)
	}

	human := humanIDForTest()
	rec = hServe(h, http.MethodGet, "/api/v1/humans", "", human, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human list = %d, want 403", rec.Code)
	}

	rec = hServe(h, http.MethodGet, "/api/v1/humans/missing", "", adminID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing = %d, want 404", rec.Code)
	}

	rec = hServe(h, http.MethodGet, "/api/v1/humans", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", rec.Code)
	}
}

func humanIDForTest() *identity.Identity {
	return &identity.Identity{Role: identity.RoleHuman, Username: "alice", Teams: []string{"team-a"}}
}
