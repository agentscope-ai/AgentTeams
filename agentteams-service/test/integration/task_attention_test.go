//go:build integration

package integration

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func newTaskHTTPEnforce(t *testing.T) (*httptest.Server, *task.Store) {
	t.Helper()
	s, _ := newTaskStore(t)
	h := &task.Handler{Store: s, ProtocolEnforce: true}
	mux := http.NewServeMux()
	h.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, s
}

func TestAttentionStallChainAndFrozen(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTPEnforce(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "att-" + project, Name: "ATT", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	id := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: "attention"}, task.Actor{Type: "human", ID: "leader"}); err != nil {
		t.Fatal(err)
	}
	worker := map[string]string{"X-Atf-Actor-Type": "worker", "X-Atf-Actor": "w1", "Content-Type": "application/json"}
	human := map[string]string{"X-Atf-Actor-Type": "human", "X-Atf-Actor": "h1", "Content-Type": "application/json"}
	url := ts.URL + "/api/v1/tasks/" + id + "/attention"
	req := `{"kind":"decision","question":"pick one","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}],"suggested":"a","timeout_at":"2026-11-15T00:00:00Z"}`
	code, body := httpJSON(t, http.MethodPost, url, req, worker)
	if code != http.StatusOK {
		t.Fatalf("request = %d %v", code, body)
	}
	attn := body["attention"].(map[string]any)
	if attn["stall_count"].(float64) != 0 || body["task"].(map[string]any)["decision_status"] != "open" {
		t.Fatalf("initial attention = %v", body)
	}
	for i := 1; i <= 3; i++ {
		code, body = httpJSON(t, http.MethodPost, url, req, worker)
		if code != http.StatusOK {
			t.Fatalf("reuse %d = %d %v", i, code, body)
		}
		if got := body["attention"].(map[string]any)["stall_count"].(float64); got != float64(i) {
			t.Fatalf("stall %d = %v", i, got)
		}
		want := "open"
		if i >= 3 {
			want = "frozen"
		} else if i == 2 {
			want = "blocked"
		}
		if got := body["task"].(map[string]any)["decision_status"]; got != want {
			t.Fatalf("stall %d decision_status = %v, want %s", i, got, want)
		}
	}
	// frozen refuses every runtime transition and every non-approval close
	if code, body = httpJSON(t, http.MethodPost, ts.URL+"/api/v1/tasks/"+id+"/start", "", worker); code != http.StatusConflict {
		t.Fatalf("transition on frozen = %d %v", code, body)
	}
	if code, body = httpJSON(t, http.MethodPost, url, `{"kind":"decision","resolved":true}`, human); code != http.StatusConflict {
		t.Fatalf("non-approval close on frozen = %d %v", code, body)
	}
	if e, _ := body["error"].(map[string]any); e["code"] != "frozen_unfreeze_requires_approval" {
		t.Fatalf("frozen code = %v", body)
	}
	// approval close needs an existing approval-kind record and a trusted human actor
	if code, body = httpJSON(t, http.MethodPost, url, `{"kind":"approval","question":"approve?"}`, worker); code != http.StatusOK {
		t.Fatalf("request approval = %d %v", code, body)
	}
	approval := `{"kind":"approval","question":"approve?","resolved":true,"resolved_by":"boss","resolved_via":"tool"}`
	if code, body = httpJSON(t, http.MethodPost, url, approval, worker); code != http.StatusForbidden {
		t.Fatalf("worker approval close = %d %v", code, body)
	}
	if code, body = httpJSON(t, http.MethodPost, url, approval, human); code != http.StatusOK {
		t.Fatalf("human approval close = %d %v", code, body)
	}
	if got := body["task"].(map[string]any)["decision_status"]; got != "open" {
		t.Fatalf("unfrozen status = %v", got)
	}
	if got := body["attention"].(map[string]any)["stall_count"].(float64); got != 0 {
		t.Fatalf("resolved stall = %v", got)
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT from_status, to_status, COALESCE(refused_status,'') FROM decision_status_history WHERE task_id = ? ORDER BY created_at", id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var seen []string
	for rows.Next() {
		var from, to, refused sql.NullString
		if err := rows.Scan(&from, &to, &refused); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, from.String+">"+to.String+"/"+refused.String)
	}
	want := []string{"open>blocked/", "blocked>frozen/", "frozen>frozen/open", "frozen>open/"}
	if len(seen) != len(want) {
		t.Fatalf("history = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("history[%d] = %q, want %q", i, seen[i], want[i])
		}
	}
	// Stall escalation emits the attention_overdue notification path once
	// for blocked and once for frozen.
	var overdue int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_outbox WHERE task_id = ? AND event_kind = 'task.attention_overdue'", id).Scan(&overdue); err != nil {
		t.Fatal(err)
	}
	if overdue != 2 {
		t.Fatalf("attention_overdue outbox rows = %d, want 2", overdue)
	}
	if code, body = httpJSON(t, http.MethodPost, url, `{"kind":"decision","options":[`+options11()+`]}`, worker); code != http.StatusBadRequest {
		t.Fatalf("11 options = %d %v", code, body)
	}
	if code, body = httpJSON(t, http.MethodPost, url, `{"kind":"nonsense"}`, worker); code != http.StatusBadRequest {
		t.Fatalf("bad kind = %d %v", code, body)
	}
}

func options11() string {
	return `{"id":"o1","label":"O"},{"id":"o2","label":"O"},{"id":"o3","label":"O"},{"id":"o4","label":"O"},{"id":"o5","label":"O"},{"id":"o6","label":"O"},{"id":"o7","label":"O"},{"id":"o8","label":"O"},{"id":"o9","label":"O"},{"id":"o10","label":"O"},{"id":"o11","label":"O"}`
}

func TestAttentionSwitchOffNoStall(t *testing.T) {
	ctx := context.Background()
	ts, s := newTaskHTTP(t)
	project := task.NewID()
	if _, err := s.CreateProject(ctx, &task.Project{UID: project, Key: "attoff-" + project, Name: "ATTOFF", OwnerScope: "team", OwnerTeamID: "01ARZ3NDEKTSV4RRFFQ69G5FAA"}, task.Actor{Type: "system", ID: "admin"}); err != nil {
		t.Fatal(err)
	}
	id := task.NewID()
	if _, err := s.Create(ctx, &task.Task{ID: id, ProjectUID: project, Title: "off"}, task.Actor{Type: "human", ID: "leader"}); err != nil {
		t.Fatal(err)
	}
	url := ts.URL + "/api/v1/tasks/" + id + "/attention"
	for i := 0; i < 3; i++ {
		code, body := httpJSON(t, http.MethodPost, url, `{"kind":"decision","question":"q"}`, nil)
		if code != http.StatusOK {
			t.Fatalf("request %d = %d %v", i, code, body)
		}
		if got := body["attention"].(map[string]any)["stall_count"].(float64); got != 0 {
			t.Fatalf("switch-off stall = %v", got)
		}
		if got := body["task"].(map[string]any)["decision_status"]; got != "open" {
			t.Fatalf("switch-off decision_status = %v", got)
		}
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM decision_status_history WHERE task_id = ?", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("switch-off history = %d", n)
	}
}
