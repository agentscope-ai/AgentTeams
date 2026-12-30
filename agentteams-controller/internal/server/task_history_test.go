package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestHistoricalTaskImport(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	h := newTaskTestHandler(t, store, team("alpha"), team("other"))
	const source = "teams/alpha/shared/projects/p/meta.json"
	const prefix = "teams/alpha/shared/tasks/"
	const original = `{"team_id":"alpha","project_id":"p","title":"demo","status":"active",
 "room_id":"!room:test","reply_route":{"token":"secret"},"task_plan":{"id":"old"},
 "persist":{"mode":"follow_up"},"loop":{"enabled":true},"tasks":[{"task_id":"existing",
 "title":"original","spec":"secret","assigned_to":"dev","status":"assigned"}]}`
	if err := store.PutObject(ctx, source, []byte(original)); err != nil {
		t.Fatal(err)
	}
	putTaskRecord(store, prefix+"existing/meta.json", map[string]any{"task_id": "existing", "main_task_id": "unrelated", "title": "unrelated"})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.importTaskHistoryPass(ctx, store); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	h.importTaskHistory(ctx)
	h.recoverTaskNotifications(ctx)
	if got, _ := store.GetObject(ctx, source); string(got) != original {
		t.Fatal("source changed")
	}
	snapshot, err := store.GetObject(ctx, prefix+"legacy-p/meta.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"secret", "room_id", "reply_route", "task_plan", "persist", "loop", "task_notifications", "unrelated"} {
		if strings.Contains(string(snapshot), s) {
			t.Fatalf("unexpected %s in %s", s, snapshot)
		}
	}
	var record map[string]any
	if json.Unmarshal(snapshot, &record) != nil || record["status"] != "blocked" || record["legacy_status"] != "active" || record["task_archived"] != true || record["task_kind"] != "history" {
		t.Fatal(string(snapshot))
	}
	if h.validateMainTaskAuthority(httptest.NewRecorder(), nil, "", snapshot, snapshot, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}) || h.validateMainTaskAuthority(httptest.NewRecorder(), nil, "", nil, snapshot, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}) {
		t.Fatal("allowed history write")
	}
	rows, err := h.listMainTasks(ctx, []string{prefix}, nil, "")
	if err != nil || len(rows) != 1 || rows[0].TaskID != "legacy-p" || !rows[0].Archived || rows[0].RoomID != "" ||
		rows[0].LegacyStatus != "active" || rows[0].LegacyProjectID != "p" {
		t.Fatal(rows, err)
	}
	for _, tc := range []struct {
		team string
		code int
	}{{"alpha", 200}, {"other", 404}} {
		req := httptest.NewRequest("GET", "/api/v1/tasks/legacy-p?team=alpha", nil)
		req.SetPathValue("id", "legacy-p")
		rec := httptest.NewRecorder()
		h.GetTaskResource(rec, withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleHuman, Team: tc.team}))
		if rec.Code != tc.code || (tc.code == 200) != strings.Contains(rec.Body.String(), "original") {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if keys, err := store.ListObjects(ctx, ""); err != nil || len(keys) != 3 {
		t.Fatal("unexpected writes", keys, err)
	}
}

func TestHistoricalTaskKeepsGlobalAndTeamScopesSeparate(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	cr := team("alpha-cr")
	cr.Spec.TeamName = "alpha"
	h := newTaskTestHandler(t, store, cr)
	for key, data := range map[string]string{
		"teams/alpha/shared/projects/p/meta.json": `{"project_id":"p","team_id":"alpha-cr","title":"team","status":"cancelled"}`,
		"shared/projects/p/meta.json":             `{"project_id":"p","title":"private","status":"paused"}`,
	} {
		if err := store.PutObject(ctx, key, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	h.importTaskHistory(ctx)
	prefixes, names, err := h.taskMetaPrefixes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, err := h.listMainTasks(ctx, prefixes, nil, "")
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	scope := callerTaskPrefixes(&authpkg.CallerIdentity{Role: authpkg.RoleHuman, Team: "alpha-cr"}, names)
	rows, err := h.listMainTasks(ctx, prefixes, scope, "")
	if err != nil || len(rows) != 1 || rows[0].Title != "team" || rows[0].Status != "cancelled" {
		t.Fatal(rows, err)
	}
}

func TestHistoricalTaskImportSkipsInvalidAndConflictingRecords(t *testing.T) {
	store := ossfake.NewMemory()
	h := newTaskTestHandler(t, store, team("alpha"))
	ctx := t.Context()
	const prefix = "teams/alpha/shared/"
	for id, raw := range map[string]string{
		"mismatch":  `{"project_id":"x","status":"active"}`,
		"removed":   `{"project_id":"removed","deleted":true,"status":"completed"}`,
		"deleted":   `{"project_id":"deleted","status":"deleted"}`,
		"foreign":   `{"project_id":"foreign","team_id":"other","status":"active"}`,
		"broken":    `{`,
		"collision": `{"project_id":"collision","status":"completed"}`,
		"done":      `{"project_id":"done","status":"completed"}`,
	} {
		if err := store.PutObject(ctx, prefix+"projects/"+id+"/meta.json", []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	const live = `{"task_id":"legacy-collision","task_kind":"main","status":"in_progress"}`
	key := prefix + "tasks/legacy-collision/meta.json"
	if err := store.PutObject(ctx, key, []byte(live)); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.importTaskHistoryPass(cancelled, store); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	h.importTaskHistory(ctx)
	if got, _ := store.GetObject(ctx, key); string(got) != live {
		t.Fatal("overwrote task", string(got))
	}
	for _, id := range []string{"mismatch", "foreign", "broken", "removed", "deleted"} {
		if _, err := store.GetObject(ctx, prefix+"tasks/legacy-"+id+"/meta.json"); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(id, err)
		}
	}
	if got, err := store.GetObject(ctx, prefix+"tasks/legacy-done/meta.json"); err != nil || !strings.Contains(string(got), `"status":"completed"`) {
		t.Fatal(string(got), err)
	}
}
