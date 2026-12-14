package resources

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

type fakeTeamStore struct {
	records []*TeamRecord
	listErr error
	getErr  error
}

func (f *fakeTeamStore) ListTeams(context.Context) ([]*TeamRecord, error) {
	return f.records, f.listErr
}

func (f *fakeTeamStore) GetTeam(_ context.Context, slug string) (*TeamRecord, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	for _, rec := range f.records {
		if rec.Slug == slug {
			return rec, nil
		}
	}
	return nil, ErrNotFound
}

func newTeamHandler(records ...*TeamRecord) (*Handler, *fakeTeamStore) {
	st := &fakeTeamStore{records: records}
	return &Handler{
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Teams: st,
	}, st
}

func TestTeamHandlerListVisibility(t *testing.T) {
	h, _ := newTeamHandler(
		&TeamRecord{Slug: "alpha", DisplayName: "Alpha", Status: "Active"},
		&TeamRecord{Slug: "beta", DisplayName: "Beta", Status: "Active"},
	)

	rec := hServe(h, http.MethodGet, "/api/v1/teams", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":2`) {
		t.Fatalf("admin list = %d %s", rec.Code, rec.Body.String())
	}

	human := &identity.Identity{Role: identity.RoleHuman, Username: "h1", Teams: []string{"alpha"}}
	rec = hServe(h, http.MethodGet, "/api/v1/teams", "", human, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":1`) || strings.Contains(rec.Body.String(), "beta") {
		t.Fatalf("scoped list = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/teams", "", workerID(), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("worker list = %d, want 403", rec.Code)
	}

	rec = hServe(h, http.MethodGet, "/api/v1/teams", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous list = %d, want 401", rec.Code)
	}
}

func TestTeamHandlerGetVisibility(t *testing.T) {
	h, _ := newTeamHandler(
		&TeamRecord{Slug: "alpha", DisplayName: "Alpha", Status: "Active"},
		&TeamRecord{Slug: "beta", DisplayName: "Beta", Status: "Active"},
	)

	rec := hServe(h, http.MethodGet, "/api/v1/teams/alpha", "", adminID(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin get = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"workerMembers":null`) || !strings.Contains(rec.Body.String(), `"teamName":"Alpha"`) {
		t.Fatalf("fallback body = %s", rec.Body.String())
	}

	human := &identity.Identity{Role: identity.RoleHuman, Username: "h1", Teams: []string{"alpha"}}
	rec = hServe(h, http.MethodGet, "/api/v1/teams/alpha", "", human, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped get own = %d", rec.Code)
	}
	rec = hServe(h, http.MethodGet, "/api/v1/teams/beta", "", human, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("scoped get other = %d, want 404", rec.Code)
	}
	rec = hServe(h, http.MethodGet, "/api/v1/teams/missing", "", adminID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing get = %d, want 404", rec.Code)
	}
}

func TestTeamHandlerFieldsProjection(t *testing.T) {
	h, _ := newTeamHandler(&TeamRecord{Slug: "alpha", DisplayName: "Alpha", Status: "Active", Document: []byte(teamDocJSON)})

	rec := hServe(h, http.MethodGet, "/api/v1/teams?fields=summary", "", adminID(), nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("summary list = %d %s", rec.Code, body)
	}
	if !strings.Contains(body, `"leaderReady":true`) || !strings.Contains(body, `"workerNames":["w1"]`) {
		t.Fatalf("summary missing fields: %s", body)
	}
	if strings.Contains(body, "workerMembers") || strings.Contains(body, "admin") || strings.Contains(body, "llm") {
		t.Fatalf("summary leaked full fields: %s", body)
	}

	rec = hServe(h, http.MethodGet, "/api/v1/teams?fields=all", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "workerMembers") {
		t.Fatalf("all list = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/teams?fields=bogus", "", adminID(), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid fields value") {
		t.Fatalf("bad fields = %d %s", rec.Code, rec.Body.String())
	}
	rec = hServe(h, http.MethodGet, "/api/v1/teams?fields=summary,all", "", adminID(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("combined fields = %d, want 400", rec.Code)
	}
}

func TestTeamHandlerStoreErrors(t *testing.T) {
	h, st := newTeamHandler()
	st.listErr = errors.New("db down")
	rec := hServe(h, http.MethodGet, "/api/v1/teams", "", adminID(), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("list error = %d, want 500", rec.Code)
	}
	st.getErr = errors.New("db down")
	rec = hServe(h, http.MethodGet, "/api/v1/teams/alpha", "", adminID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get store error = %d, want 404 (not found shape)", rec.Code)
	}
}
