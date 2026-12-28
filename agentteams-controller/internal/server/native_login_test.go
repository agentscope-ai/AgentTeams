package server

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNativeLoginRecipientAndResourceFence(t *testing.T) {
	t.Run("ChatGPT", func(t *testing.T) { checkLoginFence(t, "codex-chatgpt", "chatgpt") })
	t.Run("Google", func(t *testing.T) { checkLoginFence(t, "antigravity", "antigravity") })
}

func checkLoginFence(t *testing.T, runtime, prefix string) {
	h := &v1.Human{}
	h.Name, h.Namespace, h.Status.MatrixUserID, h.Spec.PermissionLevel = "alice", "default", siAdmin.MatrixUserID, 1
	m := &v1.Manager{}
	m.Name, m.Namespace, m.UID, m.Spec.Runtime = "default", "default", "first", runtime
	w := &v1.Worker{}
	w.Name, w.Namespace, w.UID, w.Spec.Runtime = "default", "default", "second", runtime
	reader := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(h, m, w).Build()
	s := newSecureInputs(&gatewayAssets{resources: &ResourceHandler{}}, reader, "default")
	for provider, name := range map[string]string{prefix + "-manager": "default", prefix + "-worker": "default"} {
		spec := map[string]string{"provider": provider, "name": name, "recipient": siAdmin.MatrixUserID}
		for _, caller := range []auth.CallerIdentity{siAdmin, siManager} {
			res := siCall(s, caller, "POST", "", "", spec)
			if res.Code != 201 || strings.Contains(res.Body.String(), "publicKey") {
				t.Fatal(res.Code, res.Body)
			}
			id := textField(decodeObject(res.Body.Bytes())["id"])
			for _, action := range []string{"start", "logout", "status", "cancel"} {
				if got := siCall(s, siManager, "POST", id, action, nil).Code; got != 403 {
					t.Fatal("manager could operate authorization", action, got)
				}
			}
			s.mu.Lock()
			s.entries[id].started = true
			s.mu.Unlock()
			if got := siCall(s, siAdmin, "POST", id, "cancel", nil).Code; got != 409 {
				t.Fatal("reported cancellation without backend", got)
			}
			s.mu.Lock()
			if s.entries[id].Status != "pending" || s.entries[id].nativeBusy {
				t.Fatal("cannot retry")
			}
			s.entries[id].started = false
			s.mu.Unlock()
			if got := siCall(s, siAdmin, "POST", id, "cancel", nil).Code; got != 200 {
				t.Fatal(got)
			}
			if got := siCall(s, siAdmin, "POST", id, "start", nil).Code; got != 409 {
				t.Fatal("cancelled ticket reused", got)
			}
		}
	}
	ctx := context.Background()
	spec := secureInputSpec{Name: w.Name, Provider: prefix + "-worker"}
	for _, invalid := range []string{"", "codex-worker", "antigravity", "antigravity-manager-extra"} {
		if _, _, err := s.nativeTarget(ctx, secureInputSpec{Name: w.Name, Provider: invalid}); err == nil {
			t.Fatal("unregistered provider accepted", invalid)
		}
	}
	w.Spec.Runtime = "codex"
	s.reader = fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(w).Build()
	if _, _, err := s.nativeTarget(ctx, spec); err == nil {
		t.Fatal("incompatible runtime accepted")
	}
	w.Spec.Runtime = runtime
	s.reader = reader
	before, _, err := s.nativeTarget(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	w.UID = "replacement"
	s.reader = fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(w).Build()
	after, _, err := s.nativeTarget(ctx, spec)
	if err != nil || before == after {
		t.Fatal("replacement retained login grant", err)
	}
}

func TestBrowserWorkerTickets(t *testing.T) {
	for _, runtime := range []string{"qwenpaw-chatgpt", "deepseek-harness-chatgpt", "qoder-subscription"} {
		t.Run(runtime, func(t *testing.T) {
			s := testSecureInputs(t, &gatewayAssets{resources: &ResourceHandler{}})
			w := &v1.Worker{}
			w.Name, w.Namespace, w.UID = "probe", "default", "uid"
			w.Spec.Runtime, w.Spec.Subscription = v1.RuntimeFields(runtime)
			if err := s.reader.(client.Client).Create(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			for _, who := range []auth.CallerIdentity{siManager, siAdmin} {
				spec := map[string]string{"provider": runtime + "-worker", "name": "probe", "recipient": siAdmin.MatrixUserID}
				res := siCall(s, who, "POST", "", "", spec)
				if res.Code != 201 {
					t.Fatal(res.Code, res.Body)
				}
				id := textField(decodeObject(res.Body.Bytes())["id"])
				if siCall(s, siManager, "POST", id, "start", nil).Code != 403 {
					t.Fatal("manager started browser login")
				}
				want := 400
				if runtime == "qoder-subscription" {
					want = 409
				}
				if got := siCall(s, siAdmin, "POST", id, "start", nil).Code; got != want {
					t.Fatalf("login start got %d, want %d", got, want)
				}
				if siCall(s, siAdmin, "POST", id, "complete", map[string]string{}).Code == 200 {
					t.Fatal("unexpected callback")
				}
				spec["provider"] = "chatgpt-worker"
				if siCall(s, who, "POST", "", "", spec).Code != 409 {
					t.Fatal("Codex device flow accepted")
				}
			}
		})
	}
}
