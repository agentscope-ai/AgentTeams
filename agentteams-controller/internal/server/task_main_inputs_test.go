package server

import (
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestMainAttachmentPreparedAndVersionBound(t *testing.T) {
	store := ossfake.NewMemory()
	h := newProjectTestHandler(t, store, team("alpha-team"))
	id := sourceMainTaskID("default", "alpha-team", "leader", "$start")
	root := "teams/alpha-team/shared/tasks/"
	key := root + id + "/meta.json"
	main := map[string]any{"task_id": id, "task_kind": "main", "status": "in_progress", "assigned_to": "@leader:local", "team_id": "alpha-team", "task_origin": map[string]any{"dispatch_agent": "default", "event_id": "$start"}, "tasks": []map[string]any{{"task_id": "child", "assigned_to": "dev"}}}
	putTask(store, key, main)
	object := "shared/tasks/" + id + "/input/新版 演示.pptx"
	if err := store.PutObject(t.Context(), object, []byte("original")); err != nil {
		t.Fatal(err)
	}
	task := map[string]any{"main_task_id": id, "task_id": "child", "assigned_to": "dev"}
	prepare := func() []taskInputContext {
		inputs, _, err := h.taskBeginInputs(httptest.NewRequest("POST", "/", nil), root+"child/meta.json", task, nil)
		if err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	inputs := prepare()
	if len(inputs) != 1 || !inputs[0].ReadOnly || inputs[0].TaskID != id || len(inputs[0].Files) != 1 {
		t.Fatalf("inputs: %+v", inputs)
	}
	f := inputs[0].Files[0]
	read := func(ref string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/files?team=alpha-team&artifactId="+url.QueryEscape(ref)+"&version="+url.QueryEscape(f.Version), nil)
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		h.GetTaskFiles(w, withCaller(r, &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}))
		return w
	}
	if w := read(f.ArtifactID); w.Code != 200 || w.Body.String() != "original" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if w := read(mainInputRef + "Li4vYQ"); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if err := store.PutObject(t.Context(), object, []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	if w := read(f.ArtifactID); w.Code != 409 {
		t.Fatal(w.Code)
	}
	main["team_id"] = "other"
	putTask(store, key, main)
	if len(prepare()) != 0 || read(f.ArtifactID).Code != 404 {
		t.Fatal("foreign input")
	}
}
