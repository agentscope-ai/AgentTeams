//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func newTaskHTTP(t *testing.T) (*httptest.Server, *task.Store) {
	t.Helper()
	s, _ := newTaskStore(t)
	h := &task.Handler{Store: s}
	mux := http.NewServeMux()
	h.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, s
}

func httpJSON(t *testing.T, method, url, body string, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
	}
	return resp.StatusCode, out
}

func TestTaskHandlerLifecycle(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	tk := mustTask(t, s, "h1")

	code, body := httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/h1", "", nil)
	if code != http.StatusOK || body["status"] != "planned" || body["version"].(float64) != 1 {
		t.Fatalf("get = %d %v", code, body)
	}
	_ = tk

	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks?project_uid=01ARZ3NDEKTSV4RRFFQ69G5FAV", "", nil)
	if code != http.StatusOK {
		t.Fatalf("list = %d %v", code, body)
	}
	if tasks, _ := body["tasks"].([]any); len(tasks) != 1 {
		t.Fatalf("list tasks = %v", body["tasks"])
	}

	mustTransition(t, s, "h1", task.ActionStart, task.TransitionOpts{})
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h1/submit", `{"submission_id":"sub-h1"}`, map[string]string{"If-Match": "2"})
	if code != http.StatusOK || body["status"] != "submitted" || body["submission_id"] != "sub-h1" {
		t.Fatalf("submit = %d %v", code, body)
	}
	// the same submission id is idempotent even with a stale If-Match
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h1/submit", `{"submission_id":"sub-h1"}`, map[string]string{"If-Match": "2"})
	if code != http.StatusOK || body["version"].(float64) != 3 {
		t.Fatalf("duplicate submit = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h1/submit", `{"submission_id":"sub-other"}`, map[string]string{"If-Match": "2"})
	if code != http.StatusConflict {
		t.Fatalf("stale submit = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "conflict_version" {
		t.Fatalf("stale error = %v", body)
	}

	mustTask(t, s, "h2")
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h2/accept", "", nil)
	if code != http.StatusConflict {
		t.Fatalf("accept planned = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "invalid_transition" {
		t.Fatalf("accept error = %v", body)
	}

	mustTask(t, s, "h3")
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h3/claim", `{"holder_id":"w1"}`, nil)
	if code != http.StatusOK || body["status"] != "in_progress" {
		t.Fatalf("claim = %d %v", code, body)
	}
	claimVersion := body["version"].(float64)
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h3/claim", `{"holder_id":"w2"}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("second claim = %d %v", code, body)
	}
	if errObj, _ := body["error"].(map[string]any); errObj["code"] != "lease_held" {
		t.Fatalf("lease error = %v", body)
	}
	code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h3/claim", `{"holder_id":"w1"}`, nil)
	if code != http.StatusOK || body["version"].(float64) != claimVersion {
		t.Fatalf("idempotent claim = %d %v", code, body)
	}

	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/h1/timeline", "", nil)
	if code != http.StatusOK {
		t.Fatalf("timeline = %d %v", code, body)
	}
	if evs, _ := body["events"].([]any); len(evs) < 3 {
		t.Fatalf("timeline events = %v", body["events"])
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/h1/checkpoints", "", nil)
	if code != http.StatusOK {
		t.Fatalf("checkpoints = %d %v", code, body)
	}
	code, body = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/h1/artifacts", "", nil)
	if code != http.StatusOK {
		t.Fatalf("artifacts = %d %v", code, body)
	}

	// bf3491706 (cutover submit path): a submit without a body is legal —
	// the canonical submission identity is derived from the authoritative
	// execution identity when the caller omits submission_id.
	mustTask(t, s, "h4")
	code, _ = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/h4/submit", "", nil)
	if code != http.StatusOK {
		t.Fatalf("submit without body = %d", code)
	}
	code, _ = httpJSON(t, http.MethodGet, ts.URL+"/api/v1/tasks/nope", "", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing task = %d", code)
	}
	_ = ctx
}
