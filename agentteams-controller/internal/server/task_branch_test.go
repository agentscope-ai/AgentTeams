package server

import (
	"context"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReportTaskBranch(t *testing.T) {
	store := ossfake.NewMemory()
	putTask(store, taskMetaKey, taskMeta(map[string]any{"assigned_to": "dev", "main_task_id": "parent", "project_id": "", "execution": map[string]any{"generation": 1, "instance_id": "instance-1", "process_id": "p", "state": "active"}}))
	parent := "teams/alpha-team/shared/tasks/parent/meta.json"
	putTask(store, parent, taskMeta(map[string]any{"task_id": "parent", "task_kind": "main", "tasks": []projectTaskMeta{{TaskID: "t1", AssignedTo: "dev"}}}))
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.recovery = NewTaskRecoveryHandler(h, ServerDeps{})
	h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance-1", "codex", nil
	}
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}
	report := func(process, body string, code int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/branch", strings.NewReader(body))
		r.SetPathValue("id", "t1")
		r.Header.Set("X-AgentTeams-Process-ID", process)
		w := httptest.NewRecorder()
		h.ReportTaskBranch(w, withCaller(r, caller))
		if w.Code != code {
			t.Fatalf("expected %d, got %d %s", code, w.Code, w.Body.String())
		}
	}
	clean := `{"repo":"org/repo","directory":"repo","branch":"dev/t1","base":"main","baseSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","head":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","files":[]}`
	report("stale", clean, 409)
	report("p", strings.Replace(clean, "{", `{"worker":"other",`, 1), 400)
	report("p", clean, 200)
	report("p", strings.Replace(clean, "dev/t1", "dev/other", 1), 409)
	report("p", strings.Replace(clean, "org/repo", "org/another", 1), 200)
	changed := strings.Replace(clean, "[]", `[{"path":"file.go","additions":1,"deletions":0}]`, 1)
	report("p", strings.Replace(changed, "file.go", "../outside", 1), 400)
	report("p", changed, 200)
	saved, err := store.GetObject(context.Background(), "teams/alpha-team/shared/development/parent.json")
	if err != nil || !strings.Contains(string(saved), "file.go") || !strings.Contains(string(saved), "org/another") || strings.Count(string(saved), `"executionId":"t1"`) != 2 {
		t.Fatalf("%s %v", saved, err)
	}
	putTask(store, parent, taskMeta(map[string]any{"task_id": "parent", "task_kind": "main", "tasks": []projectTaskMeta{{TaskID: "t1", AssignedTo: "another"}}}))
	report("p", clean, 409)
}
