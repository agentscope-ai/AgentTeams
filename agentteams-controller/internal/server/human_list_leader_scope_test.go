package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// leaderHumanListFixtureClient serves the Team/Human fixtures for the
// leader-scoped GET /api/v1/humans tests. Only List (Team/Human) and Get
// (Team/Human) are functional.
type leaderHumanListFixtureClient struct {
	client.Client
	teams   []v1beta1.Team
	humans  []v1beta1.Human
	teamErr error
}

func (c *leaderHumanListFixtureClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch l := list.(type) {
	case *v1beta1.TeamList:
		l.Items = make([]v1beta1.Team, len(c.teams))
		copy(l.Items, c.teams)
	case *v1beta1.HumanList:
		l.Items = make([]v1beta1.Human, len(c.humans))
		copy(l.Items, c.humans)
	default:
		return fmt.Errorf("leaderHumanListFixtureClient: unsupported list type %T", list)
	}
	return nil
}

func (c *leaderHumanListFixtureClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch o := obj.(type) {
	case *v1beta1.Team:
		if c.teamErr != nil {
			return c.teamErr
		}
		for i := range c.teams {
			if c.teams[i].Name == key.Name && c.teams[i].Namespace == key.Namespace {
				*o = c.teams[i]
				return nil
			}
		}
		return apierrors.NewNotFound(schema.GroupResource{Resource: "teams"}, key.Name)
	case *v1beta1.Human:
		for i := range c.humans {
			if c.humans[i].Name == key.Name && c.humans[i].Namespace == key.Namespace {
				*o = c.humans[i]
				return nil
			}
		}
		return apierrors.NewNotFound(schema.GroupResource{Resource: "humans"}, key.Name)
	default:
		return fmt.Errorf("leaderHumanListFixtureClient: unsupported get type %T", obj)
	}
}

func leaderScopedHuman(name string, level int, accessible []string, matrixID string) v1beta1.Human {
	human := v1beta1.Human{}
	human.Name = name
	human.Namespace = "default"
	human.Spec.DisplayName = name
	human.Spec.PermissionLevel = level
	human.Spec.AccessibleTeams = accessible
	human.Status.MatrixUserID = matrixID
	return human
}

func leaderScopedFixtures() (*v1beta1.Team, *v1beta1.Team, []v1beta1.Human) {
	teamA := &v1beta1.Team{}
	teamA.Name = "team-a"
	teamA.Namespace = "default"
	teamA.Spec.TeamName = "Team A"
	teamA.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "a-admin", MatrixUserID: "@a-admin:test"}
	teamA.Spec.HumanMembers = []v1beta1.TeamMemberSpec{
		{Name: "a-member", MatrixUserID: "@a-member:test"},
		{Name: "a-member-name"}, // no Matrix id: match by name
	}

	teamB := &v1beta1.Team{}
	teamB.Name = "team-b"
	teamB.Namespace = "default"
	teamB.Spec.TeamName = "Team B"
	teamB.Spec.Admin = &v1beta1.TeamAdminSpec{Name: "b-admin", MatrixUserID: "@b-admin:test"}

	humans := []v1beta1.Human{
		leaderScopedHuman("root", 1, []string{"team-b"}, "@root:test"),
		leaderScopedHuman("alice", 2, []string{"team-a"}, "@alice:test"),
		leaderScopedHuman("alice-display", 2, []string{"Team A"}, "@alice-display:test"),
		leaderScopedHuman("a-admin", 2, nil, "@a-admin:test"),
		leaderScopedHuman("a-admin-by-id", 2, nil, "@a-admin:test"),
		leaderScopedHuman("a-admin-impostor", 2, nil, "@other:test"),
		leaderScopedHuman("a-member", 2, nil, "@a-member:test"),
		leaderScopedHuman("a-member-name", 2, nil, "@a-member-name:test"),
		leaderScopedHuman("l3-team-scoped", 3, []string{"team-a"}, "@l3:test"),
		leaderScopedHuman("bob", 2, []string{"team-b"}, "@bob:test"),
		leaderScopedHuman("carol", 3, []string{"team-b"}, "@carol:test"),
	}
	return teamA, teamB, humans
}

func leaderHumanListHandler(t *testing.T) (*ResourceHandler, *leaderHumanListFixtureClient) {
	t.Helper()
	teamA, teamB, humans := leaderScopedFixtures()
	cl := &leaderHumanListFixtureClient{teams: []v1beta1.Team{*teamA, *teamB}, humans: humans}
	return NewResourceHandler(cl, "default", nil, "", nil), cl
}

func leaderCaller(team string) *authpkg.CallerIdentity {
	return &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "a-lead", Team: team}
}

// TestListHumansLeaderScope pins the Leader DM admission read boundary:
// GET /api/v1/humans for a Team Leader only returns L1 humans, humans whose
// accessibleTeams covers the leader's Team (resource or display name), and
// the Team's admin/humanMembers. Other Teams' humans (and an unreadable or
// empty Team) never leak through.
func TestListHumansLeaderScope(t *testing.T) {
	handler, _ := leaderHumanListHandler(t)

	req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/humans", nil), leaderCaller("team-a"))
	rec := httptest.NewRecorder()
	handler.ListHumans(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("leader list status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body HumanListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	want := map[string]bool{
		"root": true, "alice": true, "alice-display": true,
		"a-admin": true, "a-admin-by-id": true, "a-member": true, "a-member-name": true,
		"l3-team-scoped": true,
	}
	if body.Total != len(want) {
		t.Fatalf("leader total = %d, want %d: %s", body.Total, len(want), rec.Body.String())
	}
	got := make(map[string]bool, len(body.Humans))
	for _, human := range body.Humans {
		got[human.Name] = true
	}
	for name := range want {
		if !got[name] {
			t.Errorf("leader list missing in-scope human %q: %s", name, rec.Body.String())
		}
	}
	for _, hidden := range []string{"bob", "carol", "a-admin-impostor"} {
		if got[hidden] {
			t.Errorf("leader list leaked out-of-scope human %q: %s", hidden, rec.Body.String())
		}
	}
}

func TestListHumansLeaderScopeProjectsFieldsBeforeTotal(t *testing.T) {
	handler, _ := leaderHumanListHandler(t)

	req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/humans?fields=summary", nil), leaderCaller("team-a"))
	rec := httptest.NewRecorder()
	handler.ListHumans(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("leader summary status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Humans []map[string]any `json:"humans"`
		Total  int              `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body.Total != 8 || len(body.Humans) != 8 {
		t.Fatalf("leader summary total=%d humans=%d, want 8/8: %s", body.Total, len(body.Humans), rec.Body.String())
	}
	for _, row := range body.Humans {
		if _, ok := row["accessibleTeams"]; ok {
			t.Errorf("summary row leaked accessibleTeams: %v", row)
		}
		if _, ok := row["initialPassword"]; ok {
			t.Errorf("summary row leaked initialPassword: %v", row)
		}
	}
	if body.Total != len(body.Humans) {
		t.Errorf("total=%d does not match projected row count=%d", body.Total, len(body.Humans))
	}
}

func TestListHumansLeaderScopeFailsClosedWithoutReadableTeam(t *testing.T) {
	for _, tc := range []struct {
		name    string
		team    string
		teamErr error
	}{
		{name: "empty caller team", team: ""},
		{name: "team not found", team: "missing-team"},
		{name: "team read error", team: "team-a", teamErr: errors.New("apiserver unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, cl := leaderHumanListHandler(t)
			cl.teamErr = tc.teamErr
			for _, query := range []string{"", "?fields=summary"} {
				req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/humans"+query, nil), leaderCaller(tc.team))
				rec := httptest.NewRecorder()
				handler.ListHumans(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("fail-closed status = %d, want 200: %s", rec.Code, rec.Body.String())
				}
				var body struct {
					Humans []json.RawMessage `json:"humans"`
					Total  int               `json:"total"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode: %v (%s)", err, rec.Body.String())
				}
				if body.Total != 0 || len(body.Humans) != 0 {
					t.Fatalf("fail-closed returned total=%d humans=%d: %s", body.Total, len(body.Humans), rec.Body.String())
				}
			}
		})
	}
}

// TestListHumansAdminAndManagerKeepFullRegistry pins that the Leader scope
// is additive only: admin and manager still see every Human row.
func TestListHumansAdminAndManagerKeepFullRegistry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller *authpkg.CallerIdentity
	}{
		{name: "admin", caller: &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}},
		{name: "manager", caller: &authpkg.CallerIdentity{Role: authpkg.RoleManager, Username: "manager"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := leaderHumanListHandler(t)
			req := withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/humans", nil), tc.caller)
			rec := httptest.NewRecorder()
			handler.ListHumans(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			var body HumanListResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.Total != len(leaderScopedFixturesHumans()) {
				t.Fatalf("%s total = %d, want %d: %s", tc.name, body.Total, len(leaderScopedFixturesHumans()), rec.Body.String())
			}
		})
	}
}

func leaderScopedFixturesHumans() []v1beta1.Human {
	_, _, humans := leaderScopedFixtures()
	return humans
}
