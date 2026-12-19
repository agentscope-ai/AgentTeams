//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
)

// TestTeamImportMemberships: Team.spec.workerMembers is imported into
// worker_memberships, removed when the team drops a member, and moved when
// the same worker appears on another team.
func TestTeamImportMemberships(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{"DELETE FROM worker_memberships", "DELETE FROM team_deletions", "DELETE FROM team_projections", "DELETE FROM teams"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	docC := json.RawMessage(`{"metadata":{"name":"mem-c","uid":"crd-c"},"spec":{"workerMembers":[{"name":"w-leader","role":"team_leader"},{"name":"w-worker","role":"worker"}]},"status":{"phase":"Active"}}`)
	if _, err := h.store.ImportTeams(ctx, []json.RawMessage{docC}); err != nil {
		t.Fatalf("import c: %v", err)
	}
	leader, err := h.store.GetWorkerMembership(ctx, "w-leader")
	if err != nil || leader == nil || leader.TeamSlug != "mem-c" || leader.Role != "team_leader" {
		t.Fatalf("leader membership = %+v err=%v", leader, err)
	}
	worker, err := h.store.GetWorkerMembership(ctx, "w-worker")
	if err != nil || worker == nil || worker.TeamSlug != "mem-c" || worker.Role != "worker" {
		t.Fatalf("worker membership = %+v err=%v", worker, err)
	}
	if got := h.count(t, "worker_memberships"); got != 2 {
		t.Fatalf("memberships = %d, want 2", got)
	}

	docC2 := json.RawMessage(`{"metadata":{"name":"mem-c","uid":"crd-c"},"spec":{"workerMembers":[{"name":"w-worker","role":"worker"}]},"status":{"phase":"Active"}}`)
	if _, err := h.store.ImportTeams(ctx, []json.RawMessage{docC2}); err != nil {
		t.Fatalf("re-import c: %v", err)
	}
	if m, err := h.store.GetWorkerMembership(ctx, "w-leader"); err != nil || m != nil {
		t.Fatalf("removed leader membership = %+v err=%v", m, err)
	}

	docD := json.RawMessage(`{"metadata":{"name":"mem-d","uid":"crd-d"},"spec":{"workerMembers":[{"name":"w-worker","role":"team_leader"}]},"status":{"phase":"Pending"}}`)
	if _, err := h.store.ImportTeams(ctx, []json.RawMessage{docD}); err != nil {
		t.Fatalf("import d: %v", err)
	}
	worker, err = h.store.GetWorkerMembership(ctx, "w-worker")
	if err != nil || worker == nil || worker.TeamSlug != "mem-d" || worker.Role != "team_leader" {
		t.Fatalf("moved membership = %+v err=%v", worker, err)
	}

	// Invalid role is a per-item error, not a partial team write.
	bad := json.RawMessage(`{"metadata":{"name":"mem-bad","uid":"crd-bad"},"spec":{"workerMembers":[{"name":"w1","role":"owner"}]},"status":{}}`)
	res, err := h.store.ImportTeams(ctx, []json.RawMessage{bad})
	if err != nil {
		t.Fatalf("bad import: %v", err)
	}
	if len(res.Errors) != 1 || res.Created != 0 {
		t.Fatalf("bad role result = %+v", res)
	}
}
