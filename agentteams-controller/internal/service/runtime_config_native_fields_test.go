package service

import (
	"context"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/yaml"
)

func readRuntimeDoc(t *testing.T, store *ossfake.Memory, name string) memberRuntimeConfigDocument {
	t.Helper()
	body, err := store.GetObject(context.Background(), "agents/"+name+"/runtime/runtime.yaml")
	if err != nil {
		t.Fatalf("read runtime.yaml: %v", err)
	}
	var doc memberRuntimeConfigDocument
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("unmarshal runtime.yaml: %v", err)
	}
	return doc
}

func TestDSHRuntimeNativeFieldsSurviveReconcile(t *testing.T) {
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{
		Name: "dsh-legacy", RuntimeName: "dsh-legacy", Runtime: "deepseek-harness", Role: "worker",
		Spec: v1beta1.WorkerSpec{
			Model: "team-model",
			Env: map[string]string{
				"AGENTTEAMS_MODEL_MAX_TOKENS":         "8192",
				"DSH_MODEL_API":                       "openai-responses",
				"AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS": "900",
			},
		},
	}
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc := readRuntimeDoc(t, store, "dsh-legacy")
	if doc.Desired.Model == nil || doc.Desired.Model.MaxTokens != 8192 || doc.Desired.Model.Wire != "openai-responses" {
		t.Fatalf("model limits not persisted: %+v", doc.Desired.Model)
	}
	if doc.Desired.Runtime == nil || doc.Desired.Runtime.TurnTimeoutSeconds != 900 {
		t.Fatalf("turn timeout not persisted: %+v", doc.Desired.Runtime)
	}

	// A reconcile rebuilds the document from the Worker spec only; the values
	// must survive through the previous-document merge.
	req.Spec.Env = nil
	req.Generation = 2
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc = readRuntimeDoc(t, store, "dsh-legacy")
	if doc.Desired.Model == nil || doc.Desired.Model.MaxTokens != 8192 || doc.Desired.Model.Wire != "openai-responses" {
		t.Fatalf("reconcile dropped model limits: %+v", doc.Desired.Model)
	}
	if doc.Desired.Runtime == nil || doc.Desired.Runtime.TurnTimeoutSeconds != 900 {
		t.Fatalf("reconcile dropped turn timeout: %+v", doc.Desired.Runtime)
	}
}

func TestPiRuntimeLimitsSurviveReconcile(t *testing.T) {
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{
		Name: "pi-legacy", RuntimeName: "pi-legacy", Runtime: "pi", Role: "worker",
		Spec: v1beta1.WorkerSpec{
			Model: "team-model",
			Env: map[string]string{
				"AGENTTEAMS_PI_MAX_ROOM_PROCESSES":      "8",
				"AGENTTEAMS_PI_IDLE_REAP_MINUTES":       "15",
				"AGENTTEAMS_PI_TURN_TIMEOUT_SECONDS":    "600",
				"AGENTTEAMS_PI_MIRROR_INTERVAL_SECONDS": "30",
			},
		},
	}
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc := readRuntimeDoc(t, store, "pi-legacy")
	if doc.Desired.PI == nil || doc.Desired.PI.MaxRoomProcesses != 8 || doc.Desired.PI.IdleReapMinutes != 15 ||
		doc.Desired.PI.TurnTimeoutSeconds != 600 || doc.Desired.PI.MirrorIntervalSeconds != 30 {
		t.Fatalf("pi limits not persisted: %+v", doc.Desired.PI)
	}

	req.Spec.Env = nil
	req.Generation = 2
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc = readRuntimeDoc(t, store, "pi-legacy")
	if doc.Desired.PI == nil || doc.Desired.PI.MaxRoomProcesses != 8 || doc.Desired.PI.TurnTimeoutSeconds != 600 {
		t.Fatalf("reconcile dropped pi limits: %+v", doc.Desired.PI)
	}
}

func TestDSHWireLegacyValueProjectsAsCompletions(t *testing.T) {
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	req := MemberRuntimeConfigDeployRequest{
		Name: "dsh-old", RuntimeName: "dsh-old", Runtime: "deepseek-harness", Role: "worker",
		Spec: v1beta1.WorkerSpec{Model: "team-model", Env: map[string]string{"DSH_MODEL_API": "agentteams-gateway"}},
	}
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc := readRuntimeDoc(t, store, "dsh-old")
	if doc.Desired.Model == nil || doc.Desired.Model.Wire != "openai-completions" {
		t.Fatalf("legacy wire value not normalized: %+v", doc.Desired.Model)
	}
}

// TestPiV8NativeFieldsSurviveReconcile pins the v8 preserve contract: Pi
// settings.json managed values, the context-window override and the reasoning
// flag have no Worker spec carrier, so a reconcile that rebuilds the document
// from the spec must carry them from the stored previous document. The model
// catalog context window is recomputed every reconcile.
func TestPiV8NativeFieldsSurviveReconcile(t *testing.T) {
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS:         store,
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}),
	})
	req := MemberRuntimeConfigDeployRequest{
		Name: "pi-v8", RuntimeName: "pi-v8", Runtime: "pi", Role: "worker",
		Spec: v1beta1.WorkerSpec{
			Model: "team-model",
			Env: map[string]string{
				"AGENTTEAMS_PI_MAX_ROOM_PROCESSES":         "8",
				"AGENTTEAMS_PI_IDLE_REAP_MINUTES":          "15",
				"AGENTTEAMS_PI_TURN_TIMEOUT_SECONDS":       "600",
				"AGENTTEAMS_PI_MIRROR_INTERVAL_SECONDS":    "30",
				"AGENTTEAMS_PI_PACKAGE_OP_TIMEOUT_SECONDS": "900",
				"AGENTTEAMS_PI_MODEL_WIRE":                 "openai-responses",
				"AGENTTEAMS_MODEL_MAX_TOKENS":              "8192",
			},
		},
	}
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc := readRuntimeDoc(t, store, "pi-v8")
	if doc.Desired.Model == nil || doc.Desired.Model.Wire != "openai-responses" || doc.Desired.Model.MaxTokens != 8192 {
		t.Fatalf("pi model fields not projected: %+v", doc.Desired.Model)
	}
	if doc.Desired.Model.CatalogContextWindow == 0 {
		t.Fatalf("catalog context window missing: %+v", doc.Desired.Model)
	}
	if doc.Desired.PI == nil || doc.Desired.PI.PackageOpTimeoutSeconds != 900 {
		t.Fatalf("pi package timeout not projected: %+v", doc.Desired.PI)
	}

	enabled := false
	reserve := 4096
	keep := 6000
	reasoning := true
	doc.Desired.Model.ContextWindow = 200000
	doc.Desired.Model.Reasoning = &reasoning
	tools := []string{"read", "+codemode"}
	doc.Desired.PI.Settings = &memberRuntimeConfigPISettings{
		DefaultTools:         &tools,
		DefaultThinkingLevel: "high",
		Compaction:           &memberRuntimeConfigPICompaction{Enabled: &enabled, ReserveTokens: &reserve, KeepRecentTokens: &keep},
		Retry:                &memberRuntimeConfigPIRetry{MaxRetries: intPtr(5)},
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(context.Background(), "agents/pi-v8/runtime/runtime.yaml", raw); err != nil {
		t.Fatal(err)
	}

	req.Generation = 2
	if err := deployer.DeployMemberRuntimeConfig(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	doc = readRuntimeDoc(t, store, "pi-v8")
	if doc.Desired.Model.ContextWindow != 200000 {
		t.Fatalf("context window override dropped: %+v", doc.Desired.Model)
	}
	if doc.Desired.Model.Reasoning == nil || !*doc.Desired.Model.Reasoning {
		t.Fatalf("reasoning override dropped: %+v", doc.Desired.Model)
	}
	if doc.Desired.PI == nil || doc.Desired.PI.Settings == nil {
		t.Fatalf("pi settings dropped: %+v", doc.Desired.PI)
	}
	settings := doc.Desired.PI.Settings
	if settings.DefaultTools == nil || len(*settings.DefaultTools) != 2 || (*settings.DefaultTools)[1] != "+codemode" || settings.DefaultThinkingLevel != "high" {
		t.Fatalf("pi settings not preserved: %+v", settings)
	}
	if settings.Compaction == nil || settings.Compaction.Enabled == nil || *settings.Compaction.Enabled ||
		settings.Compaction.ReserveTokens == nil || *settings.Compaction.ReserveTokens != 4096 {
		t.Fatalf("pi compaction settings not preserved: %+v", settings.Compaction)
	}
	if settings.Retry == nil || settings.Retry.MaxRetries == nil || *settings.Retry.MaxRetries != 5 {
		t.Fatalf("pi retry settings not preserved: %+v", settings.Retry)
	}
}

func intPtr(v int) *int { return &v }
