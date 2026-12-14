package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// NMH structured-envelope pass-through (2026-11-18): the read endpoints carry
// the record's optional nmh envelope and the task-level nmhLock marker
// verbatim; a legacy record without them serializes byte-identically to the
// pre-NMH contract (the fields are omitempty).

func nmhRecord(extra map[string]any) map[string]any {
	record := map[string]any{
		"kind": "decision", "question": "Which node next?", "attempt": 2,
		"requestedAt": "2026-11-18T00:00:00Z", "resolved": false, "eventId": "ev_n1",
		"nmh": map[string]any{
			"kind": "nmh_question", "node": "D3", "index": 2, "total": 5, "phase": "explore",
		},
	}
	for k, v := range extra {
		record[k] = v
	}
	return record
}

func nmhLockMarker() map[string]any {
	return map[string]any{
		"locked_at": "2026-11-18T01:02:03Z",
		"nodes": []any{
			map[string]any{"id": "D1", "status": "answered", "answer": "a"},
			map[string]any{"id": "D2", "status": "answered", "answer": "b"},
		},
	}
}

func TestGetProjectAttention_NMHPassthrough(t *testing.T) {
	store, h := seedAttentionProject(t)
	putProject(store, "teams/alpha-team/shared/tasks/t1/meta.json", map[string]any{
		"task_id": "t1", "project_id": "p1", "title": "Task One", "status": "active",
		"nmhLock":   nmhLockMarker(),
		"attention": []any{nmhRecord(nil)},
	})
	// t2 keeps a legacy record: no nmh, no lock.
	putProject(store, "teams/alpha-team/shared/tasks/t2/meta.json", map[string]any{
		"task_id": "t2", "project_id": "p1", "title": "Task Two", "status": "planned",
		"attention": []any{map[string]any{
			"kind": "approval", "question": "Ship?", "attempt": 1,
			"requestedAt": "2026-11-17T00:00:00Z", "resolved": false,
		}},
	})

	resp := decodeAttention(t, getAttention(t, h, "p1", ""))
	if len(resp.Items) != 2 {
		t.Fatalf("items=%d, want 2", len(resp.Items))
	}
	var nmhItem, legacyItem *attentionItem
	for i := range resp.Items {
		switch resp.Items[i].TaskID {
		case "t1":
			nmhItem = &resp.Items[i]
		case "t2":
			legacyItem = &resp.Items[i]
		}
	}
	if nmhItem == nil || legacyItem == nil {
		t.Fatalf("missing items: %+v", resp.Items)
	}
	if nmhItem.NMH["node"] != "D3" || intFromAny(nmhItem.NMH["index"]) != 2 || intFromAny(nmhItem.NMH["total"]) != 5 {
		t.Fatalf("nmh passthrough: %+v", nmhItem.NMH)
	}
	if nmhItem.NMHLock["locked_at"] != "2026-11-18T01:02:03Z" {
		t.Fatalf("nmhLock passthrough: %+v", nmhItem.NMHLock)
	}
	if legacyItem.NMH != nil || legacyItem.NMHLock != nil {
		t.Fatalf("legacy record leaked NMH fields: nmh=%v lock=%v", legacyItem.NMH, legacyItem.NMHLock)
	}
	// Wire contract: the project endpoint's row keys are snake_case.
	data, err := json.Marshal(nmhItem)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "\"nmh\":") || !strings.Contains(string(data), "\"nmh_lock\":") {
		t.Fatalf("wire keys: %s", data)
	}
	// A legacy row must not carry the NMH keys at all.
	legacyData, err := json.Marshal(legacyItem)
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}
	if strings.Contains(string(legacyData), "nmh") {
		t.Fatalf("legacy wire row gained an NMH key: %s", legacyData)
	}
}

func TestGetTeamAttention_NMHPassthrough(t *testing.T) {
	store := ossfake.NewMemory()
	seedTeamAttentionProject(store, "alpha-team", "p1", []string{"t1", "t2"}, "alpha-team")
	putTaskAttention(store, "alpha-team", "t1", map[string]any{
		"nmhLock":   nmhLockMarker(),
		"attention": []any{nmhRecord(nil)},
	})
	putTaskAttention(store, "alpha-team", "t2", map[string]any{
		"attention": []any{map[string]any{
			"kind": "decision", "question": "Legacy?", "attempt": 1,
			"requestedAt": "2026-11-17T00:00:00Z", "resolved": false,
		}},
	})
	h := newTeamAttentionHandler(t, &mcLikeOSS{Memory: store}, team("alpha-team"))

	resp := decodeTeamAttention(t, getTeamAttention(t, h, "alpha-team", "?status=all"))
	if resp.Count != 2 {
		t.Fatalf("rows=%d, want 2", resp.Count)
	}
	var nmhRow, legacyRow *teamAttentionRow
	for i := range resp.Items {
		switch resp.Items[i].TaskID {
		case "t1":
			nmhRow = &resp.Items[i]
		case "t2":
			legacyRow = &resp.Items[i]
		}
	}
	if nmhRow == nil || legacyRow == nil {
		t.Fatalf("missing rows: %+v", resp.Items)
	}
	if nmhRow.NMH["node"] != "D3" || nmhRow.NMHLock["locked_at"] != "2026-11-18T01:02:03Z" {
		t.Fatalf("team row NMH: nmh=%v lock=%v", nmhRow.NMH, nmhRow.NMHLock)
	}
	if legacyRow.NMH != nil || legacyRow.NMHLock != nil {
		t.Fatalf("legacy row leaked NMH: %v %v", legacyRow.NMH, legacyRow.NMHLock)
	}
	// The team inbox row contract is camelCase; nmhLock must keep that.
	data, err := json.Marshal(nmhRow)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "\"nmh\":") || !strings.Contains(string(data), "\"nmhLock\":") {
		t.Fatalf("team wire keys: %s", data)
	}
}
