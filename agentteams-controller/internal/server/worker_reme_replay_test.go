package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// replayService fakes the service internal ReMe surface
// (GET/POST /internal/v1/reme/agents/...).
type replayService struct {
	mu      sync.Mutex
	agent   *ReMeAgentView // nil = 404
	status  int            // nonzero overrides the GET status code
	posts   []string
	headers map[string]string
	url     string
}

func (s *replayService) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/reme/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.headers = map[string]string{
			"Authorization":  r.Header.Get("Authorization"),
			"X-AT-Timestamp": r.Header.Get("X-AT-Timestamp"),
		}
		if s.status != 0 {
			w.WriteHeader(s.status)
			return
		}
		if s.agent == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(s.agent)
	})
	mux.HandleFunc("POST /internal/v1/reme/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.posts = append(s.posts, "/internal/v1/reme/agents/"+r.PathValue("id"))
		json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
	})
	mux.HandleFunc("POST /internal/v1/reme/agents/{id}/activate", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.posts = append(s.posts, "/internal/v1/reme/agents/"+r.PathValue("id")+"/activate")
		json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
	})
	return mux
}

func newReplayer(svc *replayService, store *ossfake.Memory, autoProvision bool) *ReMeReplayer {
	r := NewReMeReplayer(svc.url, "test-token", store, autoProvision, nil)
	return r
}

func (s *replayService) setURL(u string) { s.url = u }

func (s *replayService) postsCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.posts...)
}

func readPatchEntries(t *testing.T, store *ossfake.Memory, worker string) []map[string]any {
	t.Helper()
	raw, err := store.GetObject(context.Background(), "agents/"+worker+"/runtime/dsh/profile-patch.yml")
	if err != nil {
		t.Fatalf("profile-patch object missing: %v", err)
	}
	entries := []map[string]any{}
	if err := yaml.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("bad patch yaml: %v\n%s", err, raw)
	}
	return entries
}

func TestEnsureWiringRunningAgentWritesPatch(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "QwenPaw002", Endpoint: "/internal/v1/reme/QwenPaw002",
		AuthToken: "tok-123", Status: "running",
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, false)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	entries := readPatchEntries(t, store, "QwenPaw002")
	if len(entries) != 1 || entries[0]["id"] != "reme-memory" {
		t.Fatalf("entries = %v", entries)
	}
	cfg := entries[0]["config"].(map[string]any)
	if cfg["endpoint"] != base.URL+"/internal/v1/reme/QwenPaw002" {
		t.Fatalf("endpoint = %v", cfg["endpoint"])
	}
	if cfg["authToken"] != "tok-123" {
		t.Fatalf("authToken = %v", cfg["authToken"])
	}
	if len(svc.postsCopy()) != 0 {
		t.Fatalf("unexpected posts: %v", svc.postsCopy())
	}
	if got := svc.headers["Authorization"]; got != "Bearer test-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if svc.headers["X-AT-Timestamp"] == "" {
		t.Fatal("X-AT-Timestamp missing")
	}
}

func TestEnsureWiringProvisionedAgentActivates(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "QwenPaw002", Endpoint: "/internal/v1/reme/QwenPaw002",
		AuthToken: "tok-123", Status: "provisioned",
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, false)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	posts := svc.postsCopy()
	if len(posts) != 1 || posts[0] != "/internal/v1/reme/agents/QwenPaw002/activate" {
		t.Fatalf("posts = %v", posts)
	}
	_ = readPatchEntries(t, store, "QwenPaw002") // present
}

func TestEnsureWiringNotFoundWithoutAutoProvisionIsNoop(t *testing.T) {
	svc := &replayService{} // agent == nil → 404
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, false)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	if len(svc.postsCopy()) != 0 {
		t.Fatalf("unexpected posts: %v", svc.postsCopy())
	}
	raw, err := store.GetObject(context.Background(), "agents/QwenPaw002/runtime/dsh/profile-patch.yml")
	if !os.IsNotExist(err) {
		t.Fatalf("object should not exist: raw=%v err=%v", raw, err)
	}
}

func TestEnsureWiringAutoProvision(t *testing.T) {
	svc := &replayService{} // agent == nil → first GET 404s
	// Model "the service-side row appears after the provision POST" by
	// flipping the agent view on the first GET that follows a recorded
	// provision POST.
	origHandler := svc.handler()
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && len(svc.postsCopy()) > 0 {
			svc.mu.Lock()
			if svc.agent == nil {
				svc.agent = &ReMeAgentView{
					AgentID: "QwenPaw002", Endpoint: "/internal/v1/reme/QwenPaw002",
					AuthToken: "tok-new", Status: "provisioned",
				}
			}
			svc.mu.Unlock()
		}
		origHandler.ServeHTTP(w, req)
	}))
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, true)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	posts := svc.postsCopy()
	want := []string{"/internal/v1/reme/agents/QwenPaw002", "/internal/v1/reme/agents/QwenPaw002/activate"}
	if len(posts) != len(want) {
		t.Fatalf("posts = %v, want %v", posts, want)
	}
	for i := range want {
		if posts[i] != want[i] {
			t.Fatalf("posts[%d] = %q, want %q", i, posts[i], want[i])
		}
	}
	entries := readPatchEntries(t, store, "QwenPaw002")
	cfg := entries[0]["config"].(map[string]any)
	if cfg["authToken"] != "tok-new" {
		t.Fatalf("authToken = %v", cfg["authToken"])
	}
}

func TestEnsureWiringMergesExistingEntry(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "QwenPaw002", Endpoint: "/internal/v1/reme/QwenPaw002",
		AuthToken: "tok-123", Status: "running",
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	existing := []map[string]any{{"id": "other-plugin", "config": map[string]any{"k": "v"}}}
	raw, _ := yaml.Marshal(existing)
	if err := store.PutObject(context.Background(), "agents/QwenPaw002/runtime/dsh/profile-patch.yml", raw); err != nil {
		t.Fatal(err)
	}
	r := newReplayer(svc, store, false)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	entries := readPatchEntries(t, store, "QwenPaw002")
	if len(entries) != 2 {
		t.Fatalf("entries = %v, want 2 (existing + reme-memory)", entries)
	}
	ids := map[string]bool{}
	for _, e := range entries {
		ids[e["id"].(string)] = true
	}
	if !ids["other-plugin"] || !ids["reme-memory"] {
		t.Fatalf("ids = %v", ids)
	}
}

func TestEnsureWiringNonDSHRuntimeSkips(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "QwenPaw002", Endpoint: "/internal/v1/reme/QwenPaw002",
		AuthToken: "tok-123", Status: "running",
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, true)
	for _, runtime := range []string{"qwenpaw", "openclaw", ""} {
		if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", runtime); err != nil {
			t.Fatalf("runtime %q: %v", runtime, err)
		}
	}
	if len(svc.postsCopy()) != 0 {
		t.Fatalf("unexpected posts: %v", svc.postsCopy())
	}
}

func TestEnsureWiringServiceError(t *testing.T) {
	svc := &replayService{status: http.StatusInternalServerError}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, false)
	if _, err := r.EnsureWiring(context.Background(), "QwenPaw002", "deepseek-harness"); err == nil {
		t.Fatal("want error on service 500, got nil")
	}
	raw, err := store.GetObject(context.Background(), "agents/QwenPaw002/runtime/dsh/profile-patch.yml")
	if !os.IsNotExist(err) {
		t.Fatalf("no write expected on failure: raw=%v", raw)
	}
}


func TestEnsureWiringPiReturnsWiringWithoutPatch(t *testing.T) {
	svc := &replayService{agent: &ReMeAgentView{
		AgentID: "pi-lab-w1", Endpoint: "/internal/v1/reme/pi-lab-w1",
		AuthToken: "tok-pi", Status: "running",
	}}
	base := httptest.NewServer(svc.handler())
	defer base.Close()
	svc.setURL(base.URL)

	store := ossfake.NewMemory()
	r := newReplayer(svc, store, false)
	wiring, err := r.EnsureWiring(context.Background(), "pi-lab-w1", "pi")
	if err != nil {
		t.Fatalf("EnsureWiring: %v", err)
	}
	if wiring == nil || wiring.Endpoint != base.URL+"/internal/v1/reme/pi-lab-w1" || wiring.AuthToken != "tok-pi" {
		t.Fatalf("wiring = %+v", wiring)
	}
	if _, err := store.GetObject(context.Background(), "agents/pi-lab-w1/runtime/dsh/profile-patch.yml"); !os.IsNotExist(err) {
		t.Fatalf("Pi must not write a DSH profile-patch object (%v)", err)
	}
	if len(svc.postsCopy()) != 0 {
		t.Fatalf("unexpected posts: %v", svc.postsCopy())
	}
}

func TestApplyPiReMeWiringUpsertsMCPServer(t *testing.T) {
	worker := &v1beta1.Worker{Spec: v1beta1.WorkerSpec{Runtime: "pi", McpServers: []v1beta1.MCPServer{
		{Name: "docs", URL: "https://mcp.example.com/mcp"},
		{Name: "reme", URL: "http://old-poc:2334/mcp", Transport: "http"},
	}}}
	wiring := &ReMeWiring{Endpoint: "http://svc:18080/internal/v1/reme/pi-lab-w1", AuthToken: "tok-pi"}
	if !ApplyPiReMeWiring(worker, wiring) {
		t.Fatal("ApplyPiReMeWiring returned false")
	}
	if len(worker.Spec.McpServers) != 2 {
		t.Fatalf("servers = %+v", worker.Spec.McpServers)
	}
	reme := worker.Spec.McpServers[1]
	if reme.URL != wiring.Endpoint+"/mcp" || reme.Transport != "http" ||
		reme.Headers["Authorization"] != "Bearer tok-pi" {
		t.Fatalf("reme entry = %+v", reme)
	}
	// A non-Pi worker is untouched.
	qp := &v1beta1.Worker{Spec: v1beta1.WorkerSpec{Runtime: "qwenpaw"}}
	if ApplyPiReMeWiring(qp, wiring) || len(qp.Spec.McpServers) != 0 {
		t.Fatalf("non-Pi worker must stay untouched: %+v", qp.Spec.McpServers)
	}
}
