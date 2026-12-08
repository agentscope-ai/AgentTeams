// r1TaskStateBackend unit tests (S4, design 33 §2.2).
//
// Pins the contract the D4 endpoint must satisfy for the protocol handlers
// to work: document reconstruction (metadata_json residual + typed row
// overlay), version token = tasks.version as a base-10 string, If-Match
// passthrough, 409 = ErrTaskVersionConflict, 404 = os.ErrNotExist, and the
// create path's typed-field extraction + whole-document metadata_json.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

func TestTaskIDFromKey(t *testing.T) {
	cases := []struct {
		key string
		id  string
		ok  bool
	}{
		{"teams/a/shared/tasks/t-1/meta.json", "t-1", true},
		{"teams/team-x/shared/tasks/abc-123/meta.json", "abc-123", true},
		{"teams/a/shared/plans/p-1/meta.json", "", false}, // plan doc key = not a task meta key
		{"teams/a/shared/tasks/t-1/blob.json", "", false}, // not meta.json
		{"shared/tasks/meta.json", "", false},             // empty task id dir
	}
	for _, c := range cases {
		id, err := taskIDFromKey(c.key)
		if c.ok {
			if err != nil || id != c.id {
				t.Fatalf("taskIDFromKey(%q) = %q, %v; want %q", c.key, id, err, c.id)
			}
			continue
		}
		if err == nil {
			t.Fatalf("taskIDFromKey(%q) = %q, want error", c.key, id)
		}
	}
}

func TestR1ReconstructDocument(t *testing.T) {
	// Residual fields survive; typed overlay applies under protocol names.
	residual := json.RawMessage(`{"tasks":[{"id":"node-1"}],"execution":{"process_id":"p-1"},"status":"in_progress"}`)
	f := r1TypedFields{ID: "t-1", Status: "in_progress", Title: "T"}
	doc, err := r1ReconstructDocument(residual, f)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatal(err)
	}
	if m["status"] != "in_progress" || m["title"] != "T" || m["task_id"] != "t-1" {
		t.Fatalf("overlay = %v", m)
	}
	exec, ok := m["execution"].(map[string]any)
	if !ok || exec["process_id"] != "p-1" {
		t.Fatalf("residual execution lost: %v", m)
	}
	if _, present := m["spec"]; present {
		t.Fatalf("empty row description must not inject spec key: %v", m)
	}

	// Row status wins over a stale residual status (row = write authority).
	residual2 := json.RawMessage(`{"status":"stale","task_origin":{"event_id":"e-1"}}`)
	f2 := r1TypedFields{ID: "t-1", Status: "submitted"}
	doc2, err := r1ReconstructDocument(residual2, f2)
	if err != nil {
		t.Fatal(err)
	}
	var m2 map[string]any
	_ = json.Unmarshal(doc2, &m2)
	if m2["status"] != "submitted" {
		t.Fatalf("row status must win: %v", m2)
	}
	if m2["task_origin"] == nil {
		t.Fatalf("residual task_origin lost: %v", m2)
	}
}

type r1ServiceRecorder struct {
	ifMatch  string
	lastBody []byte
}

// newR1TestBackend stands up a fake task service and returns a backend
// pointed at it (the client signs v1 claims; the fake ignores auth).
func newR1TestBackend(t *testing.T) (*r1TaskStateBackend, *r1ServiceRecorder) {
	t.Helper()
	rec := &r1ServiceRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/tasks/t-1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"t-1","status":"in_progress","title":"T1","description":"D1","task_kind":"main","team_id":"team-x","main_task_id":"m-1","submission_id":"s-1","version":7,"metadata_json":{"tasks":[{"id":"n1"}],"handoff_id":"h-1"}}`)
	})
	mux.HandleFunc("GET /internal/v1/tasks/missing", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"task not found"}`, http.StatusNotFound)
	})
	mux.HandleFunc("PUT /internal/v1/tasks/t-1/meta", func(w http.ResponseWriter, r *http.Request) {
		rec.ifMatch = r.Header.Get("If-Match")
		if rec.ifMatch != "7" {
			http.Error(w, `{"code":"conflict_version"}`, http.StatusConflict)
			return
		}
		http.Error(w, `{"id":"t-1","version":8}`, http.StatusOK)
	})
	mux.HandleFunc("POST /internal/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec.lastBody, _ = json.Marshal(body)
		if body["id"] == "t-1" {
			http.Error(w, `{"code":"task_exists"}`, http.StatusConflict)
			return
		}
		http.Error(w, `{"id":"created","version":1}`, http.StatusCreated)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl, err := taskforge.NewClient(srv.URL, "test-secret")
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	return newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore()), rec
}

func TestR1BackendReadTask(t *testing.T) {
	b, _ := newR1TestBackend(t)
	ctx := context.Background()
	data, version, err := b.ReadTask(ctx, "teams/a/shared/tasks/t-1/meta.json")
	if err != nil {
		t.Fatalf("ReadTask: %v", err)
	}
	if version != "7" {
		t.Fatalf("version = %q, want \"7\" (tasks.version as base-10 string)", version)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"task_id": "t-1", "status": "in_progress", "title": "T1", "spec": "D1", "task_kind": "main", "team_id": "team-x", "main_task_id": "m-1", "submission_id": "s-1", "handoff_id": "h-1"} {
		if doc[k] != want {
			t.Fatalf("doc[%q] = %v, want %v", k, doc[k], want)
		}
	}
	tasks, ok := doc["tasks"].([]any)
	if !ok || len(tasks) != 1 {
		t.Fatalf("residual tasks[] lost: %v", doc["tasks"])
	}
}

func TestR1BackendReadTaskNotFound(t *testing.T) {
	b, _ := newR1TestBackend(t)
	_, _, err := b.ReadTask(context.Background(), "teams/a/shared/tasks/missing/meta.json")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want os.ErrNotExist (404 mapping), got %v", err)
	}
}

func TestR1BackendExistsTaskTeamAttribution(t *testing.T) {
	b, _ := newR1TestBackend(t)
	ctx := context.Background()
	// Row t-1 belongs to team-x. The matching team prefix resolves; a
	// foreign team prefix must NOT resolve (file-backend semantics: a
	// record "exists at key" only where its team wrote it), otherwise the
	// key-resolution walk hits every candidate prefix and always ends
	// ambiguous_task.
	exists, err := b.ExistsTask(ctx, "teams/team-x/shared/tasks/t-1/meta.json")
	if err != nil || !exists {
		t.Fatalf("ExistsTask(team-x key) = %v, %v; want true, nil", exists, err)
	}
	exists, err = b.ExistsTask(ctx, "teams/other/shared/tasks/t-1/meta.json")
	if err != nil || exists {
		t.Fatalf("ExistsTask(other-team key) = %v, %v; want false, nil (team attribution enforced)", exists, err)
	}
	exists, err = b.ExistsTask(ctx, "teams/team-x/shared/tasks/missing/meta.json")
	if err != nil || exists {
		t.Fatalf("ExistsTask(missing row) = %v, %v; want false, nil", exists, err)
	}
	// Global-scope key: hits only a team-less row. Row t-1 belongs to
	// team-x, so the global probe must miss.
	exists, err = b.ExistsTask(ctx, "shared/tasks/t-1/meta.json")
	if err != nil || exists {
		t.Fatalf("ExistsTask(global key, team-scoped row) = %v, %v; want false, nil", exists, err)
	}
}

func TestR1BackendCommitTaskMeta(t *testing.T) {
	b, rec := newR1TestBackend(t)
	ctx := context.Background()
	if _, err := b.CommitTaskMeta(ctx, "teams/a/shared/tasks/t-1/meta.json", []byte(`{"status":"submitted"}`), "7"); err != nil {
		t.Fatalf("commit (matching version): %v", err)
	}
	if rec.ifMatch != "7" {
		t.Fatalf("If-Match header = %q, want \"7\" (version-token passthrough)", rec.ifMatch)
	}
	_, conflict := b.CommitTaskMeta(ctx, "teams/a/shared/tasks/t-1/meta.json", []byte(`{"status":"submitted"}`), "6")
	if !errors.Is(conflict, ErrTaskVersionConflict) {
		t.Fatalf("stale version: want ErrTaskVersionConflict (409), got %v", conflict)
	}
}

func TestR1BackendCreateTaskMeta(t *testing.T) {
	b, rec := newR1TestBackend(t)
	ctx := context.Background()
	doc := []byte(`{"task_id":"t-9","title":"New","spec":"SpecText","status":"planned","task_kind":"main","team_id":"team-y","tasks":[{"id":"n9"}]}`)
	if _, err := b.CreateTaskMeta(ctx, "teams/a/shared/tasks/t-9/meta.json", doc); err != nil {
		t.Fatalf("create (new id): %v", err)
	}
	var req map[string]any
	if err := json.Unmarshal(rec.lastBody, &req); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"id": "t-9", "title": "New", "description": "SpecText", "status": "planned", "task_kind": "main", "team_id": "team-y"} {
		if req[k] != want {
			t.Fatalf("req[%q] = %v, want %v", k, req[k], want)
		}
	}
	mj, ok := req["metadata_json"].(map[string]any)
	if !ok || mj["task_id"] != "t-9" || mj["spec"] != "SpecText" {
		t.Fatalf("metadata_json must carry the WHOLE original document: %v", req["metadata_json"])
	}
	// create-if-absent: an existing row answers 409 = ErrTaskVersionConflict.
	_, conflict := b.CreateTaskMeta(ctx, "teams/a/shared/tasks/t-1/meta.json", []byte(`{"task_id":"t-1"}`))
	if !errors.Is(conflict, ErrTaskVersionConflict) {
		t.Fatalf("existing row: want ErrTaskVersionConflict, got %v", conflict)
	}
}

func TestR1BackendBlobFaceDelegatesToOSS(t *testing.T) {
	b, _ := newR1TestBackend(t)
	ctx := context.Background()
	// The memory store does not implement conditionalWriter, so the blob
	// face must report oss.ErrConditionalUnsupported exactly like the file
	// backend (never an unconditional write).
	_, _, err := b.StoreCandidateBlob(ctx, "teams/a/artifacts/abc", []byte("x"))
	if !errors.Is(err, oss.ErrConditionalUnsupported) {
		t.Fatalf("want oss.ErrConditionalUnsupported, got %v", err)
	}
}

// DEF-COORD-503 face 2: the row's project/assignee columns surface under
// their protocol names (project_id/assigned_to) so a service-authoritative
// task document carries the coordination identity; empty columns never
// inject keys (round-trip byte stability).
func TestR1ReconstructDocumentCarriesCoordinationIdentity(t *testing.T) {
	residual := json.RawMessage(`{"notifyTxn":"delegate-t-1-abc123def456","room_id":"!task:m"}`)
	f := r1TypedFields{ID: "t-1", Status: "assigned", ProjectUID: "p-9", AssigneeID: "@worker:test"}
	doc, err := r1ReconstructDocument(residual, f)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(doc, &m); err != nil {
		t.Fatal(err)
	}
	if m["project_id"] != "p-9" || m["assigned_to"] != "@worker:test" {
		t.Fatalf("row columns not surfaced under protocol names: %v", m)
	}
	if m["notifyTxn"] != "delegate-t-1-abc123def456" || m["room_id"] != "!task:m" {
		t.Fatalf("residual identity lost: %v", m)
	}

	// Empty columns must not inject keys into the document.
	doc2, err := r1ReconstructDocument(json.RawMessage(`{}`), r1TypedFields{ID: "t-1", Status: "assigned"})
	if err != nil {
		t.Fatal(err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(doc2, &m2); err != nil {
		t.Fatal(err)
	}
	if _, present := m2["project_id"]; present {
		t.Fatalf("empty project_uid injected a key: %v", m2)
	}
	if _, present := m2["assigned_to"]; present {
		t.Fatalf("empty assignee_id injected a key: %v", m2)
	}
}
