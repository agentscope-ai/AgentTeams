package service

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/observability"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/yaml"
)

func TestWorkspacePromptRuntimeConfigOnlyProjectsSource(t *testing.T) {
	store := ossfake.NewMemory()
	d := NewDeployer(DeployerConfig{OSS: store, AgentConfig: agentconfig.NewGenerator(agentconfig.Config{})})
	const legacy = "legacy inline prompt fixture"
	check := func(t *testing.T, name, source string) {
		t.Helper()
		raw, err := store.GetObject(t.Context(), "agents/"+name+"/runtime/runtime.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var doc memberRuntimeConfigDocument
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Desired.PromptSource != source || bytes.Contains(raw, []byte(legacy)) != (source == "") {
			t.Fatalf("unexpected %s prompt projection with source %q: %s", name, source, raw)
		}
	}
	for _, runtime := range []string{
		backend.RuntimeCodex, backend.RuntimeClaudeCode, backend.RuntimeDeepSeekHarness,
		backend.RuntimeQwenPaw, backend.RuntimeHermes, backend.RuntimeOpenHuman, backend.RuntimeOpenClaw,
	} {
		t.Run(runtime, func(t *testing.T) {
			worker := MemberRuntimeConfigDeployRequest{Name: "worker", Role: "team_leader", Runtime: runtime, Spec: v1beta1.WorkerSpec{Identity: legacy, Soul: legacy, Agents: legacy}}
			for _, source := range []string{"", v1beta1.PromptSourceWorkspace} {
				worker.PromptSource = source
				if err := d.DeployMemberRuntimeConfig(t.Context(), worker); err != nil {
					t.Fatal(err)
				}
				if runtime == backend.RuntimeOpenClaw {
					source = ""
				}
				check(t, "worker", source)
			}
		})
	}
	const saved = "committed manager prompt"
	for _, runtime := range []string{backend.RuntimeCodex, backend.RuntimeClaudeCode, backend.RuntimeDeepSeekHarness, backend.RuntimeQwenPaw, backend.RuntimeHermes} {
		t.Run("manager/"+runtime, func(t *testing.T) {
			manager := ManagerDeployRequest{Name: "default", Spec: v1beta1.ManagerSpec{Runtime: runtime, Soul: legacy, Agents: legacy}}
			if err := d.DeployManagerConfig(t.Context(), manager); err != nil {
				t.Fatal(err)
			}
			check(t, "manager", "")
			if err := store.PutObject(t.Context(), "agents/manager/AGENTS.md", []byte(saved)); err != nil {
				t.Fatal(err)
			}
			manager.PromptSource = v1beta1.PromptSourceWorkspace
			if err := d.DeployManagerConfig(t.Context(), manager); err != nil {
				t.Fatal(err)
			}
			check(t, "manager", v1beta1.PromptSourceWorkspace)
			body, err := store.GetObject(t.Context(), "agents/manager/AGENTS.md")
			if err != nil || string(body) != saved {
				t.Fatalf("Manager reconcile changed the saved prompt: %q (%v)", body, err)
			}
		})
	}
}

func TestWorkspacePromptSurvivesLegacyWorkerAssetReconciliation(t *testing.T) {
	for _, runtime := range []string{backend.RuntimeHermes, backend.RuntimeOpenHuman} {
		t.Run(runtime, func(t *testing.T) {
			store := ossfake.NewMemory()
			d := NewDeployer(DeployerConfig{OSS: store, AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}), AgentFSDir: t.TempDir()})
			const key = "agents/worker/AGENTS.md"
			const saved = "user-authored prompt"
			const source = v1beta1.PromptSourceWorkspace
			if err := store.PutObject(t.Context(), key, []byte(saved)); err != nil {
				t.Fatal(err)
			}
			if err := d.DeployWorkerConfig(t.Context(), WorkerDeployRequest{
				Name: "worker", Role: "team_leader", TeamName: "team",
				TeamRoomID: "!team:matrix.test", PromptSource: source,
				Spec: v1beta1.WorkerSpec{Runtime: runtime, Agents: "legacy inline"},
			}); err != nil {
				t.Fatal(err)
			}
			if err := d.SyncTeamLeaderAssets(t.Context(), SyncTeamLeaderAssetsRequest{WorkerName: "worker", Runtime: runtime, PromptSource: source}); err != nil {
				t.Fatal(err)
			}
			if err := d.InjectCoordinationContext(t.Context(), CoordinationDeployRequest{LeaderName: "worker", TeamName: "team", PromptSource: source}); err != nil {
				t.Fatal(err)
			}
			if err := d.InjectWorkerCoordination(t.Context(), WorkerCoordinationRequest{WorkerName: "worker", TeamName: "team", PromptSource: source}); err != nil {
				t.Fatal(err)
			}
			body, err := store.GetObject(t.Context(), key)
			if err != nil || string(body) != saved {
				t.Fatalf("reconcile changed the saved prompt: %q (%v)", body, err)
			}
		})
	}
}

func TestMCPApprovalPolicyReachesRuntimeOnUpdate(t *testing.T) {
	store := ossfake.NewMemory()
	d := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{Name: "worker", Runtime: "codex", Spec: v1beta1.WorkerSpec{
		McpServers: []v1beta1.MCPServer{{Name: "docs", URL: "https://gateway/docs"}},
	}}
	for _, mode := range []string{"ask", "allow"} {
		req.Spec.McpServers[0].Approvals = &v1beta1.MCPApprovals{Tools: "*", Mode: mode}
		if err := d.DeployMemberRuntimeConfig(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		raw, err := store.GetObject(t.Context(), "agents/worker/runtime/runtime.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var doc memberRuntimeConfigDocument
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		got := doc.Desired.MCPServers[0].Approvals
		if got == nil || *got != *req.Spec.McpServers[0].Approvals {
			t.Fatalf("wanted %s for all tools, got %+v", mode, got)
		}
	}
}

func TestImageInputDefaultsAcrossRuntimes(t *testing.T) {
	for _, runtime := range []string{"hermes", "qwenpaw", "deepseek-harness", "claudecode", "codex", "openhuman", "openclaw"} {
		t.Run(runtime, func(t *testing.T) {
			disabled := false
			for _, override := range []*bool{nil, &disabled} {
				d := NewDeployer(DeployerConfig{AgentConfig: agentconfig.NewGenerator(agentconfig.Config{ModelVision: override})})
				doc, err := d.memberRuntimeConfigDocument(MemberRuntimeConfigDeployRequest{
					Name: "worker", Runtime: runtime, Spec: v1beta1.WorkerSpec{Model: "qwen4-35B-A3B"},
					SubagentModel: "DeepSeekV4.1-Flash-1017",
				}, "worker")
				if err != nil {
					t.Fatal(err)
				}
				want := []string{"text", "image"}
				if override != nil {
					want = []string{"text"}
				}
				for _, model := range []*memberRuntimeConfigModel{doc.Desired.Model, doc.Desired.SubagentModel} {
					if model == nil || !slices.Equal(model.Input, want) {
						t.Fatalf("expected input %v, got %+v", want, model)
					}
				}
			}
		})
	}
}

func TestAgentApprovalModeReachesEveryRuntime(t *testing.T) {
	for _, runtime := range []string{"qwenpaw", "hermes", "deepseek-harness", "claudecode", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			store := ossfake.NewMemory()
			d := NewDeployer(DeployerConfig{OSS: store})
			req := MemberRuntimeConfigDeployRequest{Name: "worker", Runtime: runtime}
			for _, mode := range []string{"ask", "allow", "ask"} {
				req.Spec.ApprovalMode = mode
				if err := d.DeployMemberRuntimeConfig(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				raw, err := store.GetObject(t.Context(), "agents/worker/runtime/runtime.yaml")
				if err != nil {
					t.Fatal(err)
				}
				var doc memberRuntimeConfigDocument
				if err := yaml.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				if doc.Desired.ApprovalMode != mode {
					t.Fatalf("mode %s: %+v", mode, doc.Desired)
				}
			}
		})
	}
}

func TestWorkerRuntimeConfigVersionTracksConfigurationInsteadOfRestartGeneration(t *testing.T) {
	for _, harness := range []string{"codex", "hermes", "qwenpaw", "deepseek-harness", "openclaw", "openhuman"} {
		t.Run(harness, func(t *testing.T) {
			store := ossfake.NewMemory()
			d := NewDeployer(DeployerConfig{OSS: store})
			req := MemberRuntimeConfigDeployRequest{Name: "worker", Runtime: harness, Generation: 5, Spec: v1beta1.WorkerSpec{Model: "model-a"}}
			publish := func(want int64) {
				t.Helper()
				if err := d.DeployMemberRuntimeConfig(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				got, err := WorkerRuntimeConfigGeneration(t.Context(), store, "worker", harness)
				if err != nil || got != want {
					t.Fatalf("configuration generation = %d, want %d: %v", got, want, err)
				}
			}
			publish(5)
			req.Generation = 6 // Restart changes the Worker CR, not its projected settings.
			running := "Running"
			req.Spec.State = &running // The lifecycle API materializes the existing default.
			publish(5)
			req.Spec.Model = "model-b"
			publish(6)
			req.Generation = 7
			publish(6)
			req.Generation, req.Spec.Model = 2, "model-c" // A different owner's counter cannot regress it.
			publish(7)
		})
	}
}

func TestRuntimeTeamMergeVersionsOnlyChangedConfiguration(t *testing.T) {
	store := ossfake.NewMemory()
	d := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{Name: "worker", Runtime: "hermes", Role: "worker", Generation: 5}
	if err := d.DeployMemberRuntimeConfig(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Generation = 6
	for _, want := range []int64{5, 6, 6} {
		if want == 6 {
			req.TeamName = "team-a"
		}
		if err := d.MergeMemberRuntimeTeamContext(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		got, err := WorkerRuntimeConfigGeneration(t.Context(), store, "worker", "hermes")
		if err != nil || got != want {
			t.Fatalf("team configuration generation %d, want %d: %v", got, want, err)
		}
	}
}

func TestTeamResourceNameKeepsDisplayAndStoragePaths(t *testing.T) {
	const storageName = "IT运营测试"
	const resourceName = "it-teasm"
	store := ossfake.NewMemory()
	d := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{Name: "lead", Runtime: "deepseek-harness", Role: "team_leader", TeamName: storageName, TeamResourceName: resourceName}
	ctx := t.Context()
	if err := d.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		payload, err := store.GetObject(ctx, "agents/lead/runtime/runtime.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var doc memberRuntimeConfigDocument
		if err := yaml.Unmarshal(payload, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Team == nil || doc.Team.Name != storageName || doc.Team.StorageID != storageName ||
			doc.Team.ResourceName != resourceName || doc.Storage.TeamPrefix != "teams/"+storageName ||
			doc.Storage.SharedPrefix != "teams/"+storageName+"/shared" {
			t.Fatalf("Team projection changed display/storage or lost resource identity: team=%+v storage=%+v", doc.Team, doc.Storage)
		}
	}
	check()
	// Worker-only config refreshes must not undo the Team binding.
	req.TeamName, req.TeamResourceName = "", ""
	if err := d.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestManagerRuntimeVersionTracksPolicyInsteadOfCRGeneration(t *testing.T) {
	store := ossfake.NewMemory()
	l := NewManagerConfigStore(ManagerConfigStoreConfig{OSS: store, ManagerName: "manager", MatrixDomain: "test"})
	doc := memberRuntimeConfigDocument{APIVersion: "agentteams.io/v1beta1", Kind: memberRuntimeConfigKind,
		Metadata: memberRuntimeConfigMetadata{Generation: 5}, Member: memberRuntimeConfigMember{RuntimeName: "manager", Runtime: "hermes"},
		Storage: memberRuntimeConfigStorage{MemberPrefix: "agents/manager"}}
	if err := l.PutManagerRuntimeConfig(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	doc.Metadata.Generation = 6
	if err := l.PutManagerRuntimeConfig(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	got, _ := WorkerRuntimeConfigGeneration(t.Context(), store, "manager", "hermes")
	if got != 5 {
		t.Fatalf("unchanged Manager config changed version: %d", got)
	}
	if err := l.UpdateManagerGroupAllowFrom("@leader:test", true); err != nil {
		t.Fatal(err)
	}
	got, _ = WorkerRuntimeConfigGeneration(t.Context(), store, "manager", "hermes")
	if got != 6 {
		t.Fatalf("changed communication policy did not change version: %d", got)
	}
}

func TestMemberRuntimeConfigPublishesCommonObservabilityForEveryHarness(t *testing.T) {
	for _, harness := range []string{"codex", "hermes", "qwenpaw", "deepseek-harness", "openclaw", "openhuman"} {
		for _, enabled := range []bool{true, false} {
			store := ossfake.NewMemory()
			d := NewDeployer(DeployerConfig{OSS: store})
			settings := observability.RuntimeSettings(map[string]any{"revision": "r1", "enabled": enabled, "captureContent": false, "collectorEndpoint": "http://collector:4318"})
			if err := d.DeployMemberRuntimeConfig(t.Context(), MemberRuntimeConfigDeployRequest{Name: "worker", Runtime: harness, Observability: settings}); err != nil {
				t.Fatal(err)
			}
			data, err := store.GetObject(t.Context(), "agents/worker/runtime/runtime.yaml")
			if err != nil {
				t.Fatal(err)
			}
			var doc memberRuntimeConfigDocument
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if got := doc.Desired.Observability; got == nil || *got != *settings {
				t.Fatalf("%s: common record lost tracing settings", harness)
			}
			if doc.Credentials.TraceHeadersEnv != "OTEL_EXPORTER_OTLP_HEADERS" {
				t.Fatal("missing standard ingestion credential binding")
			}
		}
	}
}

// TestMemberRuntimeConfigProjectsProvider pins the runtime invariant:
// spec.modelProvider is the gateway provider name and must not become the
// runtime providerId. Both custom and empty gateway providers project the
// constant agentteams-gateway runtime provider.
func TestMemberRuntimeConfigProjectsProvider(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		want     string
	}{
		{name: "custom gateway provider", provider: "custom-gw", want: "agentteams-gateway"},
		{name: "gateway provider colliding with qwenpaw builtin", provider: "deepseek", want: "agentteams-gateway"},
		{name: "empty falls back to built-in", provider: "", want: "agentteams-gateway"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := ossfake.NewMemory()
			deployer := NewDeployer(DeployerConfig{OSS: store})

			err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
				Name:          "worker-cr-a",
				RuntimeName:   "worker-a",
				Runtime:       "qwenpaw",
				Role:          "worker",
				Spec:          v1beta1.WorkerSpec{Model: "qwen3.6-plus", ModelProvider: tc.provider},
				SubagentModel: "qwen3.6-flash",
			})
			if err != nil {
				t.Fatalf("DeployMemberRuntimeConfig failed: %v", err)
			}

			got, err := store.GetObject(ctx, "agents/worker-a/runtime/runtime.yaml")
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := yaml.Unmarshal(got, &doc); err != nil {
				t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
			}
			desired := doc["desired"].(map[string]any)
			model := desired["model"].(map[string]any)
			if got := fmt.Sprint(model["providerId"]); got != tc.want {
				t.Fatalf("desired.model.providerId=%q, want %q", got, tc.want)
			}
			sub := desired["subagentModel"].(map[string]any)
			if got := fmt.Sprint(sub["providerId"]); got != tc.want {
				t.Fatalf("desired.subagentModel.providerId=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestManagerRuntimeConfigRetainsCommonObservability(t *testing.T) {
	for _, runtime := range []string{"qwenpaw", "hermes", "deepseek-harness", "claudecode", "codex"} {
		store := ossfake.NewMemory()
		d := NewDeployer(DeployerConfig{OSS: store, AgentConfig: agentconfig.NewGenerator(agentconfig.Config{MatrixDomain: "matrix.local"})})
		settings := observability.RuntimeSettings(map[string]any{"revision": "manager-central", "enabled": true, "captureContent": false, "collectorEndpoint": "http://collector:4318"})
		if err := d.DeployManagerConfig(t.Context(), ManagerDeployRequest{Name: "default", Spec: v1beta1.ManagerSpec{Runtime: runtime}, Observability: settings}); err != nil {
			t.Fatal(err)
		}
		data, err := store.GetObject(t.Context(), "agents/manager/runtime/runtime.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var doc memberRuntimeConfigDocument
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Member.Role != "manager" || doc.Desired.Observability == nil || *doc.Desired.Observability != *settings {
			t.Fatalf("%s: Manager lost common tracing contract", runtime)
		}
	}
}

func TestAntigravityMemberSelectionProjection(t *testing.T) {
	checkSubscriptionProjection(t, "antigravity", "gemini-helium")
}

func TestChatGPTMemberSelectionProjection(t *testing.T) {
	checkSubscriptionProjection(t, "codex-chatgpt", "gpt-5.4")
}

func checkSubscriptionProjection(t *testing.T, runtime, selected string) {
	store := ossfake.NewMemory()
	d := NewDeployer(DeployerConfig{OSS: store, AgentConfig: agentconfig.NewGenerator(agentconfig.Config{MatrixDomain: "matrix.local"})})
	for _, role := range []string{"manager", "team_leader", "worker"} {
		for _, model := range []string{"", selected, ""} {
			level := ""
			if model != "" {
				level = "low"
			}
			var err error
			if role == "manager" {
				err = d.DeployManagerConfig(t.Context(), ManagerDeployRequest{Name: "default", Spec: v1beta1.ManagerSpec{Runtime: runtime, NativeModel: model, NativeEffort: level}})
			} else {
				err = d.DeployMemberRuntimeConfig(t.Context(), MemberRuntimeConfigDeployRequest{Name: role, Role: role, Runtime: runtime, Spec: v1beta1.WorkerSpec{Runtime: runtime, NativeModel: model, NativeEffort: level}})
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := store.GetObject(t.Context(), "agents/"+role+"/runtime/runtime.yaml")
			if err != nil {
				t.Fatal(err)
			}
			var doc memberRuntimeConfigDocument
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if name, sub := v1beta1.RuntimeFields(runtime); doc.Member.Runtime != name || doc.Member.Subscription != sub {
				t.Fatalf("%s: expected separate Harness and subscription fields, got %q and %q", role, doc.Member.Runtime, doc.Member.Subscription)
			}
			if doc.Desired.Model != nil || doc.Desired.NativeModel != model || doc.Desired.NativeEffort != level {
				t.Errorf("%s: wrong account projection for %q", role, model)
			}
		}
	}
}

func TestWorkerHarnessRuntime(t *testing.T) {
	for name, want := range map[string]string{
		backend.RuntimeQwenChatGPT:     backend.RuntimeQwenPaw,
		backend.RuntimeDSHChatGPT:      backend.RuntimeDeepSeekHarness,
		backend.RuntimeChatGPT:         backend.RuntimeCodex,
		backend.RuntimeQwenPaw:         backend.RuntimeQwenPaw,
		backend.RuntimeDeepSeekHarness: backend.RuntimeDeepSeekHarness,
	} {
		if got := WorkerHarnessRuntime(name); got != want {
			t.Errorf("worker runtime for %q: got %q, want %q", name, got, want)
		}
	}
}

func TestHandoffWaitsForMatchingAccountEvenOnSameHarness(t *testing.T) {
	store := ossfake.NewMemory()
	for _, profile := range []string{backend.RuntimeCodex, backend.RuntimeChatGPT} {
		doc := memberRuntimeConfigDocument{APIVersion: "agentteams.io/v1beta1", Kind: memberRuntimeConfigKind}
		doc.Member.RuntimeName = "leader"
		doc.Member.Runtime, doc.Member.Subscription = v1beta1.RuntimeFields(profile)
		doc.Storage.MemberPrefix = "agents/leader"
		raw, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PutObject(t.Context(), memberRuntimeConfigObjectKey("leader"), raw); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{backend.RuntimeCodex, backend.RuntimeChatGPT} {
			err := RequireHandoffRuntimeConfig(t.Context(), store, "leader", target)
			if (err == nil) != (profile == target) {
				t.Fatalf("profile %q, target %q: %v", profile, target, err)
			}
		}
	}
}
