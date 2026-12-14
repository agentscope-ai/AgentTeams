package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func reconcileHandler(t *testing.T, hook TaskReconcileFunc) (*ProjectHandler, *ossfake.Memory, string) {
	t.Helper()
	store := ossfake.NewMemory()
	key := metaCommitKey("alpha-team", "pm1")
	meta := `{"project_id":"pm1","title":"PM1","status":"active","plan_type":"dag","team_id":"alpha-team","tasks":[{"task_id":"main","title":"main"},{"task_id":"sub","parent_task_id":"main","title":"sub"}]}`
	if err := store.PutObject(context.Background(), key, []byte(meta)); err != nil {
		t.Fatal(err)
	}
	h := newProjectTestHandler(t, store, team("alpha-team"))
	h.SetTaskReconcile(hook)
	return h, store, key
}

func reconcileRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/pm1/meta:reconcile", nil)
	req.SetPathValue("id", "pm1")
	return withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"})
}

func TestReconcileProjectMetaReports(t *testing.T) {
	var got TaskSyncSnapshot
	h, _, _ := reconcileHandler(t, func(_ context.Context, snap TaskSyncSnapshot) (TaskReconcileReport, error) {
		got = snap
		return TaskReconcileReport{
			ProjectUID: snap.ProjectUID, InSync: false, Expected: 2, Mirrored: 1,
			MissingTasks:     []string{"sub"},
			ParentMismatches: []TaskReconcileMismatch{{TaskID: "main", MetaParent: "", ServiceParent: "x"}},
		}, nil
	})
	rec := httptest.NewRecorder()
	h.ReconcileProjectMeta(rec, reconcileRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got.ProjectUID != "pm1" || len(got.Tasks) != 2 || got.Tasks[1].ParentTaskID != "main" {
		t.Fatalf("snapshot = %#v", got)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["in_sync"] != false || body["expected"] != float64(2) || body["mirrored"] != float64(1) {
		t.Fatalf("body = %v", body)
	}
	if _, ok := body["missing_tasks"]; !ok {
		t.Fatalf("missing_tasks absent: %v", body)
	}
	if _, ok := body["parent_mismatches"]; !ok {
		t.Fatalf("parent_mismatches absent: %v", body)
	}
}

func TestReconcileProjectMetaUnavailable(t *testing.T) {
	h, _, _ := reconcileHandler(t, nil)
	rec := httptest.NewRecorder()
	h.ReconcileProjectMeta(rec, reconcileRequest())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestReconcileProjectMetaHookError(t *testing.T) {
	h, _, _ := reconcileHandler(t, func(context.Context, TaskSyncSnapshot) (TaskReconcileReport, error) {
		return TaskReconcileReport{}, errors.New("service down")
	})
	rec := httptest.NewRecorder()
	h.ReconcileProjectMeta(rec, reconcileRequest())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
