package server

// the recovery cutover recovery cutover tests: with AGENTTEAMS_TASKFORGE_RECOVERY_CUTOVER on
// (and a state backend wired), the discovery face reads task documents from
// the backend seam instead of the object-store scan, and the execution write
// face commits through the backend's CAS instead of a strict OSS If-Match.
// The off path is covered by the pre-existing task_recovery_test.go suite.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// newR1CutoverBackend wires the r1 backend over the fake service so the
// cutover tests do not depend on a ProjectHandler.
func newR1CutoverBackend(t *testing.T, svc *fakeR1Service) TaskStateBackend {
	t.Helper()
	cl, err := taskforge.NewClient(svc.URL(), "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	return newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
}

func TestFileBackendListTaskDocs(t *testing.T) {
	store := ossfake.NewMemory()
	sc := &mcLikeOSS{Memory: store}
	putTask(store, "teams/alpha-team/shared/tasks/t1/meta.json", taskMeta(map[string]any{"task_id": "t1", "assigned_to": "alpha-dev", "status": "in_progress"}))
	putTask(store, "teams/alpha-team/shared/tasks/t2/meta.json", taskMeta(map[string]any{"task_id": "t2", "assigned_to": "alpha-dev", "status": "assigned"}))
	putTask(store, "shared/tasks/g1/meta.json", taskMeta(map[string]any{"task_id": "g1", "assigned_to": "alpha-dev", "status": "in_progress"}))
	if err := store.PutObject(t.Context(), "teams/alpha-team/shared/tasks/t1/spec.md", []byte("spec bytes")); err != nil {
		t.Fatal(err)
	}
	b := newFileTaskStateBackend(sc)

	refs, err := b.ListTaskDocs(t.Context(), "alpha-team")
	if err != nil || len(refs) != 2 {
		t.Fatalf("team scope: %d refs, err=%v", len(refs), err)
	}
	for _, ref := range refs {
		stored, err := store.GetObject(t.Context(), ref.Key)
		if err != nil || !bytes.Equal(stored, ref.Data) {
			t.Fatalf("ref %s: document bytes do not match storage, err=%v", ref.Key, err)
		}
		if ref.Version != contentETag(ref.Data) {
			t.Fatalf("ref %s: version %q is not the content ETag", ref.Key, ref.Version)
		}
	}

	refs, err = b.ListTaskDocs(t.Context(), "")
	if err != nil || len(refs) != 1 || refs[0].Key != "shared/tasks/g1/meta.json" {
		t.Fatalf("global scope: %+v, err=%v", refs, err)
	}
}

func TestR1BackendListTaskDocs(t *testing.T) {
	svc := newFakeR1Service(t)
	svc.seedDocument("t1", map[string]any{"status": "in_progress", "team_id": "alpha-team", "assignee_id": "alpha-dev", "task_kind": "execution"}, 2)
	svc.seedDocument("t2", map[string]any{"status": "assigned", "team_id": "alpha-team"}, 1)
	svc.seedDocument("b1", map[string]any{"status": "in_progress", "team_id": "beta-team"}, 5)
	svc.seedDocument("g1", map[string]any{"status": "in_progress"}, 7)
	b := newR1CutoverBackend(t, svc)

	refs, err := b.ListTaskDocs(t.Context(), "alpha-team")
	if err != nil || len(refs) != 2 {
		t.Fatalf("alpha scope: %d refs, err=%v", len(refs), err)
	}
	if refs[0].Key != "teams/alpha-team/shared/tasks/t1/meta.json" || refs[0].Version != "2" {
		t.Fatalf("first ref = %s version %q", refs[0].Key, refs[0].Version)
	}
	if refs[1].Key != "teams/alpha-team/shared/tasks/t2/meta.json" || refs[1].Version != "1" {
		t.Fatalf("second ref = %s version %q", refs[1].Key, refs[1].Version)
	}
	var doc map[string]any
	if err := json.Unmarshal(refs[0].Data, &doc); err != nil || doc["assigned_to"] != "alpha-dev" || doc["task_id"] != "t1" {
		t.Fatalf("reconstructed document = %s (%v)", refs[0].Data, err)
	}

	// The global scope enumerates only team-less rows: the team rows are
	// already covered by their own teams/{team}/... prefix listing.
	refs, err = b.ListTaskDocs(t.Context(), "")
	if err != nil || len(refs) != 1 || refs[0].Key != "shared/tasks/g1/meta.json" || refs[0].Version != "7" {
		t.Fatalf("global scope: %+v, err=%v", refs, err)
	}

	refs, err = b.ListTaskDocs(t.Context(), "beta-team")
	if err != nil || len(refs) != 1 || refs[0].Version != "5" {
		t.Fatalf("beta scope: %+v, err=%v", refs, err)
	}
}

func TestDiscoverRecoverableCutoverServesServiceRows(t *testing.T) {
	store := ossfake.NewMemory() // empty object store: any item must come from the service
	svc := newFakeR1Service(t)
	svc.seedDocument("t1", map[string]any{"status": "in_progress", "team_id": "alpha-team", "assignee_id": "alpha-dev", "task_kind": "execution"}, 2)
	svc.seedDocument("other", map[string]any{"status": "in_progress", "team_id": "alpha-team", "assignee_id": "someone-else"}, 3)
	svc.seedDocument("foreign", map[string]any{"status": "in_progress", "team_id": "other-team", "assignee_id": "alpha-dev"}, 4)
	b := newR1CutoverBackend(t, svc)
	project := newProjectTestHandler(t, store, teamWithRoster("alpha-team"))
	h := NewTaskRecoveryHandler(project, ServerDeps{TaskStateBackend: b, TaskForgeRecoveryCutover: true})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance", "hermes", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	w := httptest.NewRecorder()
	h.ListRecoverableTasks(w, withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/recoverable", nil), caller))
	var result struct {
		Tasks []struct {
			ETag string `json:"etag"`
		} `json:"tasks"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if len(result.Tasks) != 1 || result.Tasks[0].ETag != "2" {
		t.Fatalf("service-sourced discovery = %s (want exactly the own in_progress row, etag = version token 2)", w.Body)
	}
}

func TestDiscoverRecoverableCutoverFallsBackToOSSWhenServiceFails(t *testing.T) {
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "alpha-dev", "status": "in_progress"}))
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(dead.Close)
	cl, err := taskforge.NewClient(dead.URL, "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	b := newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, newTaskStateMemoryStore())
	project := newProjectTestHandler(t, store, teamWithRoster("alpha-team"))
	h := NewTaskRecoveryHandler(project, ServerDeps{TaskStateBackend: b, TaskForgeRecoveryCutover: true})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance", "hermes", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	w := httptest.NewRecorder()
	h.ListRecoverableTasks(w, withCaller(httptest.NewRequest(http.MethodGet, "/api/v1/tasks/recoverable", nil), caller))
	var result struct {
		Tasks []struct {
			ETag string `json:"etag"`
		} `json:"tasks"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	// A failed backend listing must never blind discovery: the classic
	// object scan serves the item, with the object's content ETag.
	if len(result.Tasks) != 1 || result.Tasks[0].ETag != taskMetaETag(t, store, taskMetaKey) {
		t.Fatalf("fallback discovery = %s (want the OSS-scan item with the content ETag)", w.Body)
	}
}

func TestUpdateExecutionCutoverCommitsThroughServiceCAS(t *testing.T) {
	store := ossfake.NewMemory() // no object at all: the task lives only in the service
	svc := newFakeR1Service(t)
	svc.seedDocument("t1", map[string]any{"status": "in_progress", "team_id": "alpha-team", "assignee_id": "alpha-dev"}, 2)
	b := newR1CutoverBackend(t, svc)
	project := newProjectTestHandler(t, store, teamWithRoster("alpha-team"))
	project.taskState = b // the key-resolution seam probe sees the service row
	h := NewTaskRecoveryHandler(project, ServerDeps{TaskStateBackend: b, TaskForgeRecoveryCutover: true})
	h.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "current-start", "qwenpaw", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "alpha-dev", Team: "alpha-team"}
	post := func(ifMatch string) *httptest.ResponseRecorder {
		t.Helper()
		r := withCaller(httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/execution?team=alpha-team",
			strings.NewReader(`{"action":"claim","instance_id":"current-start","process_id":"own-process"}`)), caller)
		r.SetPathValue("id", "t1")
		r.Header.Set("If-Match", ifMatch)
		w := httptest.NewRecorder()
		h.UpdateExecution(w, r)
		return w
	}

	// A stale version token conflicts before anything is written.
	if w := post("1"); w.Code != http.StatusConflict {
		t.Fatalf("stale version token: %d %s, want 409", w.Code, w.Body)
	}
	if svc.versionOf("t1") != 2 {
		t.Fatalf("the failed attempt must not touch the row: version %d", svc.versionOf("t1"))
	}

	// The current version token commits through the service CAS.
	w := post("2")
	var result struct {
		Execution taskExecution `json:"execution"`
		ETag      string        `json:"etag"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("claim: %d %s", w.Code, w.Body)
	}
	if result.Execution.State != "active" || result.Execution.Generation != 1 {
		t.Fatalf("claim execution = %+v", result.Execution)
	}
	// The ETag contract is stable across domains: the response carries the
	// post-commit version token (tasks.version after the service commit).
	if w.Header().Get("ETag") != "3" || result.ETag != "3" {
		t.Fatalf("ETag contract: header %q body %q, want post-commit token 3", w.Header().Get("ETag"), result.ETag)
	}
	if svc.versionOf("t1") != 3 {
		t.Fatalf("service row version = %d, want 3", svc.versionOf("t1"))
	}
}
