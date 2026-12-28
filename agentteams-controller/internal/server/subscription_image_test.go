package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func subscriptionRegistry(cfg backend.DockerConfig) *backend.Registry {
	return backend.NewRegistry([]backend.WorkerBackend{backend.NewDockerBackend(cfg, "")})
}

func TestSubscriptionImagePrerequisites(t *testing.T) {
	for _, tc := range []struct {
		runtime, setting string
		manager          bool
	}{
		{"qwenpaw-chatgpt", "AGENTTEAMS_QWENPAW_CHATGPT_IMAGE", false},
		{"deepseek-harness-chatgpt", "AGENTTEAMS_DEEPSEEK_CHATGPT_IMAGE", false},
		{"qoder-subscription", "AGENTTEAMS_QODER_SUBSCRIPTION_IMAGE", false},
		{"antigravity", "AGENTTEAMS_ANTIGRAVITY_IMAGE", false},
		{"codex-chatgpt", "AGENTTEAMS_CODEX_WORKER_IMAGE", false},
		{"antigravity", "AGENTTEAMS_ANTIGRAVITY_IMAGE", true},
		{"codex-chatgpt", "AGENTTEAMS_CODEX_WORKER_IMAGE", true},
	} {
		role := "worker"
		if tc.manager {
			role = "manager"
		}
		t.Run(role+"/"+tc.runtime, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
			h := NewResourceHandler(c, "default", subscriptionRegistry(backend.DockerConfig{}), "", nil)
			create, update := h.CreateWorker, h.UpdateWorker
			member := client.Object(&v1.Worker{})
			if tc.manager {
				create, update = h.CreateManager, h.UpdateManager
				member = &v1.Manager{}
			}
			call := func(handler http.HandlerFunc, method, body string, want int) string {
				t.Helper()
				r := httptest.NewRequest(method, "/", strings.NewReader(body))
				r.SetPathValue("name", "member")
				rec := httptest.NewRecorder()
				handler(rec, r)
				if rec.Code != want {
					t.Fatalf("got %d want %d: %s", rec.Code, want, rec.Body)
				}
				return rec.Body.String()
			}
			key := client.ObjectKey{Namespace: "default", Name: "member"}
			harness, service := v1.RuntimeFields(tc.runtime)
			fields := `"runtime":"` + harness + `","subscription":"` + service + `"`
			body := `{"name":"member",` + fields + `}`
			if msg := call(create, "POST", body, 409); !strings.Contains(msg, tc.setting) {
				t.Fatal(msg)
			}
			if err := c.Get(context.Background(), key, member); !apierrors.IsNotFound(err) {
				t.Fatalf("unexpected member: %v", err)
			}
			call(create, "POST", `{"name":"member","runtime":"codex","model":"old"}`, 201)
			if err := c.Get(context.Background(), key, member); err != nil {
				t.Fatal(err)
			}
			rv := member.GetResourceVersion()
			call(update, "PUT", `{`+fields+`}`, 409)
			if err := c.Get(context.Background(), key, member); err != nil || member.GetResourceVersion() != rv {
				t.Fatalf("rejected switch changed member: %v", err)
			}
		})
	}
}

func TestSubscriptionImageChange(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
	h := NewResourceHandler(c, "default", subscriptionRegistry(backend.DockerConfig{QwenChatGPTImage: "operator/qw:1"}), "", nil)
	h.defaultWorkerRuntime = backend.RuntimeQwenChatGPT
	call := func(method, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/", strings.NewReader(body))
		req.SetPathValue("name", "dev")
		rec := httptest.NewRecorder()
		if method == "POST" {
			h.CreateWorker(rec, req)
		} else {
			h.UpdateWorker(rec, req)
		}
		if rec.Code != want {
			t.Fatalf("got %d want %d: %s", rec.Code, want, rec.Body)
		}
	}
	call("POST", `{"name":"dev","image":"unrelated:1"}`, 409)
	call("POST", `{"name":"dev","image":"operator/qw:1"}`, 201)
	call("PUT", `{"image":"unrelated:2"}`, 409)
	call("PUT", `{"runtime":"deepseek-harness","subscription":"chatgpt"}`, 409)
	// If the deployment loses its image setting, the existing resource must
	// remain manageable. Changes unrelated to the binding should still work.
	h.backend = subscriptionRegistry(backend.DockerConfig{})
	call("PUT", `{"runtime":"qwenpaw","subscription":"chatgpt","approvalMode":"ask"}`, 200)
	var member v1.Worker
	if err := c.Get(context.Background(), client.ObjectKey{Name: "dev", Namespace: "default"}, &member); err != nil || member.Spec.Image != "operator/qw:1" || member.Spec.Runtime != backend.RuntimeQwenPaw || member.Spec.Subscription != "chatgpt" || member.Spec.DeploymentRuntime() != backend.RuntimeQwenChatGPT {
		t.Fatalf("binding changed: %v", err)
	}
	call("PUT", `{"runtime":"codex","model":"gateway-model"}`, 200)
}
