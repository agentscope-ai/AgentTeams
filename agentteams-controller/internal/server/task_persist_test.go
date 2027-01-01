package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func persistCall(t *testing.T, h *TaskHandler, caller *authpkg.CallerIdentity, in persistInput, status int) map[string]any {
	t.Helper()
	b, _ := json.Marshal(in)
	r := httptest.NewRequest("POST", "/api/v1/tasks/main/persist?team=alpha", strings.NewReader(string(b)))
	r.SetPathValue("id", "main")
	w := httptest.NewRecorder()
	h.SetPersist(w, withCaller(r, caller))
	if w.Code != status {
		t.Fatalf("persist %s: got %d want %d %s", in.Mode, w.Code, status, w.Body.String())
	}
	var result map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	return coordinationMap(coordinationMap(result, "task"), "persist")
}

func TestPersistLeaderRuntimes(t *testing.T) {
	for _, runtime := range []string{"qwenpaw", "codex", "hermes", "claudecode", "deepseek-harness", "openhuman"} {
		t.Run(runtime, func(t *testing.T) {
			h, _, leader, _ := taskPlanFixture(t)
			worker, err := h.coordination.worker(t.Context(), "lead-cr")
			if err != nil {
				t.Fatal(err)
			}
			worker.Spec.Runtime = runtime
			if err := h.coordination.deps.Client.Update(t.Context(), worker); err != nil {
				t.Fatal(err)
			}
			if w := callPlan(h, leader, planRequest()); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			cfg := persistCall(t, h, leader, persistInput{Mode: "follow_up"}, 200)
			watch := persistCall(t, h, leader, persistInput{Mode: "observe", Generation: coordinationString(cfg, "generation"), State: "tracking", Fingerprint: strings.Repeat("a", 64)}, 200)
			e := coordinationEvent{Kind: "task_persist", MainTaskID: "main", DeliveryID: coordinationString(watch, "delivery")}
			routed, err := h.coordination.resolve(t.Context(), e, leader)
			if err != nil || routed.RecipientRuntime != runtime || routed.Actor != routed.Recipient {
				t.Fatal(routed, err)
			}
		})
	}
}

func TestPersistLifecycle(t *testing.T) {
	h, _, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	cfg := persistInput{Mode: "follow_up", Goal: "https://github.com/example/repo/pull/12"}
	persistCall(t, h, &authpkg.CallerIdentity{Role: authpkg.RoleWorker}, cfg, 403)
	persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: strings.Repeat("x", 8193)}, 400)
	prior := persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: "earlier goal"}, 200)
	watch := persistCall(t, h, leader, cfg, 200)
	persistCall(t, h, leader, persistInput{Mode: "off", Generation: coordinationString(prior, "generation")}, 409)
	generation := coordinationString(watch, "generation")
	if generation == "" || persistCall(t, h, leader, cfg, 200)["generation"] != generation {
		t.Fatal("enable not idempotent")
	}
	list := func() string {
		w := httptest.NewRecorder()
		h.ActivePersist(w, withCaller(httptest.NewRequest("GET", "/api/v1/tasks/persist/active", nil), leader))
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		return w.Body.String()
	}
	if !strings.Contains(list(), generation) {
		t.Fatal(list())
	}
	h.persistKeys = nil
	h.recoverTaskNotifications(t.Context())
	if !strings.Contains(list(), generation) {
		t.Fatal("restart lost watch", list())
	}
	observe := persistInput{Mode: "observe", Generation: generation, State: "open", Details: map[string]any{"hint": "sample"}, Fingerprint: strings.Repeat("a", 64)}
	persistCall(t, h, &authpkg.CallerIdentity{Role: authpkg.RoleAdmin}, observe, 403)
	first := persistCall(t, h, leader, observe, 200)
	observe.Previous = observe.Fingerprint
	if first["delivery"] == nil || persistCall(t, h, leader, observe, 200)["delivery"] != first["delivery"] {
		t.Fatal("duplicate wake")
	}
	main, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	notice := coordinationMap(coordinationMap(main, "task_notifications"), "persist")
	if notice["status"] != "queued" {
		t.Fatalf("wake not admitted: %v", notice)
	}
	e := coordinationEvent{Kind: "task_persist", MainTaskID: "main", DeliveryID: first["delivery"].(string)}
	routed, err := h.coordination.resolve(t.Context(), e, leader)
	if err != nil || routed.Recipient != routed.Actor || strings.Contains(routed.Text, cfg.Goal) || !strings.Contains(routed.Text, "Persist check") {
		t.Fatal(routed, err)
	}
	observe.Fingerprint = strings.Repeat("b", 64)
	if persistCall(t, h, leader, observe, 200)["delivery"] == first["delivery"] {
		t.Fatal("comment change ignored")
	}
	persistCall(t, h, leader, persistInput{Mode: "off"}, 200)
	persistCall(t, h, leader, persistInput{Mode: "off"}, 200)
	updated, _ := h.coordination.read(t.Context(), "teams/alpha/shared/tasks/main/meta.json")
	var changes []string
	for _, entry := range updated["history"].([]any) {
		row := entry.(map[string]any)
		if action := coordinationString(row, "action"); strings.HasPrefix(action, "persist ") {
			if row["actor"] != authzActor(leader) {
				t.Fatal("missing actor")
			}
			changes = append(changes, action)
		}
	}
	if strings.Join(changes, ",") != "persist follow_up,persist follow_up,persist off" {
		t.Fatal(changes)
	}
	if _, err := h.coordination.resolve(t.Context(), e, leader); err == nil || strings.Contains(list(), generation) {
		t.Fatal("disabled watch still active")
	}
	persistCall(t, h, leader, cfg, 200)
	persistCall(t, h, leader, observe, 409)
	if w := callMainCancellation(h, leader, "stop"); w.Code != 200 || !strings.Contains(list(), `"tasks":[]`) {
		t.Fatal(w.Body.String(), list())
	}
	persistCall(t, h, leader, cfg, 409)
}

// Exercise the shared Python loop against the real HTTP handlers. The only
// external service in this fixture is a scripted GitHub response over local Git.
func TestPersistReviewCycle(t *testing.T) {
	if os.Getenv("AGENTTEAMS_TEST_PERSIST") != "1" {
		t.Skip("set AGENTTEAMS_TEST_PERSIST=1 for local Git + Python integration")
	}
	bin := t.TempDir()
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin+"/agt", "../../cmd/agt").CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
	for _, runtime := range []string{"qwenpaw", "codex", "hermes", "claudecode", "deepseek-harness", "openhuman"} {
		for _, role := range []string{"author", "reviewer"} {
			t.Run(runtime+"/"+role, func(t *testing.T) { runPersistReviewCycle(t, bin, runtime, role) })
		}
	}
}

func runPersistReviewCycle(t *testing.T, bin, runtime, role string) {
	h, store, caller := taskCompleteFixture(t)
	worker, err := h.coordination.worker(t.Context(), "lead-cr")
	if err != nil {
		t.Fatal(err)
	}
	worker.Spec.Runtime = runtime
	if err := h.coordination.deps.Client.Update(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, err := h.coordination.read(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	main["task_plan"] = map[string]any{"id": "plan", "actor_name": "lead-cr"}
	putTask(store, key, main)
	// The Matrix fixture records a real HTTP send without a homeserver.
	provisioned, _, _, _ := taskPlanFixture(t)
	h.coordination.deps.Provisioner = provisioned.coordination.deps.Provisioner
	delivered := make(chan json.RawMessage, 1)
	matrix := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/send/org.agentteams.coordination/") {
			t.Errorf("unexpected visible event %v", r.URL.Path)
		}
		var packet json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
		}
		delivered <- packet
		_, _ = w.Write([]byte(`{"event_id":"$fixture"}`))
	}))
	defer matrix.Close()
	h.coordination.deps.MatrixConfig.ServerURL = matrix.URL
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/coordination/events/{id}", h.coordination.GetEvent)
	mux.HandleFunc("POST /api/v1/fixture/send/{id}", func(w http.ResponseWriter, r *http.Request) {
		h.coordination.step(r.Context(), coordinationPending+r.PathValue("id")+".json")
		select {
		case packet := <-delivered:
			_, _ = w.Write(packet)
		default:
			http.Error(w, "no delivery", 500)
		}
	})
	mux.HandleFunc("POST /api/v1/tasks/{id}/persist", h.SetPersist)
	mux.HandleFunc("GET /api/v1/tasks/persist/active", h.ActivePersist)
	mux.HandleFunc("GET /api/v1/tasks/{id}/meta", h.GetTaskMeta)
	mux.HandleFunc("POST /api/v1/tasks/{id}/complete", h.CompleteTask)
	mux.HandleFunc("GET /api/v1/workers/lead-cr", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"role":"team_leader","phase":"Running","state":"Running"}`))
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { mux.ServeHTTP(w, withCaller(r, caller)) }))
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "../../../shared/tests/persist_review_cycle.py", server.URL, bin, runtime, role)
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPersistDoesNotDelayAcceptance(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	main["task_plan"] = map[string]any{"id": "plan"}
	putTask(store, key, main)
	childKey := "teams/alpha/shared/tasks/t1/meta.json"
	child, _ := h.coordination.read(t.Context(), childKey)
	child["execution"] = map[string]any{"checkpoint": map[string]any{"delivery": "delivered", "reply_event": "$result"}}
	putTask(store, childKey, child)
	provisioned, _, _, _ := taskPlanFixture(t)
	h.coordination.deps.Provisioner = provisioned.coordination.deps.Provisioner
	sent := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent <- r.URL.Path
		_, _ = w.Write([]byte(`{"event_id":"$ready"}`))
	}))
	defer server.Close()
	h.coordination.deps.MatrixConfig.ServerURL = server.URL
	event, err := h.coordination.resolve(t.Context(), coordinationEvent{Kind: "main_task_ready", MainTaskID: "main"}, leader)
	if err != nil {
		t.Fatal(err)
	}
	d := coordinationDelivery{Event: event, Transport: "matrix", Status: "queued"}
	advance := func() { h.coordination.advance(t.Context(), &d, func() error { return nil }) }
	persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: "https://github.com/org/repo/pull/123"}, 200)
	advance()
	if len(sent) != 1 || d.NativeID != "matrix:$ready" {
		t.Fatal("monitoring delayed acceptance", d)
	}
}

func TestPersistDoesNotBlockCompletion(t *testing.T) {
	h, store, leader := taskCompleteFixture(t)
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	main["task_plan"] = map[string]any{"id": "plan"}
	putTask(store, key, main)
	watch := persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: "https://github.com/org/repo/pull/123"}, 200)
	persistCall(t, h, leader, persistInput{Mode: "observe", Generation: coordinationString(watch, "generation"), State: "open", Details: map[string]any{"review": "APPROVED"}, Fingerprint: strings.Repeat("c", 64)}, 200)
	if w := callTaskComplete(h, leader, "finished"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestPersistDoesNotBlockForceFinish(t *testing.T) {
	h, _, leader, _ := taskPlanFixture(t)
	if w := callPlan(h, leader, planRequest()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	watch := persistCall(t, h, leader, persistInput{Mode: "follow_up", Goal: "https://github.com/org/repo/pull/123"}, 200)
	persistCall(t, h, leader, persistInput{Mode: "observe", Generation: coordinationString(watch, "generation"), State: "open", Details: map[string]any{"review": "APPROVED"}, Fingerprint: strings.Repeat("c", 64)}, 200)
	if w := callForceFinish(h, leader); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestPersistAcceptsOpaqueTemplate(t *testing.T) {
	h, _, leader := taskCompleteFixture(t)
	persistCall(t, h, leader, persistInput{Mode: "queue_monitor", Goal: "job-123"}, 200)
	if w := callTaskComplete(h, leader, "finished"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
}

func TestPersistDefersOnlyActiveReviewAndDeliveredApproval(t *testing.T) {
	h, store, _, _ := taskSubmitFixture(t)
	key := "teams/alpha/shared/tasks/main/meta.json"
	main, _ := h.coordination.read(t.Context(), key)
	childKey := "teams/alpha/shared/tasks/t1/meta.json"
	child, _ := h.coordination.read(t.Context(), childKey)
	child["status"], child["submission_id"], child["decision_class"], child["result_status"] = "submitted", "s", "r1", "SUCCESS"
	card := map[string]any{"event_id": "$card", "submission_id": "s"}
	child["task_notifications"] = map[string]any{"submitted": map[string]any{"review_card": card}}
	now := time.Now().UTC()
	check := func(want bool) {
		t.Helper()
		putTaskRecord(store, childKey, child)
		if h.deferPersistWake(t.Context(), key, main, now) != want {
			t.Fatalf("wrong wake disposition: %v %v", main, child)
		}
	}
	check(true)
	card["submission_id"] = "stale"
	check(false)
	card["submission_id"] = "s"
	child["result_status"] = "BLOCKED"
	check(false)
	main["tasks"] = []any{map[string]any{"status": "completed", "task_id": "t1"}}
	main["task_notifications"] = map[string]any{"ready": map[string]any{"status": "queued", "ready_at": now.Format(time.RFC3339Nano)}}
	check(true)
	now = now.Add(3 * time.Minute)
	check(false)
}
