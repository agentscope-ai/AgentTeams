package resources

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

func leaderScopeHumanRecord(name string, level int, accessible []string, matrixID string) *HumanRecord {
	doc, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"name": name, "labels": map[string]string{}},
		"spec": map[string]any{
			"displayName": name, "permissionLevel": level, "accessibleTeams": accessible,
		},
		"status": map[string]any{"phase": "Active", "matrixUserID": matrixID},
	})
	return &HumanRecord{Username: name, Document: doc}
}

func leaderScopeTeamRecord(slug, teamName, adminName, adminID string, members []TeamMemberSpec) *TeamRecord {
	spec := map[string]any{"teamName": teamName}
	if adminName != "" {
		spec["admin"] = map[string]any{"name": adminName, "matrixUserId": adminID}
	}
	if len(members) > 0 {
		spec["humanMembers"] = members
	}
	doc, _ := json.Marshal(map[string]any{
		"metadata": map[string]any{"name": slug},
		"spec":     spec,
	})
	return &TeamRecord{Slug: slug, DisplayName: teamName, Status: "Active", Document: doc}
}

func leaderScopeFixtures() ([]*HumanRecord, []*TeamRecord) {
	humans := []*HumanRecord{
		leaderScopeHumanRecord("root", 1, []string{"team-b"}, "@root:test"),
		leaderScopeHumanRecord("alice", 2, []string{"team-a"}, "@alice:test"),
		leaderScopeHumanRecord("alice-display", 2, []string{"Team A"}, "@alice-display:test"),
		leaderScopeHumanRecord("a-admin", 2, nil, "@a-admin:test"),
		leaderScopeHumanRecord("a-admin-by-id", 2, nil, "@a-admin:test"),
		leaderScopeHumanRecord("a-admin-impostor", 2, nil, "@other:test"),
		leaderScopeHumanRecord("a-member", 2, nil, "@a-member:test"),
		leaderScopeHumanRecord("a-member-name", 2, nil, "@a-member-name:test"),
		leaderScopeHumanRecord("l3-team-scoped", 3, []string{"team-a"}, "@l3:test"),
		leaderScopeHumanRecord("bob", 2, []string{"team-b"}, "@bob:test"),
		leaderScopeHumanRecord("carol", 3, []string{"team-b"}, "@carol:test"),
	}
	teams := []*TeamRecord{
		leaderScopeTeamRecord("team-a", "Team A", "a-admin", "@a-admin:test", []TeamMemberSpec{
			{Name: "a-member", MatrixUserID: "@a-member:test"},
			{Name: "a-member-name"},
		}),
		leaderScopeTeamRecord("team-b", "Team B", "b-admin", "@b-admin:test", nil),
	}
	return humans, teams
}

func newLeaderScopeHumanHandler(teamErr error) *Handler {
	humans, teams := leaderScopeFixtures()
	return &Handler{
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Humans: &fakeHumanStore{records: humans},
		Teams:  &fakeTeamStore{records: teams, getErr: teamErr},
	}
}

func leaderScopeIdentity(team string) *identity.Identity {
	return &identity.Identity{Role: identity.RoleTeamLeader, Username: "a-lead", Team: team}
}

// TestHumanListLeaderScope pins the Leader DM admission read boundary in the
// service read path (the active R3 path under HUMAN_READ_CUTOVER): a Team
// Leader's GET /api/v1/humans only returns L1 humans, humans whose
// accessibleTeams covers the leader's Team (slug or display name), and the
// Team's admin/humanMembers. Other Teams' humans never leak.
func TestHumanListLeaderScope(t *testing.T) {
	h := newLeaderScopeHumanHandler(nil)
	rec := hServe(h, http.MethodGet, "/api/v1/humans", "", leaderScopeIdentity("team-a"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("leader list = %d %s", rec.Code, rec.Body.String())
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

func TestHumanListLeaderScopeProjectsFieldsBeforeTotal(t *testing.T) {
	h := newLeaderScopeHumanHandler(nil)
	rec := hServe(h, http.MethodGet, "/api/v1/humans?fields=summary", "", leaderScopeIdentity("team-a"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("leader summary = %d %s", rec.Code, rec.Body.String())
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
	}
}

func TestHumanListLeaderScopeFailsClosedWithoutReadableTeam(t *testing.T) {
	for _, tc := range []struct {
		name    string
		team    string
		teamErr error
		noStore bool
	}{
		{name: "empty caller team", team: ""},
		{name: "team not found", team: "missing-team"},
		{name: "team read error", team: "team-a", teamErr: errors.New("db unavailable")},
		{name: "no team store", team: "team-a", noStore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLeaderScopeHumanHandler(tc.teamErr)
			if tc.noStore {
				humans, _ := leaderScopeFixtures()
				h = &Handler{
					Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
					Humans: &fakeHumanStore{records: humans},
				}
			}
			for _, target := range []string{"/api/v1/humans", "/api/v1/humans?fields=summary"} {
				rec := hServe(h, http.MethodGet, target, "", leaderScopeIdentity(tc.team), nil)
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

// TestHumanListLeaderScopeLeavesOtherRolesUnchanged pins that the leader
// scope is additive: admin/manager still list every human, and a Leader's
// detail read (get) stays admin/manager-only.
func TestHumanListLeaderScopeLeavesOtherRolesUnchanged(t *testing.T) {
	humans, _ := leaderScopeFixtures()
	for _, caller := range []*identity.Identity{
		{Role: identity.RoleAdmin, Username: "admin"},
		{Role: identity.RoleManager, Username: "manager"},
	} {
		h := newLeaderScopeHumanHandler(nil)
		rec := hServe(h, http.MethodGet, "/api/v1/humans", "", caller, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s list = %d %s", caller.Role, rec.Code, rec.Body.String())
		}
		var body HumanListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if body.Total != len(humans) {
			t.Fatalf("%s total = %d, want %d: %s", caller.Role, body.Total, len(humans), rec.Body.String())
		}
	}

	h := newLeaderScopeHumanHandler(nil)
	rec := hServe(h, http.MethodGet, "/api/v1/humans/root", "", leaderScopeIdentity("team-a"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("leader get human = %d, want 403: %s", rec.Code, rec.Body.String())
	}
}
