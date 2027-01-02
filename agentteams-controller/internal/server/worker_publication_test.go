package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Use a disposable Docker Worker with a local model stub. Only the CR is fake.
func TestPublicationLive(t *testing.T) {
	name := os.Getenv("TEST_WORKER_API_NAME")
	if !strings.HasPrefix(name, "at-invoke-probe-") {
		t.Skip("requires disposable Worker")
	}
	t.Setenv("AGENTTEAMS_WORKER_API_DOMAIN", "localhost")
	member := &v1.Worker{}
	member.Name = name
	member.Namespace = "default"
	member.Status.Phase = "Running"
	k := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(member).Build()
	hg := gateway.NewHigressClient(gateway.Config{ConsoleURL: "http://127.0.0.1:8001", AdminUser: os.Getenv("AGENTTEAMS_ADMIN_USER"), AdminPassword: os.Getenv("AGENTTEAMS_ADMIN_PASSWORD")}, nil)
	p := workerPublisher{deps: ServerDeps{Namespace: "default", Client: k, Gateway: hg, KubeMode: "embedded"}}
	role := auth.RoleManager
	var state gateway.WorkerAPI
	change := func(action string) {
		method := "POST"
		if action == "" {
			method = "GET"
		}
		data, _ := json.Marshal(map[string]string{"action": action, "revision": state.Revision})
		r := httptest.NewRequest(method, "/api/v1/workers/"+name+"/publication", strings.NewReader(string(data)))
		r.SetPathValue("name", name)
		r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: role}))
		res := httptest.NewRecorder()
		p.ServeHTTP(res, r)
		state = gateway.WorkerAPI{}
		if res.Code != 200 {
			t.Fatalf("%s: %d %s", action, res.Code, res.Body.String())
		}
		if json.Unmarshal(res.Body.Bytes(), &state) != nil {
			t.Fatal("invalid response")
		}
		var actual v1.Worker
		if k.Get(context.Background(), client.ObjectKeyFromObject(member), &actual) != nil || (actual.Annotations[v1.WorkerAPIDomain] != "") != state.Enabled {
			t.Fatal("unexpected keepawake state")
		}
	}
	change("")
	if state.Enabled {
		t.Fatal("already active")
	}
	change("enable")
	defer func() { role = auth.RoleManager; change("disable") }()
	if state.APIKey != "" || !state.PendingKey {
		t.Fatal("Teamy must not receive credentials")
	}
	role = auth.RoleAdmin
	change("")
	if !state.PendingKey {
		t.Fatal("missing pending key")
	}
	change("replace")
	key := state.APIKey
	change("")
	if key == "" || state.APIKey != "" {
		t.Fatal("key lifecycle")
	}
	for i := 0; i < 25; i++ {
		r, _ := http.NewRequest("POST", "http://127.0.0.1:8080"+gateway.WorkerAPIPath, strings.NewReader(`{"model":"`+name+`","messages":[{"role":"user","content":"hello"}]}`))
		r.Host = state.Domain
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		res, err := (&http.Client{Timeout: 25 * time.Second}).Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			Choices []struct{ Message struct{ Content string } }
		}
		_ = json.NewDecoder(res.Body).Decode(&answer)
		res.Body.Close()
		if res.StatusCode == 200 && len(answer.Choices) == 1 && answer.Choices[0].Message.Content == "worker-api-ok" {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("did not receive Worker answer")
}

func TestPublicationRoles(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		for _, role := range []string{"", auth.RoleHuman, auth.RoleWorker, auth.RoleTeamLeader, auth.RoleManager, auth.RoleAdmin} {
			r := httptest.NewRequest(method, "/api/v1/workers/demo/publication", nil)
			if role != "" {
				r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{Role: role}))
			}
			res := httptest.NewRecorder()
			(&workerPublisher{}).ServeHTTP(res, r)
			expected := 403
			if role == auth.RoleAdmin || role == auth.RoleManager {
				expected = 503
			}
			if res.Code != expected || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s: %d", method, role, res.Code)
			}
		}
	}
}
