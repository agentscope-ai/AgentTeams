// Package server — tests for the DSH profile plugin management surface.
package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// dshStopStartFake records the apply-restart calls so tests can assert the
// CLI-success / restart relationship.
type dshStopStartFake struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *dshStopStartFake) fn() func(context.Context, string) error {
	return func(context.Context, string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls++
		return f.err
	}
}

func (f *dshStopStartFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// dshTestWorker builds a deepseek-harness Worker CR (checkpointWorker leaves
// the runtime unset, which the DSH surface rejects by design).
func dshTestWorker(name string) *v1beta1.Worker {
	return &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{WorkerName: name, Runtime: "deepseek-harness"},
	}
}

// newTestDshPluginsHandler builds the handler over a fake k8s client with
// the injected exec backend and stop/start recorder.
func newTestDshPluginsHandler(t *testing.T, kubeMode string, exec dshPluginExecer, store *ossfake.Memory, objs ...runtime.Object) (*dshPluginHandler, *dshStopStartFake) {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	h := NewDshPluginsHandler(k8s, "default", kubeMode, nil, store, nil)
	if store != nil {
		h.audit = audit.NewClient(store)
	}
	ss := &dshStopStartFake{}
	h.stopAndStart = ss.fn()
	if exec != nil {
		h.execBackend = func(context.Context, string) (dshPluginExecer, error) { return exec, nil }
	}
	return h, ss
}

// waitForDshTask polls the in-memory task map until the task leaves the
// running/restarting states (the operation runs in a goroutine).
func waitForDshTask(t *testing.T, h *dshPluginHandler, taskID string) *dshPluginTask {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var snapshot *dshPluginTask
	for {
		h.tasksMu.Lock()
		if tk := h.tasks[taskID]; tk != nil {
			c := *tk
			snapshot = &c
		}
		h.tasksMu.Unlock()
		if snapshot != nil && (snapshot.state == "done" || snapshot.state == "failed") {
			return snapshot
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s did not finish (last state: %+v)", taskID, snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Gates
// ---------------------------------------------------------------------------

func TestDshPlugins_KubeMode_Uniform503(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "k8s", exec, nil,
		checkpointTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins", "", "name", "daily-carol")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(exec.commands) != 0 {
		t.Fatalf("exec must not be reached in kube mode, commands=%d", len(exec.commands))
	}
}

func TestDshPlugins_UnknownWorker_404(t *testing.T) {
	h, _ := newTestDshPluginsHandler(t, "embedded", nil, nil)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/ghost/dsh-plugins", "", "name", "ghost")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDshPlugins_WrongRuntime_400BeforeExec(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	piWorker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "pi-worker", Namespace: "default"},
		Spec:       v1beta1.WorkerSpec{WorkerName: "pi-worker", Runtime: "pi"},
	}
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil, checkpointTeam("team-a", "pi-worker"), piWorker)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/pi-worker/dsh-plugins", "", "name", "pi-worker")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(exec.commands) != 0 {
		t.Fatalf("exec must not be reached for a non-DSH worker, commands=%d", len(exec.commands))
	}
}

// ---------------------------------------------------------------------------
// GET inventory
// ---------------------------------------------------------------------------

func TestDshPluginsList_ParsesInventory(t *testing.T) {
	// The literal lines below intentionally carry no leading indentation:
	// tabs are invalid in YAML indentation, and the handler parses this text
	// exactly as a container cat would return it.
	readout := `===PKG===
{"name":"headless","dependencies":{"@agentteams/teamharness":"1.2.3","@scope/base":"0.1.0"},"dsh":{"profile":{"bundles":["@agentteams/teamharness","extra-bundle"]}}}

===PATCH===
- type: patch
  target: some.tool
  config:
    enabled: false
- type: disable
  target: other.tool
`
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return readout, "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins", "", "name", "daily-carol")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := decodeJSON(t, rec.Body.String())
	if view["initialized"] != true {
		t.Errorf("initialized=%v want true", view["initialized"])
	}
	plugins, _ := view["plugins"].([]interface{})
	if len(plugins) != 2 {
		t.Fatalf("plugins len=%d: %v", len(plugins), view["plugins"])
	}
	first := plugins[0].(map[string]interface{})
	if first["name"] != "@agentteams/teamharness" || first["source"] != "1.2.3" || first["active"] != true {
		t.Errorf("first plugin wrong: %v", first)
	}
	second := plugins[1].(map[string]interface{})
	if second["name"] != "@scope/base" || second["source"] != "0.1.0" || second["active"] != false {
		t.Errorf("second plugin wrong: %v", second)
	}
	bundles := view["bundles"].([]interface{})
	if len(bundles) != 2 || bundles[0] != "@agentteams/teamharness" || bundles[1] != "extra-bundle" {
		t.Errorf("bundles wrong: %v", view["bundles"])
	}
	patchLayer := view["patchLayer"].([]interface{})
	if len(patchLayer) != 2 {
		t.Errorf("patchLayer len=%d: %v", len(patchLayer), view["patchLayer"])
	}
}

func TestDshPluginsList_ExitNonZero_EmptyInventory(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "cat: no such file", 1, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins", "", "name", "daily-carol")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := decodeJSON(t, rec.Body.String())
	if view["initialized"] != false {
		t.Errorf("initialized=%v want false", view["initialized"])
	}
}

func TestDshPluginsList_ExecError_502(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, errors.New("container not running") }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins", "", "name", "daily-carol")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// POST operations
// ---------------------------------------------------------------------------

func TestDshPluginsInstall_HappyPath(t *testing.T) {
	store := ossfake.NewMemory()
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "added 1 package", "", 0, nil }
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, store,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"install","spec":"@agentteams/teamharness@1.2.3"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON(t, rec.Body.String())
	taskID := resp["task_id"].(string)
	if resp["state"] != "running" {
		t.Errorf("initial state=%v want running", resp["state"])
	}
	task := waitForDshTask(t, h, taskID)
	if task.state != "done" || !task.restarted || task.exitCode != 0 {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 1 {
		t.Errorf("stop+start calls=%d want 1", ss.count())
	}
	// The CLI verb is pnpm add and the user argument only ever reaches $1
	// (the last positional argument of the sh -c).
	cmd := exec.lastCommand()
	if len(cmd) != 5 || cmd[0] != "sh" || cmd[1] != "-c" || cmd[4] != "@agentteams/teamharness@1.2.3" {
		t.Fatalf("command shape wrong: %v", cmd)
	}
	if !strings.Contains(cmd[2], `exec dsh plugin --profile headless add "$1"`) {
		t.Errorf("script missing pnpm add verb: %s", cmd[2])
	}
	if !strings.Contains(cmd[2], "AGENTTEAMS_WORKER_NAME") || !strings.Contains(cmd[2], "DSH_HOME") {
		t.Errorf("script missing env resolution: %s", cmd[2])
	}
	if !auditActionPresent(t, store, "dsh_plugin_install") {
		t.Errorf("audit line for dsh_plugin_install missing")
	}
}

func TestDshPluginsInstall_CLIFailure_NoRestart(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "pnpm ERR! package not found", 1, nil }
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"install","spec":"no-such-package@9.9.9"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "failed" || task.restarted || task.exitCode != 1 {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 0 {
		t.Errorf("a failed CLI operation must not restart the worker, calls=%d", ss.count())
	}
	if !strings.Contains(task.output, "pnpm ERR! package not found") {
		t.Errorf("task output missing stderr tail: %q", task.output)
	}
}

func TestDshPluginsInstall_ExecError_Failed(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, errors.New("docker exec failed") }
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"install","spec":"x@1.0.0"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "failed" || task.restarted {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 0 {
		t.Errorf("exec error must not restart, calls=%d", ss.count())
	}
}

func TestDshPluginsRemove_HappyPath(t *testing.T) {
	store := ossfake.NewMemory()
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "removed 1 package", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, store,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"remove","package":"@agentteams/teamharness"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "done" || !task.restarted {
		t.Fatalf("task=%+v", task)
	}
	cmd := exec.lastCommand()
	if cmd[4] != "@agentteams/teamharness" {
		t.Errorf("remove arg=%q", cmd[3])
	}
	if !strings.Contains(cmd[2], `exec dsh plugin --profile headless remove "$1"`) {
		t.Errorf("script missing pnpm remove verb: %s", cmd[2])
	}
	if !auditActionPresent(t, store, "dsh_plugin_remove") {
		t.Errorf("audit line for dsh_plugin_remove missing")
	}
}

func TestDshPlugins_Leader_Forbidden(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	req := codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations",
		`{"action":"install","spec":"x@1.0.0"}`, "name", "daily-carol")
	req = withCaller(req, &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "alpha-lead", Team: "team-a"})
	rec := httptest.NewRecorder()
	h.StartOperation(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(exec.commands) != 0 {
		t.Fatalf("leader write must not reach exec, commands=%d", len(exec.commands))
	}
}

func TestDshPlugins_Validation_400(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	cases := []struct{ name, body string }{
		{"install without spec", `{"action":"install"}`},
		{"spec with whitespace and shell metacharacters", `{"action":"install","spec":"pkg; rm -rf /"}`},
		{"unknown action", `{"action":"bogus","spec":"x@1.0.0"}`},
		{"remove with uppercase name", `{"action":"remove","package":"BAD_NAME"}`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", tc.body, "name", "daily-carol")))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status=%d want 400: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if len(exec.commands) != 0 {
		t.Fatalf("validation failures must not reach exec, commands=%d", len(exec.commands))
	}
}

func TestDshPlugins_Busy_409(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	h.tasksMu.Lock()
	h.tasks["existing"] = &dshPluginTask{worker: "daily-carol", action: "install", state: "running"}
	h.tasksMu.Unlock()
	body := `{"action":"install","spec":"y@2.0.0"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestDshConfigPut_RejectedWhileOperationRunning: config PUTs share the
// operation busy gate so a save cannot interleave with an install/remove or
// enable/disable operation on the same worker.
func TestDshConfigPut_RejectedWhileOperationRunning(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	h.tasksMu.Lock()
	h.tasks["existing"] = &dshPluginTask{worker: "daily-carol", action: "disable", state: "running"}
	h.tasksMu.Unlock()
	cases := []struct {
		name string
		put  func(http.ResponseWriter, *http.Request)
		body string
	}{
		{"plugin config", h.PutPluginConfig, `{"plugin":"session-title","config":{"maxTitleBytes":60}}`},
		{"entry config", h.PutEntryConfig, `{"id":"agent-loop","config":{"approvalPolicy":"never"}}`},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		tc.put(rec, adminCaller(codingCliRequest(http.MethodPut, "/api/v1/workers/daily-carol/dsh-config-surface", tc.body, "name", "daily-carol")))
		if rec.Code != http.StatusConflict {
			t.Errorf("%s: status=%d want 409 body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	if len(exec.commands) != 0 {
		t.Fatalf("config PUT while an operation runs must not reach exec, commands=%v", exec.commands)
	}
}

// TestDshOperation_RejectedWhileConfigWriteInFlight covers the other half
// of the busy gate: StartOperation rejects while a config PUT holds the
// patch-write gate, so a config save and an operation cannot overlap even
// if the operation arrived after the PUT's gate check.
func TestDshOperation_RejectedWhileConfigWriteInFlight(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	h.tasksMu.Lock()
	h.patchWrites["daily-carol"] = 1
	h.tasksMu.Unlock()
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations",
		`{"action":"install","spec":"x@1.0.0"}`, "name", "daily-carol")))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
	}
	if len(exec.commands) != 0 {
		t.Fatalf("rejected operation must not reach exec, commands=%v", exec.commands)
	}
}

func TestDshPlugins_RestartFailure_FailedWithRestartTail(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "added 1 package", "", 0, nil }
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	ss.err = errors.New("stop failed")
	body := `{"action":"install","spec":"x@1.0.0"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "failed" || task.restarted {
		t.Fatalf("task=%+v", task)
	}
	if !strings.Contains(task.output, "[restart] stop failed") {
		t.Errorf("task output missing restart tail: %q", task.output)
	}
}

// ---------------------------------------------------------------------------
// Task polling
// ---------------------------------------------------------------------------

func TestDshPluginsTask_NotFound_404(t *testing.T) {
	h, _ := newTestDshPluginsHandler(t, "embedded", nil, nil, dshTestWorker("daily-carol"))
	rec := httptest.NewRecorder()
	h.GetOperation(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins/operations/nonexistent", "", "name", "daily-carol", "task_id", "nonexistent")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestDshPluginsTask_OtherWorker_404 asserts the anti-probing rule: a valid
// task id is unknown to any worker that does not own it.
func TestDshPluginsTask_OtherWorker_404(t *testing.T) {
	h, _ := newTestDshPluginsHandler(t, "embedded", nil, nil,
		checkpointTeam("team-a", "daily-carol", "other-worker"), dshTestWorker("daily-carol"), dshTestWorker("other-worker"))
	h.tasksMu.Lock()
	h.tasks["abc123"] = &dshPluginTask{worker: "daily-carol", action: "install", state: "running"}
	h.tasksMu.Unlock()
	rec := httptest.NewRecorder()
	h.GetOperation(rec, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/other-worker/dsh-plugins/operations/abc123", "", "name", "other-worker", "task_id", "abc123")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestDshPluginsTask_DonePolling_Shape(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "ok", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"install","spec":"z@3.0.0"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	taskID := decodeJSON(t, rec.Body.String())["task_id"].(string)
	task := waitForDshTask(t, h, taskID)
	if task.state != "done" {
		t.Fatalf("task=%+v", task)
	}
	rec2 := httptest.NewRecorder()
	h.GetOperation(rec2, adminCaller(codingCliRequest(http.MethodGet, "/api/v1/workers/daily-carol/dsh-plugins/operations/"+taskID, "", "name", "daily-carol", "task_id", taskID)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	view := decodeJSON(t, rec2.Body.String())
	if view["state"] != "done" || view["worker"] != "daily-carol" || view["action"] != "install" ||
		view["arg"] != "z@3.0.0" || view["restarted"] != true || view["task_id"] != taskID {
		t.Errorf("poll view wrong: %v", view)
	}
	if view["finishedAt"] == "" || view["finishedAt"] == nil {
		t.Errorf("finishedAt missing: %v", view["finishedAt"])
	}
}

// ---------------------------------------------------------------------------
// Enable / disable (file-level cordis.patch.yml writes)
// ---------------------------------------------------------------------------

func TestDshPlugins_Disable_AppendsOverride(t *testing.T) {
	store := ossfake.NewMemory()
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	var writeYAML string
	exec.respond = func(cmd []string) (string, string, int, error) {
		if strings.Contains(cmd[2], `cat "$D/cordis.patch.yml"`) {
			return "", "", 0, nil // patch layer does not exist yet
		}
		if strings.Contains(cmd[2], `printf '%s' "$1"`) {
			writeYAML = cmd[len(cmd)-1]
			return "cordis.patch.yml disable applied for my-plugin", "", 0, nil
		}
		t.Errorf("unexpected exec command: %v", cmd)
		return "", "", 1, nil
	}
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, store,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"disable","plugin":"my-plugin"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "done" || !task.restarted || task.exitCode != 0 {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 1 {
		t.Errorf("stop+start calls=%d want 1 (apply-restart after a file change)", ss.count())
	}
	cmd := exec.lastCommand()
	if len(cmd) != 5 || cmd[0] != "sh" || cmd[1] != "-c" {
		t.Fatalf("command shape wrong: %v", cmd)
	}
	if !strings.Contains(cmd[2], `printf '%s' "$1"`) || !strings.Contains(cmd[2], "cordis.patch.yml.tmp") {
		t.Fatalf("write script missing atomic tmp+rename write: %s", cmd[2])
	}
	if !strings.Contains(writeYAML, "my-plugin") || !strings.Contains(writeYAML, "disabled: true") {
		t.Fatalf("written YAML missing the disable override entry: %q", writeYAML)
	}
	persisted, err := store.GetObject(context.Background(), "agents/daily-carol/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("toggle did not persist the patch layer to OSS: %v", err)
	}
	if !strings.Contains(string(persisted), "my-plugin") || !strings.Contains(string(persisted), "disabled: true") {
		t.Fatalf("persisted patch layer missing the disable override: %s", persisted)
	}
	if !auditActionPresent(t, store, "dsh_plugin_disable") {
		t.Errorf("audit line for dsh_plugin_disable missing")
	}
}

func TestDshPlugins_Enable_RemovesDisableOverride(t *testing.T) {
	store := ossfake.NewMemory()
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	var writeYAML string
	exec.respond = func(cmd []string) (string, string, int, error) {
		if strings.Contains(cmd[2], `cat "$D/cordis.patch.yml"`) {
			return "- id: my-plugin\n  disabled: true\n- id: keep-plugin\n  disabled: true\n", "", 0, nil
		}
		if strings.Contains(cmd[2], `printf '%s' "$1"`) {
			writeYAML = cmd[len(cmd)-1]
			return "cordis.patch.yml enable applied for my-plugin", "", 0, nil
		}
		t.Errorf("unexpected exec command: %v", cmd)
		return "", "", 1, nil
	}
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, store,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"enable","plugin":"my-plugin"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "done" || !task.restarted || task.exitCode != 0 {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 1 {
		t.Errorf("stop+start calls=%d want 1 (apply-restart after a file change)", ss.count())
	}
	// Only the disable override for my-plugin is removed; the unrelated
	// keep-plugin override stays.
	if strings.Contains(writeYAML, "my-plugin") {
		t.Fatalf("enable must remove my-plugin's override entry: %q", writeYAML)
	}
	if !strings.Contains(writeYAML, "keep-plugin") {
		t.Fatalf("enable must leave unrelated overrides alone: %q", writeYAML)
	}
	persisted, err := store.GetObject(context.Background(), "agents/daily-carol/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("enable did not persist the patch layer to OSS: %v", err)
	}
	if strings.Contains(string(persisted), "my-plugin") || !strings.Contains(string(persisted), "keep-plugin") {
		t.Fatalf("persisted patch layer does not match the enable result: %s", persisted)
	}
	if !auditActionPresent(t, store, "dsh_plugin_enable") {
		t.Errorf("audit line for dsh_plugin_enable missing")
	}
}

func TestDshPlugins_Enable_NoOverride_NoRestart(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) {
		if strings.Contains(cmd[2], `printf '%s' "$1"`) {
			t.Errorf("a no-op enable must not write the patch layer")
			return "", "", 0, nil
		}
		return "- id: other-plugin\n  disabled: true\n", "", 0, nil
	}
	h, ss := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	body := `{"action":"enable","plugin":"my-plugin"}`
	rec := httptest.NewRecorder()
	h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", body, "name", "daily-carol")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	task := waitForDshTask(t, h, decodeJSON(t, rec.Body.String())["task_id"].(string))
	if task.state != "done" || task.restarted || task.exitCode != 0 {
		t.Fatalf("task=%+v", task)
	}
	if ss.count() != 0 {
		t.Errorf("a no-op enable must not restart the worker, calls=%d", ss.count())
	}
	if !strings.Contains(task.output, "no change") {
		t.Errorf("task output should explain the no-op: %q", task.output)
	}
}

func TestDshPlugins_Toggle_Validation400(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}}
	exec.respond = func(cmd []string) (string, string, int, error) { return "", "", 0, nil }
	h, _ := newTestDshPluginsHandler(t, "embedded", exec, nil,
		checkpointTeam("team-a", "daily-carol"), dshTestWorker("daily-carol"))
	cases := []struct {
		body string
		want string
	}{
		{`{"action":"enable","plugin":""}`, "non-empty plugin entry id"},
		{`{"action":"disable","plugin":"bad id"}`, "invalid plugin entry id"},
		{`{"action":"toggle","plugin":"x"}`, "action must be"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.StartOperation(rec, adminCaller(codingCliRequest(http.MethodPost, "/api/v1/workers/daily-carol/dsh-plugins/operations", c.body, "name", "daily-carol")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body=%s status=%d want 400 (body=%s)", c.body, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("body=%s message %q missing %q", c.body, rec.Body.String(), c.want)
		}
	}
}
