// Package server — tests for the Pi extension detail read surface
// (worker_pi_detail.go): gate discipline (name / embedded / worker
// existence / pi-only runtime / team scope), the single read-only exec
// contract, static MCP-server extraction, and redaction guarantees.
package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newTestPiDetailHandler builds the handler over a fake K8s client with
// the injected exec backend (mirrors newTestCodingCliHandler /
// newTestDshPluginsHandler).
func newTestPiDetailHandler(t *testing.T, kubeMode string, exec *fakeExecBackend, objs ...runtime.Object) *piDetailHandler {
	t.Helper()
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	h := NewPiDetailHandler(k8s, "default", kubeMode, nil)
	if exec != nil {
		h.execBackend = func(context.Context, string) (piDetailExecer, error) { return exec, nil }
	}
	return h
}

// piDetailRequest builds a request with the path value the mux would set
// (name), so handler validation — not URL parsing — is what gets tested.
func piDetailRequest(name string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/workers/placeholder/pi-detail", nil)
	req.SetPathValue("name", name)
	return req
}

// piDetailCannedReadout is the marker-delimited readout the container
// script would produce for a pi worker whose .pi state carries one agent
// extension (teamharness-pi: package.json + two JS entry files), the
// baked template extension, a models.json with a fake API key, a present
// auth.json (whose content the script must never report), and two skills.
const piDetailCannedReadout = `===AGENTDIR===
/root/agentteams-fs/agents/daily-carol/.pi
===EXT===agent|teamharness-pi
===EXTPKG===
{"name":"agentteams-teamharness-pi","version":"0.1.0","private":true,"type":"module","description":"TeamHarness for Pi","pi":{"extensions":["./extension.js"]}}
===EXTFILE===extension.js
import { createRequire } from 'node:module';

pi.registerMcpServer("teamharness", {
  type: "stdio",
  command: "node",
  args: ["/opt/agentteams/teamharness-pi/mcp/server.js"],
  env: {
    AGENTTEAMS_WORKER_NAME: process.env.AGENTTEAMS_WORKER_NAME,
    FAKE_API_KEY: "sk-fake-secret-value-123"
  }
});

pi.registerTool("send_matrix_message", { description: "Send a Matrix message" });
===EXTFILE===helper.js
export function helper() { return 1; }
===EXT===template|teamharness-pi
===EXTPKG===
{"name":"agentteams-teamharness-pi","version":"0.1.0","private":true,"type":"module","description":"TeamHarness for Pi (baked template)","pi":{"extensions":["./extension.js"]}}
===EXTFILE===extension.js
pi.registerMcpServer("teamharness", { type: "stdio", command: "node", args: ["/opt/agentteams/teamharness-pi/mcp/server.js"], env: { BAKED_KEY_NAME: process.env.BAKED_KEY_NAME } });
===MODELS===
{"providers":{"openai":{"baseUrl":"https://api.example.test/v1","apiKey":"sk-fake-model-key-456","model":"gpt-fake-1"},"local":{"models":[{"id":"local-model-1"}]},"selected":"openai"}}
===AUTH===
present
===SKILLS===
team-collaboration
task-execution
`

// ---------------------------------------------------------------------------
// Happy path
// ---------------------------------------------------------------------------

// TestPiDetail_PiHappyPath: a pi worker's .pi state is read back as the
// structured view — agent + template extensions with static MCP-server
// extraction (env key names only), model provider entries with the API
// key redacted, auth presence without content, and skill names.
func TestPiDetail_PiHappyPath(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
		return piDetailCannedReadout, "", 0, nil
	}}
	h := newTestPiDetailHandler(t, "embedded", exec, piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(piDetailRequest("daily-carol")))

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Exactly one read-only exec, always sh -c.
	if len(exec.commands) != 1 {
		t.Fatalf("exec issued %d times, want exactly 1", len(exec.commands))
	}
	c := exec.commands[0]
	if len(c) != 3 || c[0] != "sh" || c[1] != "-c" {
		t.Fatalf("exec command=%v, want [sh -c <script>]", c)
	}

	body := rec.Body.String()
	for _, secret := range []string{"sk-fake-secret-value-123", "sk-fake-model-key-456"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret value %q leaked into the response: %s", secret, body)
		}
	}

	view := decodeJSON(t, body)
	if view["runtime"] != "pi" {
		t.Fatalf("runtime=%v, want pi", view["runtime"])
	}
	if view["worker"] != "daily-carol" {
		t.Fatalf("worker=%v", view["worker"])
	}
	if view["agent_dir"] != "/root/agentteams-fs/agents/daily-carol/.pi" {
		t.Fatalf("agent_dir=%v", view["agent_dir"])
	}
	if view["auth_present"] != true {
		t.Fatalf("auth_present=%v, want true (existence only, never content)", view["auth_present"])
	}

	exts, ok := view["extensions"].([]interface{})
	if !ok || len(exts) != 2 {
		t.Fatalf("extensions=%v, want 2 entries", view["extensions"])
	}
	agent := exts[0].(map[string]interface{})
	if agent["source"] != "agent" || agent["dir"] != "teamharness-pi" {
		t.Fatalf("first extension=%v", agent)
	}
	if agent["name"] != "agentteams-teamharness-pi" || agent["version"] != "0.1.0" {
		t.Fatalf("extension identity=%v", agent)
	}
	if agent["description"] != "TeamHarness for Pi" {
		t.Fatalf("extension description=%v", agent["description"])
	}
	entries := agent["entries"].([]interface{})
	if len(entries) != 1 || entries[0] != "./extension.js" {
		t.Fatalf("entries=%v", agent["entries"])
	}
	servers := agent["mcp_servers"].([]interface{})
	if len(servers) != 1 {
		t.Fatalf("mcp_servers=%v, want 1", agent["mcp_servers"])
	}
	srv := servers[0].(map[string]interface{})
	if srv["name"] != "teamharness" || srv["type"] != "stdio" || srv["command"] != "node" {
		t.Fatalf("mcp server=%v", srv)
	}
	args := srv["args"].([]interface{})
	if len(args) != 1 || args[0] != "/opt/agentteams/teamharness-pi/mcp/server.js" {
		t.Fatalf("mcp args=%v", srv["args"])
	}
	envKeys := map[string]bool{}
	for _, k := range srv["env_keys"].([]interface{}) {
		envKeys[k.(string)] = true
	}
	if !envKeys["AGENTTEAMS_WORKER_NAME"] || !envKeys["FAKE_API_KEY"] || len(envKeys) != 2 {
		t.Fatalf("mcp env_keys=%v, want exactly AGENTTEAMS_WORKER_NAME + FAKE_API_KEY", srv["env_keys"])
	}
	tools := agent["tools"].([]interface{})
	if len(tools) != 1 || tools[0] != "send_matrix_message" {
		t.Fatalf("tools=%v", agent["tools"])
	}
	redFields := map[string]bool{}
	for _, k := range agent["redacted_fields"].([]interface{}) {
		redFields[k.(string)] = true
	}
	if !redFields["env.FAKE_API_KEY"] || !redFields["env.AGENTTEAMS_WORKER_NAME"] {
		t.Fatalf("redacted_fields=%v, want the env keys named", agent["redacted_fields"])
	}

	tmpl := exts[1].(map[string]interface{})
	if tmpl["source"] != "template" {
		t.Fatalf("second extension source=%v, want template", tmpl["source"])
	}
	tmplServers := tmpl["mcp_servers"].([]interface{})
	if len(tmplServers) != 1 {
		t.Fatalf("template mcp_servers=%v, want 1", tmpl["mcp_servers"])
	}

	models := view["models"].([]interface{})
	if len(models) != 2 {
		t.Fatalf("models=%v, want 2 entries", view["models"])
	}
	m0 := models[0].(map[string]interface{})
	if m0["provider"] != "local" || m0["model"] != "local-model-1" {
		t.Fatalf("first model entry=%v", m0)
	}
	m1 := models[1].(map[string]interface{})
	if m1["provider"] != "openai" || m1["model"] != "gpt-fake-1" {
		t.Fatalf("second model entry=%v", m1)
	}
	m1red := m1["redacted_fields"].([]interface{})
	if len(m1red) != 1 || m1red[0] != "apiKey" {
		t.Fatalf("openai redacted_fields=%v, want [apiKey]", m1["redacted_fields"])
	}

	skills := view["skills"].([]interface{})
	if len(skills) != 2 || skills[0] != "task-execution" || skills[1] != "team-collaboration" {
		t.Fatalf("skills=%v", view["skills"])
	}

	red := map[string]bool{}
	for _, r := range view["redacted"].([]interface{}) {
		red[r.(string)] = true
	}
	for _, want := range []string{
		"auth.json:content",
		"models.json:apiKey",
		"extensions/teamharness-pi:env.AGENTTEAMS_WORKER_NAME",
		"extensions/teamharness-pi:env.FAKE_API_KEY",
		"extensions/teamharness-pi:env.BAKED_KEY_NAME",
	} {
		if !red[want] {
			t.Fatalf("top-level redacted=%v, missing %q", view["redacted"], want)
		}
	}
}

// ---------------------------------------------------------------------------
// Gates
// ---------------------------------------------------------------------------

// TestPiDetail_Gates: table-driven gate discipline — uniform 503 in kube
// mode, 404 for an unknown worker (existence unprobed semantics), and 400
// for every non-pi runtime BEFORE any container access.
func TestPiDetail_Gates(t *testing.T) {
	cases := []struct {
		name     string
		kubeMode string
		workerCR bool   // whether the worker CR exists
		runtime  string // spec.runtime of the worker CR (ignored when workerCR is false)
		want     int
	}{
		{"kube mode uniform 503", "k8s", true, "pi", http.StatusServiceUnavailable},
		{"unknown worker 404", "embedded", false, "", http.StatusNotFound},
		{"qwenpaw worker 400", "embedded", true, "qwenpaw", http.StatusBadRequest},
		{"deepseek-harness worker 400", "embedded", true, "deepseek-harness", http.StatusBadRequest},
		{"openclaw worker 400", "embedded", true, "openclaw", http.StatusBadRequest},
		{"empty runtime 400", "embedded", true, "", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
				t.Fatal("container exec must not be reached by a gate")
				return "", "", 0, nil
			}}
			var objs []runtime.Object
			if tc.workerCR {
				w := checkpointWorker("daily-carol")
				w.Spec.Runtime = tc.runtime
				objs = append(objs, checkpointTeam("team-a", "daily-carol"), w)
			}
			h := newTestPiDetailHandler(t, tc.kubeMode, exec, objs...)
			rec := httptest.NewRecorder()
			h.List(rec, adminCaller(piDetailRequest("daily-carol")))
			if rec.Code != tc.want {
				t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.want)
			}
			if len(exec.commands) != 0 {
				t.Fatalf("container exec issued: %v", exec.commands)
			}
		})
	}
}

// TestPiDetail_NameValidation400: a malformed worker name is rejected
// before any lookup (same discipline as the other worker surfaces).
func TestPiDetail_NameValidation400(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
		t.Fatal("container exec must not be reached for a malformed name")
		return "", "", 0, nil
	}}
	h := newTestPiDetailHandler(t, "embedded", exec)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(piDetailRequest("Bad_Name!")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
	if len(exec.commands) != 0 {
		t.Fatalf("container exec issued: %v", exec.commands)
	}
}

// ---------------------------------------------------------------------------
// Exec failures
// ---------------------------------------------------------------------------

// TestPiDetail_ExecError_502: a stale CR without a running container
// surfaces as an exec error and answers 502 (mirrors the dsh-plugin
// inventory discipline).
func TestPiDetail_ExecError_502(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
		return "", "", 0, errors.New("container not running")
	}}
	h := newTestPiDetailHandler(t, "embedded", exec, piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(piDetailRequest("daily-carol")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
	}
}

// TestPiDetail_ExitNonZero_502: the readout script always exits 0; a
// non-zero exit means the container shell itself failed, which is
// reported as 502 rather than guessed as an empty view.
func TestPiDetail_ExitNonZero_502(t *testing.T) {
	exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
		return "partial readout", "", 1, nil
	}}
	h := newTestPiDetailHandler(t, "embedded", exec, piTeamWithWorkers("team-a", "daily-carol")...)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(piDetailRequest("daily-carol")))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d body=%s, want 502", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Empty inventory
// ---------------------------------------------------------------------------

// TestPiDetail_EmptyReadout_EmptyInventory: a pi worker whose agent
// directory is not initialized yet (no extensions, no models.json, no
// skills, no auth.json) reads back as an honest empty inventory, not an
// error.
func TestPiDetail_EmptyReadout_EmptyInventory(t *testing.T) {
	const emptyReadout = `===AGENTDIR===
/root/agentteams-fs/agents/fresh-worker/.pi
===MODELS===

===AUTH===
absent
===SKILLS===
`
	exec := &fakeExecBackend{fileWrites: map[string]string{}, respond: func(cmd []string) (string, string, int, error) {
		return emptyReadout, "", 0, nil
	}}
	h := newTestPiDetailHandler(t, "embedded", exec, piTeamWithWorkers("team-a", "fresh-worker")...)
	rec := httptest.NewRecorder()
	h.List(rec, adminCaller(piDetailRequest("fresh-worker")))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := decodeJSON(t, rec.Body.String())
	if view["auth_present"] != false {
		t.Fatalf("auth_present=%v, want false", view["auth_present"])
	}
	if len(view["extensions"].([]interface{})) != 0 || len(view["models"].([]interface{})) != 0 ||
		len(view["skills"].([]interface{})) != 0 || len(view["redacted"].([]interface{})) != 0 {
		t.Fatalf("expected empty inventory, got %s", rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Redaction guarantees on the readout script itself
// ---------------------------------------------------------------------------

// TestPiDetail_ReadoutScript_RedactionGuarantees: the container script is
// read-only and never touches the credential store's content or executes
// any JS from the agent directory.
func TestPiDetail_ReadoutScript_RedactionGuarantees(t *testing.T) {
	script := piDetailReadoutScript()
	// auth.json appears exactly once, as an existence test — never as a
	// read target.
	if n := strings.Count(script, "auth.json"); n != 1 {
		t.Fatalf("auth.json must appear exactly once (the existence test), found %d times: %s", n, script)
	}
	if !strings.Contains(script, "[ -f \"$A/auth.json\" ]") {
		t.Fatalf("auth.json existence must be a test -f check: %s", script)
	}
	// No execution primitives at all.
	for _, forbidden := range []string{"eval", "node ", "sh -c", "source", ".pi/extensions/*/extension.js"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("readout script must not execute anything (%q found): %s", forbidden, script)
		}
	}
	// Every file read is bounded.
	if !strings.Contains(script, "head -c ") {
		t.Fatalf("file reads must be bounded with head -c: %s", script)
	}
	// The script always exits 0 on its own path (exit-nonzero = shell
	// failure = 502).
	if !strings.HasSuffix(strings.TrimSpace(script), "exit 0") {
		t.Fatalf("readout script must end with exit 0: %s", script)
	}
}
