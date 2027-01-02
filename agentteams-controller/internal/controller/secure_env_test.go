package controller

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPrivateWorkerEnvironment(t *testing.T) {
	for _, runtime := range []string{"codex", "claudecode", "qwenpaw", "hermes", "openclaw", "openhuman", "deepseek-harness", "opencode", "qoder-subscription"} {
		t.Run(runtime, func(t *testing.T) { testPrivateWorkerEnvironment(t, runtime) })
	}
}

func testPrivateWorkerEnvironment(t *testing.T, runtime string) {
	w := &v1.Worker{}
	w.Name = "storyboard"
	w.Namespace = "default"
	w.UID = "original"
	w.Spec.Runtime = runtime
	w.Spec.Env = map[string]string{"PUBLIC": "keep"}
	r := &WorkerReconciler{}
	before := r.workerMemberContext(w)
	w.Spec.SecureEnvRevision = strings.Repeat("b", 32)
	secret := secureenv.New(w, w.Spec.SecureEnvRevision, map[string][]byte{"ART_KEY": []byte("fixture")})
	d := MemberDeps{ObservabilityReader: fake.NewClientBuilder().WithObjects(secret).Build(), EnvBuilder: service.NewWorkerEnvBuilder(config.WorkerEnvDefaults{})}
	after := r.workerMemberContext(w)
	if before.AppliedSpecHash == after.AppliedSpecHash {
		t.Fatal("no restart on revision")
	}
	run := func() (map[string]string, error) {
		return buildMemberWorkerEnv(context.Background(), d, r.workerMemberContext(w), &service.WorkerProvisionResult{})
	}
	env, err := run()
	if err != nil || env["ART_KEY"] != "fixture" || env["PUBLIC"] != "keep" || len(w.Spec.Env) != 1 {
		t.Fatal("missing environment", err)
	}
	private := map[string]string{}
	projected, err := buildMemberEnv(context.Background(), d, after, &service.WorkerProvisionResult{}, private)
	if err != nil || private["ART_KEY"] != "fixture" || projected["ART_KEY"] != "" || projected["PUBLIC"] != "keep" {
		t.Fatal("Docker private input entered the worker environment", err)
	}
	if runtime == "codex" {
		revision := w.Spec.SecureEnvRevision
		for _, target := range []string{"antigravity", "codex"} {
			service.HandoffSelection{}.Apply(w, target)
			private = map[string]string{}
			env, err = buildMemberEnv(t.Context(), d, r.workerMemberContext(w), &service.WorkerProvisionResult{}, private)
			if err != nil || w.Spec.DeploymentRuntime() != target || w.Spec.SecureEnvRevision != revision ||
				private["ART_KEY"] != "fixture" || env["ART_KEY"] != "" {
				t.Fatalf("private environment not preserved across switch to %s: %v", target, err)
			}
		}
	}
	w.UID = "replacement"
	if _, err := run(); err == nil {
		t.Fatal("replacement must not inherit value")
	}
}

func TestK8sPrivateUpgradeWaitsThenRecreatesOnce(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "k8s"
	current := backend.WorkerResult{Status: backend.StatusRunning}
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) { return &current, nil }
	w := &v1.Worker{}
	w.Spec.Image = "pinned"
	w.Spec.SecureEnvRevision = strings.Repeat("e", 32)
	member := MemberContext{Owner: w, Name: "old", RuntimeName: "old", Spec: w.Spec}
	deps := MemberDeps{Backend: backend.NewRegistry([]backend.WorkerBackend{wb})}
	run := func(count int) {
		t.Helper()
		_, err := ReconcileMemberContainer(t.Context(), deps, member, &MemberState{ProvResult: &service.WorkerProvisionResult{}})
		if err != nil || len(wb.Calls.Delete) != count {
			t.Fatalf("deletes %d, want %d, err %v", len(wb.Calls.Delete), count, err)
		}
	}
	w.Status.AgentStatus = "running"
	run(0)
	w.Status.AgentStatus = "idle"
	run(1)
	current.EnvProxyID = "new-session"
	run(1)
	member.Spec.SecureEnvRevision = ""
	current.EnvProxyID = ""
	run(1)
}
