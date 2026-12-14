package server

import (
	"context"
	"encoding/json"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"net/http/httptest"
	"testing"
)

func TestMainTaskIndexIncludesMainAndPlannedChildren(t *testing.T) {
	store := ossfake.NewMemory()
	putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "room_id": "!main:test", "source_room_id": "!source:test", "tasks": []any{map[string]any{"task_id": "a", "status": "assigned", "assigned_to": "worker", "depends_on": []any{}}, map[string]any{"task_id": "b", "status": "planned", "depends_on": []any{"a"}}}})
	putTaskRecord(store, "teams/alpha/shared/tasks/a/meta.json", map[string]any{"task_id": "a", "main_task_id": "main", "status": "submitted"})
	h := &TaskHandler{oss: store}
	tasks, err := h.listMainTasks(context.Background(), []string{"teams/alpha/shared/tasks/"}, nil, "")
	if err != nil || len(tasks) != 3 {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
	byID := map[string]teamTask{}
	for _, task := range tasks {
		byID[task.TaskID] = task
	}
	if byID["a"].Status != "submitted" || byID["b"].Status != "planned" || byID["a"].ParentTaskID != "main" {
		t.Fatalf("wrong Task projection: %+v", tasks)
	}
	hidden, err := h.listMainTasks(context.Background(), []string{"teams/alpha/shared/tasks/"}, map[string]bool{"teams/beta/shared/tasks/": true}, "")
	if err != nil || len(hidden) != 0 {
		t.Fatal("task index leaked another team's main task")
	}
}

func TestMainTaskIndexClientLimitsAndHints(t *testing.T) {
	h, store, _, _ := taskPlanFixture(t)
	watch := map[string]any{"mode": "follow_up", "generation": "g", "state": "budget_reached", "deadline": "2030-01-01T00:00:00Z",
		"maxTokens": 500, "tokensUsed": 512, "pauseEventId": "private"}
	for _, hints := range [][]string{nil, {}, {"development"}} {
		main := map[string]any{"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": "in_progress", "persist": watch}
		if hints != nil {
			main["workbenches"] = hints
		}
		putTask(store, "teams/alpha/shared/tasks/main/meta.json", main)
		rows, err := h.listMainTasks(t.Context(), []string{"teams/alpha/shared/tasks/"}, nil, "")
		if err != nil || len(rows) != 1 || rows[0].Status != "paused" {
			t.Fatal(rows, err)
		}
		p := rows[0].Persist
		if p["deadline"] != watch["deadline"] || p["maxTokens"] != float64(500) || p["tokensUsed"] != float64(512) || p["pauseEventId"] != nil {
			t.Fatal(p)
		}
		got, _ := json.Marshal(rows[0].Views)
		want, _ := json.Marshal(hints)
		if string(got) != string(want) {
			t.Fatalf("got %s want %s", got, want)
		}
	}
}

func TestMainTaskPlanWritesAndMembershipAreProtected(t *testing.T) {
	main := []byte(`{"task_id":"main","task_kind":"main","status":"in_progress"}`)
	worker := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Team: "alpha"}
	lead := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Team: "alpha"}
	h := &ProjectHandler{}
	req := httptest.NewRequest("POST", "/api/v1/tasks/main/meta", nil)
	if h.validateMainTaskAuthority(httptest.NewRecorder(), req, "alpha", nil, main, worker) {
		t.Fatal("execution Worker created a coordinating plan")
	}
	if !h.validateMainTaskAuthority(httptest.NewRecorder(), req, "alpha", nil, main, lead) {
		t.Fatal("Leader cannot create main task")
	}
	old, _ := json.Marshal(map[string]any{"task_id": "a", "main_task_id": "first"})
	next, _ := json.Marshal(map[string]any{"task_id": "a", "main_task_id": "second"})
	if h.validateMainTaskAuthority(httptest.NewRecorder(), req, "alpha", old, next, lead) {
		t.Fatal("subtask reassigned to an unrelated main task")
	}
}

func TestMainTaskIndexUsesCurrentPlanDependenciesAfterReplacement(t *testing.T) {
	store := ossfake.NewMemory()
	putTaskRecord(store, "teams/alpha/shared/tasks/main/meta.json", map[string]any{
		"task_id": "main", "task_kind": "main", "status": "in_progress",
		"tasks": []any{map[string]any{"task_id": "ready", "depends_on": []string{"fix", "recheck"}}},
	})
	putTaskRecord(store, "teams/alpha/shared/tasks/ready/meta.json", map[string]any{
		"task_id": "ready", "main_task_id": "main", "status": "completed", "depends_on": []string{"retired-test"},
	})
	h := &TaskHandler{oss: store}
	tasks, err := h.listMainTasks(context.Background(), []string{"teams/alpha/shared/tasks/"}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.TaskID == "ready" {
			if task.Status != "completed" || len(task.DependsOn) != 2 || task.DependsOn[0] != "fix" || task.DependsOn[1] != "recheck" {
				t.Fatalf("stale execution metadata overrode the current plan: %+v", task)
			}
			return
		}
	}
	t.Fatal("planned execution missing from task index")
}

func TestMainTaskIndexUnconfirmedLeaderCorrection(t *testing.T) {
	const key = "teams/alpha/shared/tasks/main/meta.json"
	for _, tc := range []struct {
		name, state, other, status string
		committed, blocked         bool
	}{
		{"unconfirmed dispatch", "unknown", "completed", "in_progress", false, true},
		{"active sibling", "unknown", "in_progress", "in_progress", false, false},
		{"waiting for approval", "unknown", "submitted", "in_progress", false, false},
		{"dispatch running", "started", "completed", "in_progress", false, false},
		{"receipt recovered", "verified", "completed", "in_progress", false, false},
		{"write committed before lost response", "unknown", "completed", "in_progress", true, false},
		{"task closed", "unknown", "completed", "completed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := ossfake.NewMemory()
			h := &TaskHandler{oss: store, namespace: "default"}
			main := map[string]any{"task_id": "main", "task_kind": "main", "team_id": "alpha", "status": tc.status, "task_plan": map[string]any{"actor_name": "leader"}, "tasks": []any{
				map[string]any{"task_id": "edit", "status": "revision"}, map[string]any{"task_id": "other", "status": tc.other}}}
			if tc.committed {
				main["task_plan_amendments"] = map[string]any{"correction": map[string]any{"run_id": "run"}}
			}
			putTask(store, key, main)
			ledger := canonicalNativeLedgerKey([]string{"default", "worker", "leader", "task", "alpha", "main"})
			putTask(store, ledger, map[string]any{"task_key": key, "task_id": "main", "team": "alpha", "action": "amend", "correction_id": "correction", "state": tc.state})
			rows, err := h.listMainTasks(t.Context(), []string{"teams/alpha/shared/tasks/"}, nil, "")
			if err != nil || len(rows) != 3 {
				t.Fatal(rows, err)
			}
			row := rows[0]
			if tc.blocked {
				if row.Status != "blocked" || row.Issue == nil || row.Issue.Kind != verificationRequired {
					t.Fatalf("missing dispatch blocker: %+v", row)
				}
			} else if row.Status != tc.status || row.Issue != nil {
				t.Fatalf("unexpected blocker: %+v", row)
			}
			if rows[1].Status != "revision" {
				t.Fatal("changed the execution state")
			}
		})
	}
}
