package server

// G1 round-trip tests: the r1 task-state backend must rebuild the same
// protocol meta.json document the file backend holds (task-cli-protocol §5:
// "文件后端与未来数据库后端必须通过同一测试"), including the raw persist
// watch and the typed hierarchy/handoff/lease fields the service extracts
// into columns.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

func TestR1ReconstructDocumentFullTypedOverlay(t *testing.T) {
	residual := json.RawMessage(`{"tasks":[{"id":"n1"}],"status":"stale","room_id":"!task:m"}`)
	rawPersist := json.RawMessage(`{"mode":"follow_up","goal":"g","generation":"gen-1","state":"tracking"}`)
	derivedPersist := json.RawMessage(`{"mode":"follow_up","goal":"g","generation":"gen-1","state":"expired"}`)
	f := r1TypedFields{
		ID: "t-1", Status: "assigned", Title: "T", Description: "spec text",
		ProjectUID: "p-1", AssigneeID: "@w1:test", ParentTaskID: "m-1",
		ExecutingTeamID: "team-x", TaskKind: "execution", TeamID: "team-x", MainTaskID: "m-1",
		ScopeType: "team", ScopeID: "team-x", SubmissionID: "",
		ReviewStatus: "none", ReviewRound: 1, MaxReviewRounds: 3, Reviewers: json.RawMessage(`["@u1:test"]`),
		Priority: 2, Attempt: 2, CreatedAt: "2026-12-29T10:00:00Z", UpdatedAt: "2026-12-29T11:00:00Z",
		CancelledAt: "0001-01-01T00:00:00Z", LeaseUntil: "0001-01-01T00:00:00Z",
		DecisionStatus: "open", CancelReason: "why", ReplacementTaskID: "task-2",
		AcceptanceRef: "acc-1", BlockedReason: "waiting",
		CreatorType: "user", CreatorID: "u1", LeaseHolderType: "worker", LeaseHolderID: "w1",
		RetryOfTaskID: "t-0", SourceEventID: "ev-1", FinalRecipientType: "human", FinalRecipientID: "u1",
		DispatchAgentID: "mgr-1", PersistJSON: rawPersist, Persist: derivedPersist,
	}
	doc, err := r1ReconstructDocument(residual, f)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"task_id": "t-1", "status": "assigned", "title": "T", "spec": "spec text",
		"project_id": "p-1", "assigned_to": "@w1:test", "parent_task_id": "m-1",
		"executing_team_id": "team-x", "task_kind": "execution", "team_id": "team-x", "main_task_id": "m-1",
		"scope_type": "team", "scope_id": "team-x", "review_status": "none", "max_review_rounds": float64(3),
		"priority": float64(2), "attempt": float64(2), "created_at": "2026-12-29T10:00:00Z",
		"updated_at": "2026-12-29T11:00:00Z", "decision_status": "open", "cancel_reason": "why",
		"replacement_task_id": "task-2", "acceptance_ref": "acc-1", "blocked_reason": "waiting",
		"creator_type": "user", "creator_id": "u1", "lease_holder_type": "worker", "lease_holder_id": "w1",
		"retry_of_task_id": "t-0", "source_event_id": "ev-1", "final_recipient_type": "human",
		"final_recipient_id": "u1", "dispatch_agent_id": "mgr-1",
	}
	for k, v := range want {
		if m[k] != v {
			t.Fatalf("doc[%q] = %v, want %v", k, m[k], v)
		}
	}
	// Row wins over a stale residual status; residual extras survive.
	if m["status"] != "assigned" {
		t.Fatalf("row status must win over residual: %v", m["status"])
	}
	if _, ok := m["tasks"]; !ok {
		t.Fatalf("residual plan nodes lost: %v", m)
	}
	if m["room_id"] != "!task:m" {
		t.Fatalf("residual room_id lost: %v", m)
	}
	// Raw persist wins over the derived view (the derived "expired" is a
	// read-time derivation, not the stored watch).
	var p map[string]any
	raw, _ := m["persist"].(map[string]any)
	if err := json.Unmarshal(mustJSON(t, m["persist"]), &p); err != nil || raw == nil {
		t.Fatalf("persist not overlaid: %v", m["persist"])
	}
	if p["state"] != "tracking" {
		t.Fatalf("persist state = %v, want raw stored state tracking (not derived expired)", p["state"])
	}
	if _, present := m["cancelled_at"]; present {
		t.Fatalf("zero cancelled_at must not inject a key: %v", m["cancelled_at"])
	}
	if _, present := m["lease_until"]; present {
		t.Fatalf("zero lease_until must not inject a key: %v", m["lease_until"])
	}
	// Reviewers round-trip as the raw array.
	if revs, ok := m["reviewers"].([]any); !ok || len(revs) != 1 || revs[0] != "@u1:test" {
		t.Fatalf("reviewers = %v, want [@u1:test]", m["reviewers"])
	}

	// Empty rows never inject keys (residual stability).
	doc2, err := r1ReconstructDocument(json.RawMessage(`{}`), r1TypedFields{ID: "t-2", Status: "planned"})
	if err != nil {
		t.Fatal(err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(doc2, &m2); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"spec", "project_id", "assigned_to", "parent_task_id", "persist", "created_at", "cancelled_at", "priority", "attempt", "review_round"} {
		if _, present := m2[k]; present {
			t.Fatalf("empty row injected key %q: %v", k, m2)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestR1BackendReadTaskFullProtocolDocument(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/tasks/t-1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{
			"id":"t-1","project_uid":"p-1","parent_task_id":"m-1","executing_team_id":"team-x",
			"task_kind":"execution","team_id":"team-x","main_task_id":"m-1","scope_type":"team","scope_id":"team-x",
			"title":"T1","description":"D1","status":"in_progress","priority":2,"assignee_type":"worker","assignee_id":"w1",
			"creator_type":"user","creator_id":"u1","submission_id":"","acceptance_ref":"","cancel_reason":"",
			"replacement_task_id":"","cancelled_at":"0001-01-01T00:00:00Z","decision_status":"open",
			"lease_holder_type":"","lease_holder_id":"","lease_until":"0001-01-01T00:00:00Z","attempt":1,"version":7,
			"created_at":"2026-12-29T10:00:00Z","updated_at":"2026-12-29T11:00:00Z",
			"review_status":"none","review_round":0,"max_review_rounds":3,"reviewers":[],
			"metadata_json":{"tasks":[{"id":"n1"}],"room_id":"!task:m"},
			"persist":{"mode":"follow_up","goal":"g","generation":"gen-1","state":"expired"},
			"persist_json":{"mode":"follow_up","goal":"g","generation":"gen-1","state":"tracking"}
		}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl, err := taskforge.NewClient(srv.URL, "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	b := newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
	data, version, err := b.ReadTask(context.Background(), "teams/team-x/shared/tasks/t-1/meta.json")
	if err != nil {
		t.Fatalf("ReadTask: %v", err)
	}
	if version != "7" {
		t.Fatalf("version = %q, want 7", version)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{
		"task_id": "t-1", "spec": "D1", "project_id": "p-1", "assigned_to": "w1",
		"parent_task_id": "m-1", "main_task_id": "m-1", "executing_team_id": "team-x",
		"creator_type": "user", "creator_id": "u1", "review_status": "none",
		"max_review_rounds": float64(3), "attempt": float64(1),
		"created_at": "2026-12-29T10:00:00Z", "updated_at": "2026-12-29T11:00:00Z",
		"decision_status": "open",
	} {
		if doc[k] != want {
			t.Fatalf("doc[%q] = %v, want %v", k, doc[k], want)
		}
	}
	p, _ := doc["persist"].(map[string]any)
	if p == nil || p["state"] != "tracking" {
		t.Fatalf("doc[persist] = %v, want the raw stored watch (state tracking), not the derived view", doc["persist"])
	}
	if _, present := doc["cancelled_at"]; present {
		t.Fatalf("zero cancelled_at leaked into document: %v", doc["cancelled_at"])
	}
	tasks, ok := doc["tasks"].([]any)
	if !ok || len(tasks) != 1 {
		t.Fatalf("residual tasks[] lost: %v", doc["tasks"])
	}
}

func TestR1BackendPersistSpecRoundTrip(t *testing.T) {
	fs := newFakeR1Service(t)
	fs.seedDocument("t-1", map[string]any{
		"task_id": "t-1", "title": "T1", "spec": "old spec", "status": "assigned",
		"task_kind": "main", "team_id": "team-x", "main_task_id": "m-1", "parent_task_id": "",
		"persist": map[string]any{"mode": "follow_up", "goal": "g1", "generation": "gen-1"},
	}, 1)
	cl, err := taskforge.NewClient(fs.URL(), "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	b := newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
	ctx := context.Background()
	key := "teams/team-x/shared/tasks/t-1/meta.json"

	raw, version, err := b.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["spec"] != "old spec" {
		t.Fatalf("spec = %v, want old spec", doc["spec"])
	}
	if p, _ := doc["persist"].(map[string]any); p == nil || p["goal"] != "g1" {
		t.Fatalf("persist = %v, want goal g1", doc["persist"])
	}

	// The controller mutate-then-commit path: spec edit + persist watch update.
	doc["spec"] = "new spec"
	doc["persist"] = map[string]any{"mode": "follow_up", "goal": "g2", "generation": "gen-2"}
	next, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	newVersion, err := b.CommitTaskMeta(ctx, key, next, version)
	if err != nil {
		t.Fatalf("CommitTaskMeta: %v", err)
	}
	if newVersion != "2" {
		t.Fatalf("new version = %q, want 2", newVersion)
	}

	raw2, version2, err := b.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask after commit: %v", err)
	}
	if version2 != "2" {
		t.Fatalf("version = %q, want 2", version2)
	}
	var doc2 map[string]any
	if err := json.Unmarshal(raw2, &doc2); err != nil {
		t.Fatal(err)
	}
	if doc2["spec"] != "new spec" {
		t.Fatalf("spec after commit = %v, want new spec (protocol spec alias must update the description column)", doc2["spec"])
	}
	if p, _ := doc2["persist"].(map[string]any); p == nil || p["goal"] != "g2" || p["generation"] != "gen-2" {
		t.Fatalf("persist after commit = %v, want goal g2/gen-2", doc2["persist"])
	}
}

func TestR1BackendPersistClearRoundTrip(t *testing.T) {
	fs := newFakeR1Service(t)
	fs.seedDocument("t-1", map[string]any{
		"task_id": "t-1", "title": "T1", "spec": "s", "status": "assigned",
		"task_kind": "main", "team_id": "team-x",
		"persist": map[string]any{"mode": "follow_up", "goal": "g1", "generation": "gen-1"},
	}, 1)
	cl, err := taskforge.NewClient(fs.URL(), "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	b := newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
	ctx := context.Background()
	key := "teams/team-x/shared/tasks/t-1/meta.json"

	raw, version, err := b.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if p, _ := doc["persist"].(map[string]any); p == nil || p["generation"] != "gen-1" {
		t.Fatalf("seed persist = %v, want generation gen-1", doc["persist"])
	}

	// The controller SetPersist mode=off path: clearPersist deletes the key
	// from the rebuilt document. The service treats an absent key as
	// "unchanged", so the r1 backend must spell the clear out as null.
	delete(doc, "persist")
	next, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	newVersion, err := b.CommitTaskMeta(ctx, key, next, version)
	if err != nil {
		t.Fatalf("CommitTaskMeta(clear): %v", err)
	}
	if newVersion == version {
		t.Fatalf("version did not advance on persist clear: %q", newVersion)
	}
	raw2, version2, err := b.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask after clear: %v", err)
	}
	if version2 != newVersion {
		t.Fatalf("version after clear = %q, want %q", version2, newVersion)
	}
	var doc2 map[string]any
	if err := json.Unmarshal(raw2, &doc2); err != nil {
		t.Fatal(err)
	}
	if p, _ := doc2["persist"].(map[string]any); p != nil {
		t.Fatalf("persist not cleared by r1 meta commit: %v", doc2["persist"])
	}

	// A later commit on the now watchless row keeps persist cleared.
	doc2["spec"] = "s2"
	next2, err := json.Marshal(doc2)
	if err != nil {
		t.Fatal(err)
	}
	newVersion2, err := b.CommitTaskMeta(ctx, key, next2, version2)
	if err != nil {
		t.Fatalf("CommitTaskMeta after clear: %v", err)
	}
	raw3, _, err := b.ReadTask(ctx, key)
	if err != nil {
		t.Fatalf("ReadTask after second commit: %v", err)
	}
	var doc3 map[string]any
	if err := json.Unmarshal(raw3, &doc3); err != nil {
		t.Fatal(err)
	}
	if p, _ := doc3["persist"].(map[string]any); p != nil {
		t.Fatalf("persist reappeared after unrelated commit: %v", doc3["persist"])
	}
	if doc3["spec"] != "s2" {
		t.Fatalf("spec after second commit = %v, want s2 (version %s)", doc3["spec"], newVersion2)
	}
}
