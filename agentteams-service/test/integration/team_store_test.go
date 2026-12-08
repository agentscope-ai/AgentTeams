//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// TestTeamStoreReadPath exercises res.teams + team_projections on a real
// engine: projection present, projection missing (identity fallback), order
// and not-found.
func TestTeamStoreReadPath(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()

	for _, q := range []string{"DELETE FROM team_deletions", "DELETE FROM team_projections", "DELETE FROM teams"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}
	insertTeam := func(uid, slug, display, status string) {
		t.Helper()
		if _, err := h.res.ExecContext(ctx,
			"INSERT INTO teams (team_uid, team_slug, display_name, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)",
			uid, slug, display, status, now, now); err != nil {
			t.Fatalf("insert team %s: %v", slug, err)
		}
	}
	insertTeam("01TEAM0000000000000000001", "alpha", "Alpha", "Active")
	insertTeam("01TEAM0000000000000000002", "beta", "Beta", "Pending")

	doc := `{"metadata":{"name":"alpha"},"spec":{"teamName":"Alpha Display","workerMembers":[{"name":"leader","role":"team_leader"}]},"status":{"phase":"Active","totalWorkers":2}}`
	if _, err := h.res.ExecContext(ctx,
		"INSERT INTO team_projections (team_uid, team_json, updated_at) VALUES (?, ?, ?)",
		"01TEAM0000000000000000001", doc, now); err != nil {
		t.Fatalf("insert projection: %v", err)
	}

	list, err := h.store.ListTeams(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].Slug != "alpha" || list[1].Slug != "beta" {
		t.Fatalf("list = %+v, want alpha,beta", list)
	}
	alpha := list[0].Response()
	if alpha.Name != "alpha" || alpha.TeamName != "Alpha Display" || alpha.LeaderName != "leader" || alpha.TotalWorkers != 2 {
		t.Fatalf("alpha response = %+v", alpha)
	}
	beta := list[1].Response()
	if beta.Name != "beta" || beta.TeamName != "Beta" || beta.Phase != "Pending" {
		t.Fatalf("beta fallback = %+v", beta)
	}

	got, err := h.store.GetTeam(ctx, "alpha")
	if err != nil || got.Slug != "alpha" {
		t.Fatalf("get alpha = %+v err=%v", got, err)
	}
	if !strings.Contains(string(got.Document), "Alpha Display") {
		t.Fatalf("document = %s", got.Document)
	}
	if _, err := h.store.GetTeam(ctx, "missing"); !errors.Is(err, resources.ErrNotFound) {
		t.Fatalf("missing team err = %v, want ErrNotFound", err)
	}

	if _, err := h.res.ExecContext(ctx,
		"INSERT INTO team_deletions (team_uid, deleted_at, reason) VALUES (?, ?, 'test')",
		"01TEAM0000000000000000001", now); err != nil {
		t.Fatalf("insert tombstone: %v", err)
	}
	list, err = h.store.ListTeams(ctx)
	if err != nil || len(list) != 1 || list[0].Slug != "beta" {
		t.Fatalf("list after delete = %+v err=%v", list, err)
	}
	if _, err := h.store.GetTeam(ctx, "alpha"); !errors.Is(err, resources.ErrNotFound) {
		t.Fatalf("deleted team err = %v, want ErrNotFound", err)
	}

	if _, err := h.store.ImportTeams(ctx, []json.RawMessage{[]byte(doc)}); err != nil {
		t.Fatalf("re-import after delete: %v", err)
	}
	got, err = h.store.GetTeam(ctx, "alpha")
	if err != nil || got.Slug != "alpha" {
		t.Fatalf("re-import did not clear tombstone: %+v err=%v", got, err)
	}
}
