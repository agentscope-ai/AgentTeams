//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestTeamImport covers R2-4's offline importer: Created/Unchanged/Updated
// across a re-import, immutable team_uid across a CR recreate (new uid), and
// per-item errors that do not abort the batch.
func TestTeamImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{"DELETE FROM team_projections", "DELETE FROM teams"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	docA := json.RawMessage(`{"metadata":{"name":"import-a","uid":"crd-a"},"spec":{"teamName":"Team A"},"status":{"phase":"Active","totalWorkers":2}}`)
	docB := json.RawMessage(`{"metadata":{"name":"import-b","uid":"crd-b"},"spec":{},"status":{}}`)
	res1, err := h.store.ImportTeams(ctx, []json.RawMessage{docA, docB, json.RawMessage(`{"metadata":{}}`)})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res1.Created != 2 || res1.Updated != 0 || res1.Unchanged != 0 || len(res1.Errors) != 1 {
		t.Fatalf("first import = %+v", res1)
	}

	a, err := h.store.GetTeam(ctx, "import-a")
	if err != nil {
		t.Fatalf("get a: %v", err)
	}
	if len(a.TeamUID) != 26 || a.Response().TeamName != "Team A" || a.Response().TotalWorkers != 2 {
		t.Fatalf("imported a = %+v response=%+v", a, a.Response())
	}
	firstUID := a.TeamUID

	res2, err := h.store.ImportTeams(ctx, []json.RawMessage{docA, docB})
	if err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if res2.Created != 0 || res2.Updated != 0 || res2.Unchanged != 2 {
		t.Fatalf("re-import = %+v", res2)
	}
	a, _ = h.store.GetTeam(ctx, "import-a")
	if a.TeamUID != firstUID {
		t.Fatalf("team_uid changed on re-import: %s -> %s", firstUID, a.TeamUID)
	}

	docA2 := json.RawMessage(`{"metadata":{"name":"import-a","uid":"crd-a"},"spec":{"teamName":"Team A2"},"status":{"phase":"Degraded"}}`)
	res3, err := h.store.ImportTeams(ctx, []json.RawMessage{docA2})
	if err != nil {
		t.Fatalf("update import: %v", err)
	}
	if res3.Updated != 1 || res3.Unchanged != 0 {
		t.Fatalf("update import = %+v", res3)
	}
	a, _ = h.store.GetTeam(ctx, "import-a")
	if a.Response().TeamName != "Team A2" || a.Response().Phase != "Degraded" {
		t.Fatalf("updated response = %+v", a.Response())
	}

	// A recreated CR (new metadata.uid) keeps the service team_uid (D35).
	docA3 := json.RawMessage(`{"metadata":{"name":"import-a","uid":"crd-a-new"},"spec":{"teamName":"Team A2"},"status":{"phase":"Degraded"}}`)
	res4, err := h.store.ImportTeams(ctx, []json.RawMessage{docA3})
	if err != nil {
		t.Fatalf("recreate import: %v", err)
	}
	if res4.Updated != 1 {
		t.Fatalf("recreate import = %+v", res4)
	}
	a, _ = h.store.GetTeam(ctx, "import-a")
	if a.TeamUID != firstUID {
		t.Fatalf("team_uid changed on CR recreate: %s -> %s", firstUID, a.TeamUID)
	}
	if a.Response().TeamName != "Team A2" {
		t.Fatalf("recreate response = %+v", a.Response())
	}

	badAnnotation := json.RawMessage(`{"metadata":{"name":"bad-uid","uid":"x","annotations":{"agentteams.io/team-id":"not-a-ulid"}},"spec":{},"status":{}}`)
	res5, _ := h.store.ImportTeams(ctx, []json.RawMessage{badAnnotation})
	if len(res5.Errors) != 1 || !strings.Contains(res5.Errors[0], "ULID") {
		t.Fatalf("bad annotation = %+v", res5.Errors)
	}

}
