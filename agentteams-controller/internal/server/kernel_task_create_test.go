package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func kernelTaskCreateTestServer(t *testing.T, upstream string, identity *authpkg.CallerIdentity, deps ServerDeps) *HTTPServer {
	t.Helper()
	cl, err := taskforge.NewClient(upstream, e2eClaimsSecret)
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(
		&internalStaticAuth{token: "public-token", id: identity},
		authpkg.NewCREnricher(k8s, "default"),
		authpkg.NewAuthorizer(),
		k8s,
		"default",
	)
	deps.Client = k8s
	deps.Namespace = "default"
	deps.AuthMw = mw
	if deps.OSS == nil {
		deps.OSS = &mcLikeOSS{Memory: ossfake.NewMemory()}
	}
	if deps.TaskForgeGateway == nil {
		deps.TaskForgeGateway = taskforge.NewGateway(cl)
	}
	if deps.TaskForgeClaimsAudience == "" {
		deps.TaskForgeClaimsAudience = "agentteams-service"
	}
	return NewHTTPServer(":0", deps)
}

func kernelTaskCreateUpstream(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(upstream.Close)
	return upstream
}

func TestKernelTaskCreateRouteForwardsCallerClaims(t *testing.T) {
	var gotPath, gotActorType, gotActor, gotTeam, gotIdem, gotIfMatch string
	var gotBody map[string]any
	var createCalls atomic.Int32
	upstream := kernelTaskCreateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/internal/v1/tasks" {
			http.NotFound(w, r)
			return
		}
		createCalls.Add(1)
		gotPath = r.URL.Path
		gotActorType = r.Header.Get("X-Atf-Actor-Type")
		gotActor = r.Header.Get("X-Atf-Actor")
		gotTeam = r.Header.Get("X-Atf-Team")
		gotIdem = r.Header.Get("Idempotency-Key")
		gotIfMatch = r.Header.Get("If-Match")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "tx", "project_uid": "p1", "title": "do it", "status": "planned", "version": 1,
		})
	})

	srv := kernelTaskCreateTestServer(t, upstream.URL, &authpkg.CallerIdentity{
		Role: authpkg.RoleTeamLeader, Username: "lead", WorkerName: "lead", Team: "team-a",
	}, ServerDeps{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{
		"id":"tx","project_uid":"p1","title":"do it","description":"spec",
		"task_kind":"execution","parent_task_id":"main","decision_class":"r3","assignee_id":"w1"
	}`))
	req.Header.Set("Authorization", "Bearer public-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "kernel-create:tx")
	req.Header.Set("If-Match", "7")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("kernel create = %d %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/internal/v1/tasks" || createCalls.Load() != 1 {
		t.Fatalf("upstream path=%q creates=%d", gotPath, createCalls.Load())
	}
	if gotActorType != string(taskforge.ActorLeader) || gotActor != "lead" || gotTeam != "team-a" {
		t.Fatalf("forwarded claims = actor_type:%q actor:%q team:%q", gotActorType, gotActor, gotTeam)
	}
	if gotIdem != "kernel-create:tx" || gotIfMatch != "7" {
		t.Fatalf("idempotency/if-match = %q/%q", gotIdem, gotIfMatch)
	}
	if gotBody["id"] != "tx" || gotBody["project_uid"] != "p1" || gotBody["task_kind"] != "execution" {
		t.Fatalf("forwarded body = %#v", gotBody)
	}
	var row map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &row); err != nil {
		t.Fatalf("response decode: %v", err)
	}
	if row["id"] != "tx" || row["version"] != float64(1) {
		t.Fatalf("service row = %#v", row)
	}
	if _, wrapped := row["sourceEventId"]; wrapped {
		t.Fatalf("kernel create must not return the protocol receipt envelope: %#v", row)
	}
}

func TestKernelTaskCreateRouteRoleGate(t *testing.T) {
	cases := []struct {
		name string
		role string
		want int
	}{
		{name: "admin", role: authpkg.RoleAdmin, want: http.StatusCreated},
		{name: "manager", role: authpkg.RoleManager, want: http.StatusCreated},
		{name: "team leader", role: authpkg.RoleTeamLeader, want: http.StatusCreated},
		{name: "human", role: authpkg.RoleHuman, want: http.StatusForbidden},
		{name: "worker", role: authpkg.RoleWorker, want: http.StatusForbidden},
		{name: "external", role: "external-agent", want: http.StatusForbidden},
		{name: "unknown", role: "guest", want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var createCalls atomic.Int32
			upstream := kernelTaskCreateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/healthz" {
					_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/tasks" {
					createCalls.Add(1)
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "role-task", "status": "planned", "version": 1})
					return
				}
				http.NotFound(w, r)
			})
			srv := kernelTaskCreateTestServer(t, upstream.URL, &authpkg.CallerIdentity{
				Role: tc.role, Username: "u", WorkerName: "u", Team: "team-a",
			}, ServerDeps{})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{"id":"role-task","project_uid":"p1","title":"t"}`))
			req.Header.Set("Authorization", "Bearer public-token")
			rec := httptest.NewRecorder()
			srv.Mux.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			wantCalls := int32(0)
			if tc.want == http.StatusCreated {
				wantCalls = 1
			}
			if createCalls.Load() != wantCalls {
				t.Fatalf("upstream create calls = %d, want %d", createCalls.Load(), wantCalls)
			}
		})
	}

	t.Run("unauthenticated", func(t *testing.T) {
		var createCalls atomic.Int32
		upstream := kernelTaskCreateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/healthz" {
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/tasks" {
				createCalls.Add(1)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "unauth"})
		})
		srv := kernelTaskCreateTestServer(t, upstream.URL, &authpkg.CallerIdentity{
			Role: authpkg.RoleTeamLeader, Username: "lead", WorkerName: "lead", Team: "team-a",
		}, ServerDeps{})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{"id":"unauth","title":"t"}`))
		rec := httptest.NewRecorder()
		srv.Mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
		}
		if createCalls.Load() != 0 {
			t.Fatalf("unauthenticated request reached upstream %d times", createCalls.Load())
		}
	})
}

func TestKernelTaskCreateRoutePassesServiceConflict(t *testing.T) {
	upstream := kernelTaskCreateUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/tasks" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "conflict", "message": "duplicate task id"},
			})
			return
		}
		http.NotFound(w, r)
	})
	srv := kernelTaskCreateTestServer(t, upstream.URL, &authpkg.CallerIdentity{
		Role: authpkg.RoleTeamLeader, Username: "lead", WorkerName: "lead", Team: "team-a",
	}, ServerDeps{})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{"id":"dup","project_uid":"p1","title":"t"}`))
	req.Header.Set("Authorization", "Bearer public-token")
	req.Header.Set("Idempotency-Key", "kernel-create:dup")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"conflict"`) {
		t.Fatalf("conflict body was not passed through: %s", rec.Body.String())
	}
}

func TestKernelTaskCreateRouteWithR1Backend(t *testing.T) {
	svc := newFakeR1Service(t)
	cl, err := taskforge.NewClient(svc.URL(), e2eClaimsSecret)
	if err != nil {
		t.Fatalf("taskforge.NewClient: %v", err)
	}
	store := ossfake.NewMemory()
	sc := &mcLikeOSS{Memory: store}
	backend, err := NewTaskStateBackend(" R1 ", sc, &R1Dependencies{
		Client: cl, Audience: "agentteams-service",
	})
	if err != nil {
		t.Fatalf("NewTaskStateBackend: %v", err)
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).Build()
	mw := authpkg.NewMiddleware(
		&internalStaticAuth{token: "public-token", id: &authpkg.CallerIdentity{
			Role: authpkg.RoleTeamLeader, Username: "lead", WorkerName: "lead", Team: "team-a",
		}},
		authpkg.NewCREnricher(k8s, "default"),
		authpkg.NewAuthorizer(),
		k8s,
		"default",
	)
	srv := NewHTTPServer(":0", ServerDeps{
		Client: k8s, Namespace: "default", OSS: sc, AuthMw: mw,
		TaskForgeGateway: taskforge.NewGateway(cl), TaskForgeClaimsAudience: "agentteams-service",
		TaskStateBackend: backend, TaskStateBackendIsR1: TaskStateBackendNameIsR1(" R1 "),
		TaskForgeRoutesCutover: true,
	})

	// The R1 stack keeps POST /api/v1/tasks on the protocol CreateTask
	// handler. The kernel adapter's service-native body must still be
	// rejected there (unknown fields) and must not create a service row.
	protoReq := httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(`{"id":"proto","project_uid":"p1","title":"t","description":"d"}`))
	protoReq.Header.Set("Authorization", "Bearer public-token")
	protoReq.Header.Set("Content-Type", "application/json")
	protoRec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(protoRec, protoReq)
	if protoRec.Code != http.StatusBadRequest {
		t.Fatalf("protocol create with kernel body = %d %s, want 400", protoRec.Code, protoRec.Body.String())
	}
	if svc.exists("proto") {
		t.Fatal("protocol create accepted the kernel adapter body")
	}

	// A protocol-shaped body without the Matrix provenance headers still
	// fails closed on the protocol CreateTask handler: the provenance gate
	// was not weakened by adding the kernel lane.
	protoBodyReq := httptest.NewRequest(http.MethodPost, "/api/v1/tasks", strings.NewReader(`{"title":"t","leader":"lead"}`))
	protoBodyReq.Header.Set("Authorization", "Bearer public-token")
	protoBodyReq.Header.Set("Content-Type", "application/json")
	protoBodyRec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(protoBodyRec, protoBodyReq)
	if protoBodyRec.Code != http.StatusBadRequest || !strings.Contains(protoBodyRec.Body.String(), "original conversation context unavailable") {
		t.Fatalf("protocol create without provenance = %d %s", protoBodyRec.Code, protoBodyRec.Body.String())
	}

	// The dedicated lane creates the service row.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{"id":"kernel-task","project_uid":"p1","title":"kernel work","description":"spec","task_kind":"execution"}`))
	req.Header.Set("Authorization", "Bearer public-token")
	req.Header.Set("Idempotency-Key", "kernel-create:kernel-task")
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("R1 kernel create = %d %s", rec.Code, rec.Body.String())
	}
	if !svc.exists("kernel-task") || svc.statusOf("kernel-task") != "planned" {
		t.Fatalf("R1 service row exists=%v status=%q", svc.exists("kernel-task"), svc.statusOf("kernel-task"))
	}

	// Duplicate create is a service 409 and is passed through unchanged.
	dup := httptest.NewRequest(http.MethodPost, "/api/v1/taskforge/kernel/tasks", strings.NewReader(`{"id":"kernel-task","project_uid":"p1","title":"kernel work","description":"spec","task_kind":"execution"}`))
	dup.Header.Set("Authorization", "Bearer public-token")
	dupRec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(dupRec, dup)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate R1 kernel create = %d %s, want 409", dupRec.Code, dupRec.Body.String())
	}
}
