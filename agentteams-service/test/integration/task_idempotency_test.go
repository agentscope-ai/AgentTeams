//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func doIdem(t *testing.T, url, body string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

func TestTaskCreateIdempotency(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "idem", Name: "Idem", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatalf("project: %v", err)
	}
	body := "{\"project_uid\":\"" + project + "\",\"title\":\"idem-create\"}"
	hdr := map[string]string{"Idempotency-Key": "k-create-1", "Content-Type": "application/json"}
	resp, first := doIdem(t, ts.URL+"/api/v1/tasks", body, hdr)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first = %d %s", resp.StatusCode, first)
	}
	resp, second := doIdem(t, ts.URL+"/api/v1/tasks", body, hdr)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay = %d header=%q body=%s", resp.StatusCode, resp.Header.Get("Idempotent-Replayed"), second)
	}
	if first != second {
		t.Fatalf("replay body differs: %s vs %s", first, second)
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE project_uid = ?", project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("tasks after replay = %d", n)
	}
	resp, bodyDiff := doIdem(t, ts.URL+"/api/v1/tasks", "{\"project_uid\":\""+project+"\",\"title\":\"other\"}", hdr)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("different payload = %d %s", resp.StatusCode, bodyDiff)
	}
	var errObj map[string]any
	_ = json.Unmarshal([]byte(bodyDiff), &errObj)
	if e, _ := errObj["error"].(map[string]any); e["code"] != "idempotency_conflict" {
		t.Fatalf("diff payload body = %s", bodyDiff)
	}
	resp, _ = doIdem(t, ts.URL+"/api/v1/tasks", body, map[string]string{"Idempotency-Key": "k-create-2", "Content-Type": "application/json"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("new key = %d", resp.StatusCode)
	}
}

func TestTaskTransitionIdempotency(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	const project = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if _, err := s.Create(ctx, &task.Task{ID: "it1", ProjectUID: project, Title: "it1"}, task.Actor{Type: "human", ID: "h1"}); err != nil {
		t.Fatal(err)
	}
	hdr := map[string]string{"Idempotency-Key": "k-start-1", "Content-Type": "application/json"}
	resp, first := doIdem(t, ts.URL+"/api/v1/tasks/it1/start", "", hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("start = %d %s", resp.StatusCode, first)
	}
	resp, second := doIdem(t, ts.URL+"/api/v1/tasks/it1/start", "", hdr)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Idempotent-Replayed") != "true" || first != second {
		t.Fatalf("transition replay = %d %q", resp.StatusCode, resp.Header.Get("Idempotent-Replayed"))
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_events WHERE task_id = 'it1' AND kind = 'task.start'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("start events = %d", n)
	}
}
