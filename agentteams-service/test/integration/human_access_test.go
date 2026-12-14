//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// TestHumanAccessAndProjectRole covers R2-6a: Human.spec accessibleTeams/
// accessibleWorkers expand into human_teams/human_workers, and the ACL
// resolver applies Q5 (direct member role overrides inherited team grants).
func TestHumanAccessAndProjectRole(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{
		"DELETE FROM human_teams", "DELETE FROM human_workers", "DELETE FROM human_deletions",
		"DELETE FROM humans", "DELETE FROM project_members", "DELETE FROM project_teams", "DELETE FROM teams",
	} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	human := json.RawMessage(`{"metadata":{"name":"alice"},"spec":{"displayName":"Alice","permissionLevel":2,"accessibleTeams":["team-a","team-b"],"accessibleWorkers":["w1"]},"status":{"phase":"Active"}}`)
	if _, err := h.store.ImportHumans(ctx, []json.RawMessage{human}); err != nil {
		t.Fatalf("import human: %v", err)
	}
	uid, err := h.store.ResolveHumanUID(ctx, "alice")
	if err != nil {
		t.Fatalf("resolve uid: %v", err)
	}
	access, err := h.store.GetHumanAccess(ctx, uid)
	if err != nil {
		t.Fatalf("get access: %v", err)
	}
	if !reflect.DeepEqual(access.Teams, []string{"team-a", "team-b"}) || !reflect.DeepEqual(access.Workers, []string{"w1"}) {
		t.Fatalf("access = %+v", access)
	}

	human2 := json.RawMessage(`{"metadata":{"name":"alice"},"spec":{"displayName":"Alice","permissionLevel":2,"accessibleTeams":["team-b"],"accessibleWorkers":["w2"]},"status":{"phase":"Active"}}`)
	if _, err := h.store.ImportHumans(ctx, []json.RawMessage{human2}); err != nil {
		t.Fatalf("re-import human: %v", err)
	}
	access, _ = h.store.GetHumanAccess(ctx, uid)
	if !reflect.DeepEqual(access.Teams, []string{"team-b"}) || !reflect.DeepEqual(access.Workers, []string{"w2"}) {
		t.Fatalf("narrowed access = %+v", access)
	}

	teams := []json.RawMessage{
		json.RawMessage(`{"metadata":{"name":"team-a"},"spec":{"teamName":"A"},"status":{"phase":"Active"}}`),
		json.RawMessage(`{"metadata":{"name":"team-b"},"spec":{"teamName":"B"},"status":{"phase":"Active"}}`),
	}
	if _, err := h.store.ImportTeams(ctx, teams); err != nil {
		t.Fatalf("import teams: %v", err)
	}
	recA, err := h.store.GetTeam(ctx, "team-a")
	if err != nil {
		t.Fatalf("get team-a: %v", err)
	}
	recB, err := h.store.GetTeam(ctx, "team-b")
	if err != nil {
		t.Fatalf("get team-b: %v", err)
	}

	const (
		pDirect = "01PROJECTDIRECT0000000001"
		pTeamRW = "01PROJECTTEAMRW0000000001"
		pTeamRO = "01PROJECTTEAMRO0000000001"
		pNone   = "01PROJECTNONE000000000001"
		pOwner  = "01PROJECTOWNER00000000001"
	)
	grant := func(projectUID, teamUID, mode, role string) {
		t.Helper()
		if _, err := h.res.ExecContext(ctx,
			"INSERT INTO project_teams (project_uid, team_uid, role, access_mode, granted_by_type, granted_by_uid, granted_at) VALUES (?, ?, ?, ?, 'system', '', ?)",
			projectUID, teamUID, role, mode, time.Now().UTC()); err != nil {
			t.Fatalf("insert project_teams: %v", err)
		}
	}
	grant(pDirect, recA.TeamUID, "rw", "participant")
	grant(pTeamRW, recB.TeamUID, "rw", "participant")
	grant(pTeamRO, recB.TeamUID, "ro", "participant")
	grant(pOwner, recA.TeamUID, "ro", "participant")

	if _, err := h.res.ExecContext(ctx,
		"INSERT INTO project_members (project_uid, principal_type, principal_uid, role, granted_by_type, granted_by_uid, granted_at) VALUES (?, 'human', ?, 'reader', 'system', '', ?)",
		pDirect, uid, time.Now().UTC()); err != nil {
		t.Fatalf("insert direct member: %v", err)
	}
	if _, err := h.res.ExecContext(ctx,
		"INSERT INTO project_members (project_uid, principal_type, principal_uid, role, granted_by_type, granted_by_uid, granted_at) VALUES (?, 'human', ?, 'owner', 'system', '', ?)",
		pOwner, uid, time.Now().UTC()); err != nil {
		t.Fatalf("insert owner member: %v", err)
	}

	cases := []struct {
		project string
		want    string
	}{
		{pDirect, "reader"},      // Q5: direct overrides team rw
		{pTeamRW, "contributor"}, // inherited rw
		{pTeamRO, "reader"},      // inherited ro
		{pOwner, "owner"},        // direct owner
	}
	for _, tc := range cases {
		got, err := h.store.EffectiveProjectRole(ctx, tc.project, uid)
		if err != nil || got != tc.want {
			t.Fatalf("role(%s) = %q err=%v, want %q", tc.project, got, err, tc.want)
		}
	}
	if _, err := h.store.EffectiveProjectRole(ctx, pNone, uid); !errors.Is(err, resources.ErrNoProjectRole) {
		t.Fatalf("no-grant err = %v, want ErrNoProjectRole", err)
	}
}
