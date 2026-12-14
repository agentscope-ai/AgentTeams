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

type fakeMemberships struct {
	byName map[string]*WorkerMembership
	err    error
}

func (f *fakeMemberships) GetWorkerMembership(_ context.Context, name string) (*WorkerMembership, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byName[name], nil
}

func (f *fakeMemberships) ListWorkerMemberships(context.Context) (map[string]*WorkerMembership, error) {
	return f.byName, f.err
}

func TestHandlerWorkerMembershipEnrichment(t *testing.T) {
	store := newFakeStore(&Worker{Name: "member-w", Runtime: "qwenpaw"})
	memberships := &fakeMemberships{byName: map[string]*WorkerMembership{
		"member-w": {WorkerName: "member-w", TeamSlug: "team-a", Role: "team_leader"},
	}}
	h := &Handler{
		Store:       store,
		Memberships: memberships,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	rec := hServe(h, http.MethodGet, "/api/v1/workers/member-w", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"team":"team-a"`) || !strings.Contains(rec.Body.String(), `"role":"team_leader"`) {
		t.Fatalf("get = %d %s", rec.Code, rec.Body.String())
	}

	human := &identity.Identity{Role: identity.RoleHuman, Username: "h1", Teams: []string{"team-a"}}
	rec = hServe(h, http.MethodGet, "/api/v1/workers", "", human, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "member-w") {
		t.Fatalf("human list = %d %s", rec.Code, rec.Body.String())
	}

	other := &identity.Identity{Role: identity.RoleHuman, Username: "h2", Teams: []string{"team-b"}}
	rec = hServe(h, http.MethodGet, "/api/v1/workers", "", other, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":0`) {
		t.Fatalf("other-team list = %d %s", rec.Code, rec.Body.String())
	}

	rec = hServe(h, http.MethodGet, "/api/v1/workers?team=team-a", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "member-w") {
		t.Fatalf("team filter = %d %s", rec.Code, rec.Body.String())
	}
	rec = hServe(h, http.MethodGet, "/api/v1/workers?team=team-b", "", adminID(), nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"total":0`) {
		t.Fatalf("non-matching team filter = %d %s", rec.Code, rec.Body.String())
	}
}
