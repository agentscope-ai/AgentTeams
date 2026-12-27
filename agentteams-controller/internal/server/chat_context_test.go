package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type contextTransport func(*http.Request) (*http.Response, error)

func (f contextTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestChatContext(t *testing.T) {
	admin := auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@a:test"}
	scoped := auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: admin.MatrixUserID, AccessibleWorkers: []string{"alice"}, HumanPermissionLevel: 3}
	team := auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: admin.MatrixUserID, Teams: []string{"dev"}, HumanPermissionLevel: 2}
	alice := checkpointWorker("alice")
	alice.Status.MatrixUserID = "@bot:test"
	alice.Spec.WorkerName = "alice-runtime"
	manager := &v1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}, Status: v1.ManagerStatus{MatrixUserID: "@manager:test"}}
	qwen := &v1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "qwen", Namespace: "default"}, Spec: v1.ManagerSpec{Runtime: "qwenpaw"}, Status: v1.ManagerStatus{MatrixUserID: "@qwen:test"}}
	c := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithObjects(alice, manager, qwen, checkpointTeam("dev", "alice")).Build()
	for _, tc := range []struct {
		name, action, id, member string
		user                     auth.CallerIdentity
		want                     int
		upstream, expect         string
	}{
		{"manager QwenPaw", "", "@qwen:test", "join", admin, 200, "ready", "ready"},
		{"manager", "", "@manager:test", "join", admin, 200, "ready", "ready"},
		{"team", "compact", "@bot:test", "join", team, 200, "queued", "queued"},
		{"cancel", "cancel", "@bot:test", "join", admin, 200, "busy", "busy"},
		{"l3 read", "", "@bot:test", "join", scoped, 200, "ready", `"read_only":true`},
		{"l3 write", "compact", "@bot:test", "join", scoped, 403, "", ""},
		{"team manager", "compact", "@manager:test", "join", team, 404, "", ""},
		{"invite", "", "@bot:test", "invite", admin, 403, "", ""},
		{"spoofed agent", "", "@alice:remote", "join", admin, 404, "", ""},
		{"service account", "", "@bot:test", "join", auth.CallerIdentity{Role: auth.RoleAdmin}, 403, "", ""},
		{"invalid result", "", "@bot:test", "join", admin, 502, "secret", ""},
		{"absent support", "", "@bot:test", "join", admin, 200, "404", "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newChatContextHandler(ServerDeps{Client: c, Namespace: "default", KubeMode: "embedded", ContainerPrefix: "local-worker-", ResourcePrefix: "local-"})
			h.members = func(_ context.Context, room, token string) ([]matrix.RoomMember, error) {
				if room != "!r:test" || token != "human" {
					t.Fatal(room)
				}
				return []matrix.RoomMember{{UserID: admin.MatrixUserID, Membership: "join"}, {UserID: tc.id, Membership: tc.member}}, nil
			}
			h.token = func(ctx context.Context, kind, name string) (string, error) {
				if kind == "worker" && name != "alice" {
					t.Fatal("credential lookup requires the CR name")
				}
				return "agent-token", nil
			}
			called := false
			h.http.Transport = contextTransport(func(req *http.Request) (*http.Response, error) {
				called = true
				wantHost := "local-worker-alice-runtime:8088"
				if tc.id == "@manager:test" {
					wantHost = "local-manager:8088"
				} else if tc.id == "@qwen:test" {
					wantHost = "local-manager-qwen:18799"
				}
				if req.Host != wantHost || req.Header.Get("Authorization") != "Bearer 150d0a5dd51f2ef7064ec4c74924f3df572603704a303accbc208a45551f4698" {
					t.Errorf("incorrect target or authorization %s", req.Host)
				}
				if tc.action == "" {
					if req.URL.Query().Get("room_id") != "!r:test" || len(req.URL.Query()) != 1 {
						t.Error(req.URL)
					}
				} else {
					b, _ := io.ReadAll(req.Body)
					if string(b) != `{"room_id":"!r:test"}` || req.URL.Path != "/api/v1/chat/context/"+tc.action {
						t.Error(string(b), req.URL)
					}
				}
				status := 200
				if tc.upstream == "404" {
					status = 404
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(`{"status":"` + tc.upstream + `","used_tokens":51,"window_tokens":100,"extra":"secret"}`))}, nil
			})
			r := httptest.NewRequest("GET", "/api/v1/chat/context?room_id=!r:test&agent_id="+tc.id, nil)
			if tc.action != "" {
				r = httptest.NewRequest("POST", "/api/v1/chat/context/"+tc.action, strings.NewReader(`{"room_id":"!r:test","agent_id":"`+tc.id+`"}`))
			}
			r.Header.Set("Authorization", "Bearer human")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &tc.user)))
			if w.Code != tc.want || called != (tc.upstream != "") || !strings.Contains(w.Body.String(), tc.expect) || strings.Contains(w.Body.String(), "secret") {
				t.Errorf("got %d %s called %v", w.Code, w.Body.String(), called)
			}
		})
	}
}

func TestChatContextSleepingWorker(t *testing.T) {
	worker := checkpointWorker("alice")
	worker.Status.MatrixUserID = "@bot:test"
	worker.Status.Phase = "Sleeping"
	c := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithObjects(worker).Build()
	for _, mode := range []string{"embedded", "incluster"} {
		t.Run(mode, func(t *testing.T) {
			h := newChatContextHandler(ServerDeps{Client: c, Namespace: "default", KubeMode: mode, ContainerPrefix: "worker-"})
			h.members = func(context.Context, string, string) ([]matrix.RoomMember, error) {
				return []matrix.RoomMember{{UserID: "@a:test", Membership: "join"}, {UserID: "@bot:test", Membership: "join"}}, nil
			}
			h.token = func(context.Context, string, string) (string, error) {
				t.Fatal("sleeping agent should not need credentials")
				return "", nil
			}
			admin := auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@a:test"}
			for _, tc := range []struct {
				user auth.CallerIdentity
				want int
			}{
				{admin, 200},
				{auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: "@a:test", HumanPermissionLevel: 3, AccessibleWorkers: []string{"alice"}}, 200},
				{auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: "@a:test", HumanPermissionLevel: 3, AccessibleWorkers: []string{"other"}}, 404},
			} {
				user := tc.user
				r := httptest.NewRequest("GET", "/api/v1/chat/context?room_id=!r:test&agent_id=@bot:test", nil)
				r.Header.Set("Authorization", "Bearer human")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &user)))
				if w.Code != tc.want || strings.Contains(w.Body.String(), `"status":"unavailable"`) != (tc.want == 200) ||
					strings.Contains(w.Body.String(), `"read_only":true`) != (tc.want == 200 && user.Role == auth.RoleHuman) {
					t.Errorf("got %d %s", w.Code, w.Body.String())
				}
			}
			r := httptest.NewRequest("POST", "/api/v1/chat/context/compact", strings.NewReader(`{"room_id":"!r:test","agent_id":"@bot:test"}`))
			r.Header.Set("Authorization", "Bearer human")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &admin)))
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("compact returned %d, want 503", w.Code)
			}
		})
	}
}

func TestChatContextPod(t *testing.T) {
	scheme := newProjectTestScheme(t)
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	w := checkpointWorker("alice")
	w.Status.MatrixUserID = "@bot:test"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker-alice", Namespace: "default"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.42"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, pod).Build()
	h := newChatContextHandler(ServerDeps{Client: c, Namespace: "default", KubeMode: "incluster", ContainerPrefix: "worker-"})
	a, err := h.resolve(context.Background(), &auth.CallerIdentity{Role: auth.RoleAdmin}, w.Status.MatrixUserID)
	if err != nil || a.host != pod.Status.PodIP {
		t.Fatalf("unexpected target %+v %v", a, err)
	}
	pod.Status.Phase = corev1.PodPending
	if err := c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := h.resolve(context.Background(), &auth.CallerIdentity{Role: auth.RoleAdmin}, w.Status.MatrixUserID); err == nil {
		t.Fatal("routed to pending pod")
	}
}

func TestRoomUsageChecksMembershipBeforeSnapshot(t *testing.T) {
	caller := &auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@a:test"}
	for _, tc := range []struct {
		membership string
		want       int
	}{{"invite", 403}, {"leave", 403}, {"join", 404}} {
		h := &chatContextHandler{members: func(_ context.Context, room, token string) ([]matrix.RoomMember, error) {
			if room != "!missing:test" || token != "human" {
				t.Fatal("unexpected membership lookup")
			}
			return []matrix.RoomMember{{UserID: caller.MatrixUserID, Membership: tc.membership}}, nil
		}}
		r := httptest.NewRequest("GET", "/?room_id=!missing:test", nil)
		r.Header.Set("Authorization", "Bearer human")
		w := httptest.NewRecorder()
		h.roomUsage(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), caller)))
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.membership, w.Code, tc.want)
		}
	}
}
