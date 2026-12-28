package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSubscriptionFields(t *testing.T) {
	for _, tc := range []struct{ harness, account, profile string }{
		{"codex", "chatgpt", "codex-chatgpt"},
		{"qwenpaw", "chatgpt", "qwenpaw-chatgpt"},
		{"deepseek-harness", "chatgpt", "deepseek-harness-chatgpt"},
		{"qoder", "qoder", "qoder-subscription"},
		{"antigravity", "google-ai", "antigravity"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).Build()
			h := NewResourceHandler(c, "default", subscriptionRegistry(backend.DockerConfig{
				QwenChatGPTImage: "qw", DSHChatGPTImage: "ds", CodexWorkerImage: "codex", QoderSubscriptionImage: "qoder", AntigravityImage: "google",
			}), "", nil)
			call := func(method, body string, want int) WorkerResponse {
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
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
				var got WorkerResponse
				if want < 300 {
					if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
						t.Fatal(err)
					}
				}
				return got
			}
			base := `{"name":"dev","runtime":"` + tc.harness + `"`
			call("POST", base+`,"subscription":"unknown"}`, 400)
			call("POST", `{"name":"dev","runtime":"`+tc.profile+`"}`, 400)
			got := call("POST", base+`,"subscription":"`+tc.account+`"}`, 201)
			check := func(w WorkerResponse) {
				t.Helper()
				if w.Runtime != tc.harness || w.Subscription != tc.account || w.Model != "" || w.ModelProvider != "" {
					t.Fatalf("unexpected %q/%q model %q", w.Runtime, w.Subscription, w.Model)
				}
			}
			check(got)
			call("PUT", `{"runtime":"`+tc.profile+`","subscription":"unknown"}`, 400)
			check(call("PUT", `{"runtime":"`+tc.harness+`","approvalMode":"ask"}`, 200))
			call("PUT", `{"subscription":"unknown"}`, 400)
			var w v1.Worker
			if err := c.Get(t.Context(), client.ObjectKey{Name: "dev", Namespace: "default"}, &w); err != nil {
				t.Fatal(err)
			}
			if w.Spec.Runtime != tc.harness || w.Spec.Subscription != tc.account || w.Spec.DeploymentRuntime() != tc.profile {
				t.Fatal("binding lost")
			}
			if tc.account == "chatgpt" {
				got = call("PUT", `{"subscription":"","model":"gateway"}`, 200)
				if got.Subscription != "" || got.Runtime != tc.harness || got.Model != "gateway" {
					t.Fatal("did not return to gateway")
				}
				check(call("PUT", `{"subscription":"chatgpt"}`, 200))
			}
		})
	}
}
