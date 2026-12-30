package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWorkerAPIKeys(t *testing.T) {
	var route map[string]any
	var consumers = map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/session/login" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "test"})
			return
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/routes/"):
			if route == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": route})
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/routes/"):
			route = nil
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/v1/consumers/"):
			delete(consumers, strings.TrimPrefix(r.URL.Path, "/v1/consumers/"))
		case r.URL.Path == "/v1/consumers":
			consumers[body["name"].(string)] = true
		case strings.HasPrefix(r.URL.Path, "/v1/routes"):
			route = body
			route["version"] = time.Now().String()
			if body["path"].(map[string]any)["matchType"] != "EQUAL" || body["domains"].([]any)[0] != "example.localhost" {
				t.Error("invalid scope")
			}
		}
	}))
	defer server.Close()
	c := NewHigressClient(Config{ConsoleURL: server.URL}, nil)
	ctx := context.Background()
	change := func(action, revision string) WorkerAPI {
		s, e := c.PublishWorkerAPI(ctx, "example", "example.localhost", "10.0.0.2", action, revision)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	a := change("enable", "")
	if !a.Enabled || len(a.Keys) != 1 || a.APIKey == "" {
		t.Fatal("enable")
	}
	if _, e := c.PublishWorkerAPI(ctx, "example", "example.localhost", "10.0.0.2", "rotate", ""); e != ErrAPIConflict {
		t.Fatal("stale revision")
	}
	b := change("rotate", a.Revision)
	if len(b.Keys) != 2 || b.APIKey == a.APIKey || len(consumers) != 2 {
		t.Fatal("overlap")
	}
	status, e := c.WorkerAPIStatus(ctx, "example", "example.localhost")
	if e != nil || status.APIKey != "" {
		t.Fatal("secret readback")
	}
	d := change("retire", b.Revision)
	if len(consumers) != 1 || d.Keys[0] != b.Keys[0] {
		t.Fatal("retire")
	}
	f := change("replace", d.Revision)
	if len(consumers) != 1 || f.APIKey == b.APIKey {
		t.Fatal("replace")
	}
	if change("disable", f.Revision).Enabled || route != nil || len(consumers) > 0 {
		t.Fatal("disable")
	}
}

// Explicitly opt in only on an isolated test Worker and disposable gateway domain.
func TestWorkerAPIHigress(t *testing.T) {
	name := os.Getenv("TEST_WORKER_API_NAME")
	if !strings.HasPrefix(name, "at-invoke-probe-") {
		t.Skip("requires local Higress and probe Worker")
	}
	domain := name + ".localhost"
	ctx := context.Background()
	ips, err := net.LookupIP(name)
	if err != nil {
		t.Fatal(err)
	}
	c := NewHigressClient(Config{ConsoleURL: "http://127.0.0.1:8001", AdminUser: os.Getenv("AGENTTEAMS_ADMIN_USER"), AdminPassword: os.Getenv("AGENTTEAMS_ADMIN_PASSWORD")}, nil)
	var state WorkerAPI
	change := func(action string) {
		next, e := c.PublishWorkerAPI(ctx, name, domain, ips[0].String(), action, state.Revision)
		if e != nil {
			t.Fatalf("%s %v", action, e)
		}
		state = next
		t.Log(action, len(state.Keys))
	}
	before, e := c.WorkerAPIStatus(ctx, name, domain)
	if e != nil || before.Enabled {
		t.Fatal("test domain in use")
	}
	defer func() {
		s, e := c.WorkerAPIStatus(ctx, name, domain)
		if e == nil && s.Enabled {
			state = s
			change("disable")
		}
	}()
	check := func(key string, code int) {
		for i := 0; i < 25; i++ {
			req, _ := http.NewRequest("POST", "http://127.0.0.1:8080"+WorkerAPIPath, strings.NewReader(`{"model":"`+name+`","messages":[{"role":"user","content":"Say hello"}]}`))
			req.Host = domain
			req.Header.Set("Content-Type", "application/json")
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			// A hostless default model route can reject a removed Worker key
			// with 401 instead of returning the no-route response.
			if resp.StatusCode == code || (code == 403 || code == 404) && resp.StatusCode == 401 {
				if code == 200 && !strings.Contains(string(body), "worker-api-ok") {
					t.Fatal("unexpected answer")
				}
				t.Log("gateway", resp.StatusCode)
				return
			}
			if i == 0 || i == 24 {
				t.Log("awaiting", code, "got", resp.StatusCode)
			}
			if resp.StatusCode == 502 && strings.Contains(string(body), "worker_error") {
				t.Fatal("adapter failed")
			}
			time.Sleep(time.Second)
		}
		t.Fatal("gateway did not converge")
	}
	change("enable")
	defer c.deleteDomain(ctx, domain)
	if err := c.RefreshWorkerAPI(ctx, name, name); err != nil {
		t.Fatal(err)
	}
	a := state.APIKey
	check("", 401)
	check(a, 200)
	if other := os.Getenv("TEST_WORKER_API_OTHER"); strings.HasPrefix(other, "at-invoke-probe-") && other != name {
		otherDomain := other + ".localhost"
		ip, err := WorkerListener(ctx, other, other)
		if err != nil {
			t.Fatal(err)
		}
		second, err := c.PublishWorkerAPI(ctx, other, otherDomain, ip, "enable", "")
		if err != nil {
			t.Fatal(err)
		}
		defer c.deleteDomain(ctx, otherDomain)
		defer c.PublishWorkerAPI(ctx, other, otherDomain, "", "disable", second.Revision)
		// Confirm a valid key for the other Worker cannot access the live route.
		check(second.APIKey, 403)
		check(a, 200)
	}
	change("rotate")
	b := state.APIKey
	check(b, 200)
	check(a, 200)
	change("retire")
	check(a, 403)
	check(b, 200)
	change("disable")
	if s, e := c.WorkerAPIStatus(ctx, name, domain); e != nil || s.Enabled {
		t.Fatal("dedicated route was not removed")
	}
	check(b, 404)
}
