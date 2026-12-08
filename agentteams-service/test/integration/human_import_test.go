//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestHumanImport covers R2-4d: raw Human CR projection, stable human_uid,
// semantic idempotency and the optional annotation.
func TestHumanImport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{"DELETE FROM human_teams", "DELETE FROM human_workers", "DELETE FROM human_deletions", "DELETE FROM humans"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	doc := json.RawMessage(`{"metadata":{"name":"alice","uid":"crd-h"},"spec":{"displayName":"Alice","permissionLevel":2,"accessibleTeams":["team-a"]},"status":{"phase":"Active","matrixUserID":"@alice:mtx"}}`)
	res, err := h.store.ImportHumans(ctx, []json.RawMessage{doc})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Created != 1 || res.Updated != 0 || res.Unchanged != 0 {
		t.Fatalf("first import = %+v", res)
	}
	got, err := h.store.GetHumanByUsername(ctx, "alice")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.HumanUID) != 26 || !strings.Contains(string(got.Document), "Alice") {
		t.Fatalf("record = %+v", got)
	}
	uid := got.HumanUID

	res, err = h.store.ImportHumans(ctx, []json.RawMessage{doc})
	if err != nil || res.Unchanged != 1 || res.Created != 0 {
		t.Fatalf("replay = %+v err=%v", res, err)
	}
	got, _ = h.store.GetHumanByUsername(ctx, "alice")
	if got.HumanUID != uid {
		t.Fatalf("human_uid changed: %s -> %s", uid, got.HumanUID)
	}

	doc2 := json.RawMessage(`{"metadata":{"name":"alice","uid":"crd-h"},"spec":{"displayName":"Alice 2","permissionLevel":1},"status":{"phase":"Active"}}`)
	res, err = h.store.ImportHumans(ctx, []json.RawMessage{doc2})
	if err != nil || res.Updated != 1 {
		t.Fatalf("update = %+v err=%v", res, err)
	}
	got, _ = h.store.GetHumanByUsername(ctx, "alice")
	if got.HumanUID != uid || !strings.Contains(string(got.Document), "Alice 2") {
		t.Fatalf("updated record = %+v", got)
	}

	// Annotation pins the id for a new human; a conflicting one is an error.
	annotated := json.RawMessage(`{"metadata":{"name":"bob","annotations":{"agentteams.io/human-id":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}},"spec":{"displayName":"Bob"},"status":{}}`)
	res, err = h.store.ImportHumans(ctx, []json.RawMessage{annotated})
	if err != nil || res.Created != 1 {
		t.Fatalf("annotated import = %+v err=%v", res, err)
	}
	bob, _ := h.store.GetHumanByUsername(ctx, "bob")
	if bob.HumanUID != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("annotated uid = %q", bob.HumanUID)
	}
	conflict := json.RawMessage(`{"metadata":{"name":"bob","annotations":{"agentteams.io/human-id":"01ARZ3NDEKTSV4RRFFQ69G5FAW"}},"spec":{},"status":{}}`)
	res, _ = h.store.ImportHumans(ctx, []json.RawMessage{conflict})
	if len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "conflicts") {
		t.Fatalf("conflict = %+v", res.Errors)
	}

	res, _ = h.store.ImportHumans(ctx, []json.RawMessage{json.RawMessage(`{"metadata":{}}`)})
	if len(res.Errors) != 1 {
		t.Fatalf("bad item = %+v", res)
	}
}
