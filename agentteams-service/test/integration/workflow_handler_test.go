//go:build integration

package integration

import (
	"net/http"
	"testing"
)

func TestWorkflowHTTPRoutes(t *testing.T) {
	ts, _ := newTaskHTTP(t)
	uid := "01ARZ3NDEKTSV4RRFFQ69G5FAV"

	code, body := httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/sync?tasks=1", legacyProjectJSON, map[string]string{"X-Atf-Actor-Type": "system", "X-Atf-Actor": "importer"})
	if code != http.StatusOK {
		t.Fatalf("sync = %d %v", code, body)
	}
	if body["instance_created"] != true || body["nodes"].(float64) != 3 || body["edges"].(float64) != 2 {
		t.Fatalf("sync report = %v", body)
	}
	imp, _ := body["task_import"].(map[string]any)
	if imp == nil || imp["inserted"].(float64) != 3 {
		t.Fatalf("task import = %v", body["task_import"])
	}

	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/"+uid, "", nil)
	if code != http.StatusOK || body["status"] != "active" {
		t.Fatalf("get = %d %v", code, body)
	}
	// 4 nodes: the three legacy tasks plus the team-team-a subworkflow
	// aggregation node (F2 import backfill).
	if nodes, _ := body["nodes"].([]any); len(nodes) != 4 {
		t.Fatalf("nodes = %v", body["nodes"])
	}
	if edges, _ := body["edges"].([]any); len(edges) != 2 {
		t.Fatalf("edges = %v", body["edges"])
	}

	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/sync?tasks=1", legacyProjectJSON, nil)
	if code != http.StatusOK || body["instance_created"] != false {
		t.Fatalf("resync = %d %v", code, body)
	}
	imp, _ = body["task_import"].(map[string]any)
	if imp == nil || imp["inserted"].(float64) != 0 || imp["existing"].(float64) != 3 {
		t.Fatalf("resync import = %v", body["task_import"])
	}

	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/workflows/01ARZ3NDEKTSV4RRFFQ69G5FZZ", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing workflow = %d", code)
	}
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/workflows/"+uid+"/sync", "{not json", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad body = %d", code)
	}
}
