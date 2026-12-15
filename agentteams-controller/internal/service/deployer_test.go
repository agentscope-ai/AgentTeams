package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/skillscan"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

func TestDeployWorkerConfigSeedsLocalFilesWithoutOverwritingRuntimeState(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	agentFSDir := filepath.Join(tmp, "agents")
	workerDir := filepath.Join(agentFSDir, "alice")
	if err := os.MkdirAll(filepath.Join(workerDir, "config"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "config", "credagent.json"), []byte(`{"source":"template"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "notes.md"), []byte("template note"), 0644); err != nil {
		t.Fatal(err)
	}

	store := ossfake.NewMemory()
	if err := store.PutObject(ctx, "agents/alice/config/credagent.json", []byte(`{"source":"runtime"}`)); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, "agents/alice/openclaw.json", []byte(`{"old":true}`)); err != nil {
		t.Fatal(err)
	}

	deployer := NewDeployer(DeployerConfig{
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}),
		OSS:         store,
		AgentFSDir:  agentFSDir,
	})
	err := deployer.DeployWorkerConfig(ctx, WorkerDeployRequest{
		Name:           "alice",
		PersonalRoomID: "!alice:matrix.test",
		MatrixToken:    "matrix-token",
		GatewayKey:     "gateway-key",
	})
	if err != nil {
		t.Fatalf("DeployWorkerConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/alice/config/credagent.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"source":"runtime"}` {
		t.Fatalf("credagent.json overwritten: %s", got)
	}

	got, err = store.GetObject(ctx, "agents/alice/notes.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "template note" {
		t.Fatalf("notes.md not seeded: %s", got)
	}

	got, err = store.GetObject(ctx, "agents/alice/openclaw.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "gateway-key") {
		t.Fatalf("openclaw.json was not overwritten by controller config: %s", got)
	}
	var config map[string]interface{}
	if err := json.Unmarshal(got, &config); err != nil {
		t.Fatal(err)
	}
	groups := config["channels"].(map[string]interface{})["matrix"].(map[string]interface{})["groups"].(map[string]interface{})
	room, ok := groups["!alice:matrix.test"].(map[string]interface{})
	if !ok || room["requireMention"] != false {
		t.Fatalf("deployer lost the dedicated room policy: %v", groups)
	}

	got, err = store.GetObject(ctx, "agents/alice/.agentteams-keep")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("directory marker should be empty, got %q", got)
	}
}

func TestEnsureTeamStorageCreatesPrefixMarkers(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	if err := deployer.EnsureTeamStorage(ctx, "alpha"); err != nil {
		t.Fatalf("EnsureTeamStorage failed: %v", err)
	}

	for _, key := range []string{
		"teams/alpha/.agentteams-keep",
		"teams/alpha/shared/.agentteams-keep",
		"teams/alpha/shared/tasks/.keep",
		"teams/alpha/shared/projects/.keep",
		"teams/alpha/shared/knowledge/.keep",
	} {
		got, err := store.GetObject(ctx, key)
		if err != nil {
			t.Fatalf("missing %s: %v", key, err)
		}
		if len(got) != 0 {
			t.Fatalf("%s should be empty, got %q", key, got)
		}
	}
}

func TestEnsureHumanStorageCreatesPrefixMarkers(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default"},
	}
	if err := deployer.EnsureHumanStorage(ctx, human); err != nil {
		t.Fatalf("EnsureHumanStorage failed: %v", err)
	}
	for _, key := range []string{
		"humans/alice/files/.keep",
		"humans/alice/.trash/.keep",
	} {
		got, err := store.GetObject(ctx, key)
		if err != nil {
			t.Fatalf("missing %s: %v", key, err)
		}
		if len(got) != 0 {
			t.Fatalf("%s should be empty, got %q", key, got)
		}
	}

	// Idempotent: a second pass (every reconcile calls this) must not
	// error or change anything.
	if err := deployer.EnsureHumanStorage(ctx, human); err != nil {
		t.Fatalf("second EnsureHumanStorage call must be idempotent: %v", err)
	}

	// A spec username overrides the metadata name for the storage path.
	bob := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "bob", Namespace: "default"},
		Spec:       v1beta1.HumanSpec{Username: "bob-smith"},
	}
	if err := deployer.EnsureHumanStorage(ctx, bob); err != nil {
		t.Fatalf("EnsureHumanStorage(bob) failed: %v", err)
	}
	for _, key := range []string{
		"humans/bob-smith/files/.keep",
		"humans/bob-smith/.trash/.keep",
	} {
		if _, err := store.GetObject(ctx, key); err != nil {
			t.Fatalf("missing %s: %v", key, err)
		}
	}
}

func TestPushOnDemandSkillsWithoutManagerExecutorUsesExistingWorkerCopy(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	key := "agents/alice/skills/dashboard-skill/SKILL.md"
	if err := store.PutObject(ctx, key, []byte("---\nname: dashboard-skill\n---\n")); err != nil {
		t.Fatal(err)
	}

	if err := deployer.PushOnDemandSkills(ctx, "alice", "", []string{"dashboard-skill"}, nil); err != nil {
		t.Fatalf("existing Worker copy must satisfy assignment without Manager executor: %v", err)
	}

	err := deployer.PushOnDemandSkills(ctx, "alice", "", []string{"missing-skill"}, nil)
	if err == nil || !strings.Contains(err.Error(), "Worker copies are missing: missing-skill") {
		t.Fatalf("missing Worker copy should return a recovery error, got %v", err)
	}
}

func TestMissingWorkerSkillsChecksCanonicalSkillContract(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	if err := store.PutObject(ctx, "agents/alice/skills/present/SKILL.md", []byte("skill")); err != nil {
		t.Fatal(err)
	}

	missing, err := deployer.missingWorkerSkills(ctx, "alice", []string{"present", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != "missing" {
		t.Fatalf("missing=%v, want [missing]", missing)
	}
}

func TestPushOnDemandSkillsRemoteFailureDependsOnWorkerCopy(t *testing.T) {
	ctx := context.Background()
	remote := []v1beta1.RemoteSkillSource{{
		Source: "https://skill-user:skill-password@unsupported.example.com/skills",
		Skills: []v1beta1.RemoteSkill{
			{Name: "remote-version", Version: "2.0.0"},
			{Name: "remote-label", Label: "stable"},
		},
	}}

	t.Run("existing copies produce a sanitized non-blocking warning", func(t *testing.T) {
		store := ossfake.NewMemory()
		for _, name := range []string{"remote-version", "remote-label"} {
			if err := store.PutObject(ctx, "agents/alice/skills/"+name+"/SKILL.md", []byte("skill")); err != nil {
				t.Fatal(err)
			}
		}
		deployer := NewDeployer(DeployerConfig{OSS: store})
		err := deployer.PushOnDemandSkills(ctx, "alice", "", nil, remote)
		if err == nil {
			t.Fatal("failed remote refresh must remain visible when existing copies are retained")
		}
		message := err.Error()
		for _, want := range []string{
			"remote-version (version=\"2.0.0\")",
			"remote-label (label=\"stable\")",
			"retained existing Worker copies",
		} {
			if !strings.Contains(message, want) {
				t.Fatalf("warning=%q, want %q", message, want)
			}
		}
		for _, secret := range []string{"skill-user", "skill-password", "unsupported.example.com", remote[0].Source} {
			if strings.Contains(message, secret) {
				t.Fatalf("warning leaked remote source detail %q: %s", secret, message)
			}
		}
	})

	t.Run("missing copy reports recovery failure", func(t *testing.T) {
		deployer := NewDeployer(DeployerConfig{OSS: ossfake.NewMemory()})
		err := deployer.PushOnDemandSkills(ctx, "alice", "", nil, remote)
		if err == nil || !strings.Contains(err.Error(), "Worker copies missing: remote-label, remote-version") {
			t.Fatalf("missing Worker copy should report recovery failure, got %v", err)
		}
		if strings.Contains(err.Error(), "skill-password") || strings.Contains(err.Error(), "unsupported.example.com") {
			t.Fatalf("missing-copy warning leaked remote source: %v", err)
		}
	})

	t.Run("remote warning does not skip local assignment recovery", func(t *testing.T) {
		store := ossfake.NewMemory()
		for _, name := range []string{"remote-version", "remote-label"} {
			if err := store.PutObject(ctx, "agents/alice/skills/"+name+"/SKILL.md", []byte("skill")); err != nil {
				t.Fatal(err)
			}
		}
		deployer := NewDeployer(DeployerConfig{OSS: store})
		err := deployer.PushOnDemandSkills(ctx, "alice", "", []string{"local-missing"}, remote)
		if err == nil {
			t.Fatal("remote warning and missing local assignment must both remain visible")
		}
		for _, want := range []string{
			"retained existing Worker copies",
			"Manager skill recovery is unavailable and Worker copies are missing: local-missing",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("warning=%q, want %q", err, want)
			}
		}
	})
}

func TestRedactRemoteSkillSourceRemovesAllUserInfo(t *testing.T) {
	got := redactRemoteSkillSource("nacos://skill-user:skill-password@nacos.example.com:8848/namespace?access_token=query-secret#fragment-secret")
	if got != "nacos://nacos.example.com:8848/namespace" {
		t.Fatalf("redactRemoteSkillSource=%q", got)
	}
}

func TestDeployWorkerConfigInjectsTeamLeaderContext(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	agentFSDir := filepath.Join(tmp, "agents")
	leaderDir := filepath.Join(agentFSDir, "leader")
	if err := os.MkdirAll(leaderDir, 0755); err != nil {
		t.Fatal(err)
	}

	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}),
		OSS:         store,
		AgentFSDir:  agentFSDir,
	})

	err := deployer.DeployWorkerConfig(ctx, WorkerDeployRequest{
		Name:           "leader",
		Role:           "team_leader",
		TeamName:       "demo-team",
		TeamRoomID:     "!team:matrix.local",
		LeaderDMRoomID: "!leader:matrix.local",
		MatrixToken:    "matrix-token",
		GatewayKey:     "gateway-key",
		TeamMembers: []RuntimeConfigTeamMember{{
			Name:           "leader",
			RuntimeName:    "leader",
			Role:           "team_leader",
			PersonalRoomID: "!leader:matrix.local",
		}, {
			Name:           "dev",
			RuntimeName:    "dev",
			Role:           "worker",
			PersonalRoomID: "!dev:matrix.local",
		}},
	})
	if err != nil {
		t.Fatalf("DeployWorkerConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/leader/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, want := range []string{
		"agentteams-team-context-start",
		"demo-team",
		"Upstream",
		"@manager:",
		"dev",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("leader AGENTS.md missing %q:\n%s", want, text)
		}
	}
}

func TestDeployWorkerConfigInlineSoulOverridesPackageSeed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	agentFSDir := filepath.Join(tmp, "agents")
	workerDir := filepath.Join(agentFSDir, "alice")
	if err := os.MkdirAll(workerDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workerDir, "SOUL.md"), []byte("OVERRIDDEN SOUL FROM INLINE\n"), 0644); err != nil {
		t.Fatal(err)
	}

	store := ossfake.NewMemory()
	if err := store.PutObject(ctx, "agents/alice/SOUL.md", []byte("ORIGINAL SOUL FROM PACKAGE\n")); err != nil {
		t.Fatal(err)
	}

	deployer := NewDeployer(DeployerConfig{
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}),
		OSS:         store,
		AgentFSDir:  agentFSDir,
	})
	err := deployer.DeployWorkerConfig(ctx, WorkerDeployRequest{
		Name:        "alice",
		MatrixToken: "matrix-token",
		GatewayKey:  "gateway-key",
		IsUpdate:    true,
		Spec: v1beta1.WorkerSpec{
			Runtime: "hermes",
			Soul:    "OVERRIDDEN SOUL FROM INLINE",
		},
	})
	if err != nil {
		t.Fatalf("DeployWorkerConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/alice/SOUL.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "OVERRIDDEN SOUL FROM INLINE") {
		t.Fatalf("SOUL.md did not contain inline content: %s", got)
	}
	if strings.Contains(string(got), "ORIGINAL SOUL FROM PACKAGE") {
		t.Fatalf("SOUL.md still contains package seed content: %s", got)
	}
}

func TestDeployWorkerConfigMergesMcporterConfigPreservingExternalMCP(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store := ossfake.NewMemory()
	existing := []byte(`{
  "mcpServers": {
    "github": {
      "url": "https://gw.example.com/mcp-servers/github/mcp",
      "transport": "http",
      "headers": {"Authorization": "Bearer OLD"}
    },
    "stale-gateway": {
      "url": "https://gw.example.com/mcp-servers/stale-gateway/mcp",
      "transport": "http",
      "headers": {"Authorization": "Bearer OLD"}
    },
    "external": {
      "url": "https://external.example.com/mcp",
      "transport": "sse",
      "headers": {"Authorization": "Bearer EXTERNAL"},
      "custom": true
    }
  }
}`)
	if err := store.PutObject(ctx, "agents/alice/config/mcporter.json", existing); err != nil {
		t.Fatal(err)
	}

	deployer := NewDeployer(DeployerConfig{
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{AIGatewayURL: "https://gw.example.com"}),
		OSS:         store,
		AgentFSDir:  filepath.Join(tmp, "agents"),
	})
	err := deployer.DeployWorkerConfig(ctx, WorkerDeployRequest{
		Name:       "alice",
		GatewayKey: "NEW",
		McpServers: []v1beta1.MCPServer{
			{Name: "github", URL: "https://gw.example.com/mcp-servers/github/mcp"},
			{Name: "jira", URL: "https://gw.example.com/mcp-servers/jira/mcp", Transport: "sse"},
		},
	})
	if err != nil {
		t.Fatalf("DeployWorkerConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/alice/config/mcporter.json")
	if err != nil {
		t.Fatal(err)
	}

	var decoded map[string]map[string]map[string]interface{}
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("invalid mcporter JSON: %v", err)
	}
	servers := decoded["mcpServers"]
	if len(servers) != 3 {
		t.Fatalf("servers=%v, want github+jira+external", servers)
	}
	if _, ok := servers["stale-gateway"]; ok {
		t.Fatalf("stale current-gateway MCP should have been removed: %v", servers)
	}
	if servers["github"]["headers"].(map[string]interface{})["Authorization"] != "Bearer NEW" {
		t.Fatalf("github should be overwritten by CR config: %v", servers["github"])
	}
	if servers["jira"]["transport"] != "sse" {
		t.Fatalf("jira transport=%v, want sse", servers["jira"]["transport"])
	}
	if servers["external"]["headers"].(map[string]interface{})["Authorization"] != "Bearer EXTERNAL" {
		t.Fatalf("external MCP should be preserved: %v", servers["external"])
	}
	if servers["external"]["custom"] != true {
		t.Fatalf("external MCP custom fields should be preserved: %v", servers["external"])
	}
}

func TestDeployMemberRuntimeConfigWritesAgentScopedYaml(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider:           "oss",
			StorageBucket:             "agentteams-storage",
			StorageEndpoint:           "https://oss.example.com",
			AIGatewayURL:              "https://aigw.example.com",
			AgentIdentityDataEndpoint: "agentidentitydata.cn-beijing.aliyuncs.com",
		},
	})
	state := "Running"

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:              "worker-cr-a",
		RuntimeName:       "worker-a",
		Runtime:           "qwenpaw",
		Role:              "worker",
		Generation:        12,
		MatrixUserID:      "@worker-a:matrix.local",
		PersonalRoomID:    "!worker-dm:matrix.local",
		TeamName:          "demo-team",
		TeamRoomID:        "!team:matrix.local",
		LeaderName:        "leader",
		LeaderRuntimeName: "leader-runtime",
		LeaderDMRoomID:    "!leader-dm:matrix.local",
		TeamAdminName:     "admin",
		TeamAdminMatrixID: "@admin:matrix.local",
		TeamMembers: []RuntimeConfigTeamMember{{
			Name:           "leader",
			RuntimeName:    "leader-runtime",
			Role:           "team_leader",
			MatrixUserID:   "@leader-runtime:matrix.local",
			PersonalRoomID: "!leader-dm:matrix.local",
		}, {
			Name:           "worker-cr-a",
			RuntimeName:    "worker-a",
			Role:           "worker",
			MatrixUserID:   "@worker-a:matrix.local",
			PersonalRoomID: "!worker-dm:matrix.local",
		}, {
			Name:           "qa",
			RuntimeName:    "qa-runtime",
			Role:           "worker",
			MatrixUserID:   "@qa-runtime:matrix.local",
			PersonalRoomID: "!qa-dm:matrix.local",
		}, {
			Name:         "human-coord",
			Role:         "coordinator",
			MatrixUserID: "@human:matrix.local",
		}},
		Spec: v1beta1.WorkerSpec{
			Model:   "qwen-plus",
			Package: "nacos://registry/ns/dev-worker?version=1.2.0",
			Skills:  []string{"competition-skill", "shared-skill"},
			RemoteSkills: []v1beta1.RemoteSkillSource{{
				Source: "nacos://registry/ns",
				Skills: []v1beta1.RemoteSkill{{Name: "shared-skill"}, {Name: "remote-skill"}},
			}},
			Identity: "frontend specialist",
			Soul:     "build accessible user interfaces",
			Agents:   "follow the project workflow",
			AgentIdentity: &v1beta1.AgentIdentitySpec{
				WorkloadIdentityName: "wi-worker-a",
			},
			CredentialBindings: []v1beta1.CredentialBinding{{
				CredentialRef: v1beta1.CredentialRef{
					TokenVaultName:               "default",
					APIKeyCredentialProviderName: "GITHUB_TOKEN",
				},
				ToolWhitelist: []string{"gh"},
			}},
			McpServers: []v1beta1.MCPServer{{
				Name:      "github",
				URL:       "https://aigw.example.com/mcp-servers/github/mcp",
				Transport: "http",
			}},
			ChannelPolicy: &v1beta1.ChannelPolicySpec{
				GroupAllowExtra: []string{"@leader:matrix.local"},
				DmDenyExtra:     []string{"@blocked:matrix.local"},
			},
			State: &state,
		},
	})
	if err != nil {
		t.Fatalf("DeployMemberRuntimeConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/worker-a/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, secret := range []string{"matrix-token", "gateway-key", "storage-secret", "Authorization"} {
		if strings.Contains(text, secret) {
			t.Fatalf("runtime.yaml leaked secret-like content %q:\n%s", secret, text)
		}
	}

	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	if got, want := fmt.Sprint(doc["kind"]), "MemberRuntimeConfig"; got != want {
		t.Fatalf("kind=%q, want %q", got, want)
	}
	member := doc["member"].(map[string]any)
	if got := fmt.Sprint(member["name"]); got != "worker-cr-a" {
		t.Fatalf("member.name=%q", got)
	}
	if got := fmt.Sprint(member["runtimeName"]); got != "worker-a" {
		t.Fatalf("member.runtimeName=%q", got)
	}
	team := doc["team"].(map[string]any)
	members := team["members"].([]any)
	if len(members) != 4 {
		t.Fatalf("team.members len=%d, want 4: %#v", len(members), members)
	}
	memberByName := map[string]map[string]any{}
	for _, item := range members {
		entry := item.(map[string]any)
		memberByName[fmt.Sprint(entry["name"])] = entry
	}
	if got := fmt.Sprint(memberByName["leader"]["runtimeName"]); got != "leader-runtime" {
		t.Fatalf("leader runtimeName=%q", got)
	}
	if got := fmt.Sprint(memberByName["worker-cr-a"]["personalRoomId"]); got != "!worker-dm:matrix.local" {
		t.Fatalf("worker personalRoomId=%q", got)
	}
	if got := fmt.Sprint(memberByName["qa"]["matrixUserId"]); got != "@qa-runtime:matrix.local" {
		t.Fatalf("qa matrixUserId=%q", got)
	}
	if _, ok := memberByName["human-coord"]["runtimeName"]; ok {
		t.Fatalf("human coordinator should not have runtimeName: %#v", memberByName["human-coord"])
	}

	desired := doc["desired"].(map[string]any)
	skills := desired["skills"].([]any)
	if got := fmt.Sprint(skills); got != "[competition-skill shared-skill remote-skill]" {
		t.Fatalf("desired.skills=%s", got)
	}
	model := desired["model"].(map[string]any)
	if got := fmt.Sprint(model["model"]); got != "qwen-plus" {
		t.Fatalf("desired.model.model=%q", got)
	}
	if got := fmt.Sprint(model["gatewayUrl"]); got != "https://aigw.example.com" {
		t.Fatalf("desired.model.gatewayUrl=%q", got)
	}
	// This deployer has no AgentConfig, so capability projection is skipped:
	// input must be omitted (omitempty) instead of leaking a nil list.
	if _, ok := model["input"]; ok {
		t.Fatalf("desired.model.input should be omitted without AgentConfig: %#v", model)
	}
	inlineConfig := desired["inlineConfig"].(map[string]any)
	if got := fmt.Sprint(inlineConfig["identity"]); got != "frontend specialist" {
		t.Fatalf("desired.inlineConfig.identity=%q", got)
	}
	if got := fmt.Sprint(inlineConfig["soul"]); got != "build accessible user interfaces" {
		t.Fatalf("desired.inlineConfig.soul=%q", got)
	}
	if got := fmt.Sprint(inlineConfig["agents"]); got != "follow the project workflow" {
		t.Fatalf("desired.inlineConfig.agents=%q", got)
	}
	agentPackage := desired["agentPackage"].(map[string]any)
	if got := fmt.Sprint(agentPackage["ref"]); got != "nacos://registry/ns/dev-worker?version=1.2.0" {
		t.Fatalf("desired.agentPackage.ref=%q", got)
	}
	servers := desired["mcpServers"].([]any)
	if len(servers) != 1 || fmt.Sprint(servers[0].(map[string]any)["name"]) != "github" {
		t.Fatalf("desired.mcpServers=%#v", servers)
	}
	policy := desired["channelPolicy"].(map[string]any)
	if got := fmt.Sprint(policy["dmDenyExtra"]); !strings.Contains(got, "@blocked:matrix.local") {
		t.Fatalf("desired.channelPolicy=%#v", policy)
	}
	if _, ok := desired["outputSanitize"]; ok {
		t.Fatalf("desired.outputSanitize should not be generated: %#v", desired["outputSanitize"])
	}
	if _, ok := desired["agentIdentityData"]; ok {
		t.Fatalf("desired.agentIdentityData should not be generated: %#v", desired["agentIdentityData"])
	}
	if _, ok := doc["agentIdentity"]; ok {
		t.Fatalf("top-level agentIdentity should not be generated: %#v", doc["agentIdentity"])
	}
	if _, ok := doc["credentialBindings"]; ok {
		t.Fatalf("top-level credentialBindings should not be generated: %#v", doc["credentialBindings"])
	}
	agentIdentity := desired["agentIdentity"].(map[string]any)
	if got := fmt.Sprint(agentIdentity["workloadIdentityName"]); got != "wi-worker-a" {
		t.Fatalf("desired.agentIdentity.workloadIdentityName=%q", got)
	}
	bindings := desired["credentialBindings"].([]any)
	if len(bindings) != 1 {
		t.Fatalf("desired.credentialBindings len=%d", len(bindings))
	}
	bindingRef := bindings[0].(map[string]any)["credentialRef"].(map[string]any)
	if got := fmt.Sprint(bindingRef["tokenVaultName"]); got != "default" {
		t.Fatalf("credentialRef.tokenVaultName=%q", got)
	}
	if got := fmt.Sprint(bindingRef["apiKeyCredentialProviderName"]); got != "GITHUB_TOKEN" {
		t.Fatalf("credentialRef.apiKeyCredentialProviderName=%q", got)
	}
	whitelist := bindings[0].(map[string]any)["toolWhitelist"].([]any)
	if len(whitelist) != 1 || fmt.Sprint(whitelist[0]) != "gh" {
		t.Fatalf("credentialBindings[0].toolWhitelist=%#v", whitelist)
	}

	agentIdentityData := doc["agentIdentityData"].(map[string]any)
	if got := fmt.Sprint(agentIdentityData["endpoint"]); got != "agentidentitydata.cn-beijing.aliyuncs.com" {
		t.Fatalf("agentIdentityData.endpoint=%q", got)
	}
	if _, ok := agentIdentityData["region"]; ok {
		t.Fatalf("agentIdentityData.region should not be generated: %#v", agentIdentityData["region"])
	}

	credentials := doc["credentials"].(map[string]any)
	if got := fmt.Sprint(credentials["gatewayKeyEnv"]); got != "AGENTTEAMS_WORKER_GATEWAY_KEY" {
		t.Fatalf("credentials.gatewayKeyEnv=%q", got)
	}
	if got := fmt.Sprint(credentials["serviceAccountTokenPath"]); got != "/var/run/secrets/agentteams/token" {
		t.Fatalf("credentials.serviceAccountTokenPath=%q", got)
	}
	if _, ok := credentials["agentIdentityDataSTS"]; ok {
		t.Fatalf("credentials.agentIdentityDataSTS should not be generated: %#v", credentials["agentIdentityDataSTS"])
	}
	if _, ok := credentials["purpose"]; ok {
		t.Fatalf("credentials.purpose should not be generated: %#v", credentials["purpose"])
	}
	storage := doc["storage"].(map[string]any)
	if got := fmt.Sprint(storage["memberPrefix"]); got != "agents/worker-a" {
		t.Fatalf("storage.memberPrefix=%q", got)
	}
}

func TestDeployMemberRuntimeConfigUsesRequestGatewayURL(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			AIGatewayURL: "https://global-aigw.example.com",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:         "worker-cr-a",
		RuntimeName:  "worker-a",
		Runtime:      "qwenpaw",
		Role:         "worker",
		Spec:         v1beta1.WorkerSpec{Model: "qwen3.7-max"},
		AIGatewayURL: "https://provider-aigw.example.com/default",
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
	if got := fmt.Sprint(model["gatewayUrl"]); got != "https://provider-aigw.example.com/default" {
		t.Fatalf("desired.model.gatewayUrl=%q", got)
	}
}

func TestDeployMemberRuntimeConfigOmitsDesiredModelForNativeConfig(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "edge-worker",
		RuntimeName: "edge-worker",
		Runtime:     "claude-code",
		Spec: v1beta1.WorkerSpec{
			Model:   "native-config",
			Package: "oss://agents/edge/packages/demo.zip",
		},
		GatewayKey:   "gateway-key",
		AIGatewayURL: "https://aigw.example.com",
	})
	if err != nil {
		t.Fatalf("DeployMemberRuntimeConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/edge-worker/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	desired := doc["desired"].(map[string]any)
	if _, ok := desired["model"]; ok {
		t.Fatalf("desired.model should be omitted for native-config: %#v", desired["model"])
	}
	agentPackage := desired["agentPackage"].(map[string]any)
	if got := fmt.Sprint(agentPackage["ref"]); got != "oss://agents/edge/packages/demo.zip" {
		t.Fatalf("desired.agentPackage.ref=%q", got)
	}
}

func TestDeployMemberRuntimeConfigProjectsResolvedSubagentModel(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:          "worker-cr-a",
		RuntimeName:   "worker-a",
		Runtime:       "qwenpaw",
		Role:          "worker",
		Spec:          v1beta1.WorkerSpec{Model: "qwen-plus"},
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
	slot, ok := desired["subagentModel"].(map[string]any)
	if !ok {
		t.Fatalf("desired.subagentModel missing: %#v", desired["subagentModel"])
	}
	if got := fmt.Sprint(slot["providerId"]); got != "agentteams-gateway" {
		t.Fatalf("desired.subagentModel.providerId=%q", got)
	}
	if got := fmt.Sprint(slot["model"]); got != "qwen3.6-flash" {
		t.Fatalf("desired.subagentModel.model=%q", got)
	}
}

func TestDeployMemberRuntimeConfigOmitsSubagentModelWhenEmpty(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Role:        "worker",
		Spec:        v1beta1.WorkerSpec{Model: "qwen-plus"},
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
	if _, ok := desired["subagentModel"]; ok {
		t.Fatalf("desired.subagentModel should be omitted when empty: %#v", desired["subagentModel"])
	}
}

func TestDeployMemberRuntimeConfigRejectsCredentialBindingsWithoutWorkloadIdentity(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
			CredentialBindings: []v1beta1.CredentialBinding{{
				CredentialRef: v1beta1.CredentialRef{
					TokenVaultName:               "default",
					APIKeyCredentialProviderName: "GITHUB_TOKEN",
				},
			}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "agentIdentity.workloadIdentityName is required") {
		t.Fatalf("expected missing workload identity error, got %v", err)
	}
}

func TestDeployMemberRuntimeConfigOmitsAgentIdentityDataWithoutCredentialBindings(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			AgentIdentityDataEndpoint: "agentidentitydata.cn-beijing.aliyuncs.com",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
		},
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
	if _, ok := doc["agentIdentityData"]; ok {
		t.Fatalf("agentIdentityData should not be generated without credentialBindings: %#v", doc["agentIdentityData"])
	}
}

func serviceBoolPtr(v bool) *bool { return &v }

func TestDeployMemberRuntimeConfigProjectsDingTalkChannel(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
			Channels: &v1beta1.ChannelsSpec{
				DingTalk: &v1beta1.DingTalkChannelSpec{
					Enabled:          serviceBoolPtr(true),
					ClientID:         "demo-client-id",
					ClientSecret:     "test-client-secret",
					RobotCode:        "demo-robot-code",
					ShowThinking:     true,
					ShowToolCalls:    false,
					StreamingEnabled: true,
					MessageType:      "card",
					CardTemplateID:   "card-template-1",
				},
			},
		},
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
	channels := desired["channels"].(map[string]any)
	dingtalk := channels["dingtalk"].(map[string]any)

	assertRuntimeField := func(key string, want any) {
		t.Helper()
		if got := dingtalk[key]; got != want {
			t.Fatalf("dingtalk.%s=%#v, want %#v; all=%#v", key, got, want, dingtalk)
		}
	}
	assertRuntimeField("enabled", true)
	assertRuntimeField("client_id", "demo-client-id")
	assertRuntimeField("client_secret", "test-client-secret")
	assertRuntimeField("robot_code", "demo-robot-code")
	assertRuntimeField("filter_thinking", false)
	assertRuntimeField("filter_tool_messages", true)
	assertRuntimeField("streaming_enabled", true)
	assertRuntimeField("message_type", "card")
	assertRuntimeField("card_template_id", "card-template-1")
	assertRuntimeField("card_template_key", "content")
	assertRuntimeField("card_auto_layout", false)
}

func TestDeployMemberRuntimeConfigProjectsDingTalkDisabled(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
			Channels: &v1beta1.ChannelsSpec{
				DingTalk: &v1beta1.DingTalkChannelSpec{Enabled: serviceBoolPtr(false)},
			},
		},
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
	channels := desired["channels"].(map[string]any)
	dingtalk := channels["dingtalk"].(map[string]any)
	if got := dingtalk["enabled"]; got != false {
		t.Fatalf("dingtalk.enabled=%#v, want false", got)
	}
	if _, ok := dingtalk["client_secret"]; ok {
		t.Fatalf("disabled DingTalk must not include client_secret: %#v", dingtalk)
	}
}

func TestDeployMemberRuntimeConfigProjectsMatrixChannel(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
			Channels: &v1beta1.ChannelsSpec{
				Matrix: &v1beta1.MatrixChannelSpec{
					ShowThinking:  true,
					ShowToolCalls: false,
				},
			},
		},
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
	channels := desired["channels"].(map[string]any)
	matrix := channels["matrix"].(map[string]any)

	assertRuntimeField := func(key string, want any) {
		t.Helper()
		if got := matrix[key]; got != want {
			t.Fatalf("matrix.%s=%#v, want %#v; all=%#v", key, got, want, matrix)
		}
	}
	assertRuntimeField("filter_thinking", false)
	assertRuntimeField("filter_tool_messages", true)
}

func TestDeployMemberRuntimeConfigOmitsMatrixChannelWhenUnset(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
		},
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
	if channels, ok := desired["channels"]; ok {
		t.Fatalf("channels must be omitted when no channel is configured: %#v", channels)
	}
}

func TestDeployMemberRuntimeConfigRejectsInvalidEnabledDingTalkChannel(t *testing.T) {
	cases := []struct {
		name     string
		spec     v1beta1.DingTalkChannelSpec
		wantText string
	}{
		{
			name:     "missing client id",
			spec:     v1beta1.DingTalkChannelSpec{Enabled: serviceBoolPtr(true), ClientSecret: "test-client-secret"},
			wantText: "clientId",
		},
		{
			name:     "missing client secret",
			spec:     v1beta1.DingTalkChannelSpec{Enabled: serviceBoolPtr(true), ClientID: "demo-client-id"},
			wantText: "clientSecret",
		},
		{
			name:     "invalid message type",
			spec:     v1beta1.DingTalkChannelSpec{Enabled: serviceBoolPtr(true), ClientID: "demo-client-id", ClientSecret: "test-client-secret", MessageType: "plain"},
			wantText: "messageType",
		},
		{
			name:     "card missing template id",
			spec:     v1beta1.DingTalkChannelSpec{Enabled: serviceBoolPtr(true), ClientID: "demo-client-id", ClientSecret: "test-client-secret", MessageType: "card"},
			wantText: "cardTemplateId",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := ossfake.NewMemory()
			deployer := NewDeployer(DeployerConfig{OSS: store})

			err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
				Name:        "worker-cr-a",
				RuntimeName: "worker-a",
				Runtime:     "qwenpaw",
				Spec: v1beta1.WorkerSpec{
					Model: "qwen-plus",
					Channels: &v1beta1.ChannelsSpec{
						DingTalk: &tc.spec,
					},
				},
			})
			if err == nil {
				t.Fatal("DeployMemberRuntimeConfig succeeded with invalid enabled DingTalk config")
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error=%q, want %s validation", err, tc.wantText)
			}
			if strings.Contains(err.Error(), "test-client-secret") {
				t.Fatalf("error leaked clientSecret: %q", err)
			}
			if _, getErr := store.GetObject(ctx, "agents/worker-a/runtime/runtime.yaml"); !os.IsNotExist(getErr) {
				t.Fatalf("invalid config wrote runtime.yaml, get err=%v", getErr)
			}
		})
	}
}

func TestDeployMemberRuntimeConfigProjectsRemoteManagedLocalFields(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider: "oss",
			StorageBucket:   "agentteams-storage",
			StorageEndpoint: "https://oss.example.com",
			AIGatewayURL:    "https://default-gateway.example.com/default",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:                  "edge-worker-cr",
		RuntimeName:           "claude-local",
		Runtime:               "remote-managed-local",
		Role:                  "standalone",
		Generation:            3,
		MatrixUserID:          "@claude-local:matrix.local",
		PersonalRoomID:        "!worker-dm:matrix.local",
		MatrixAccessToken:     "matrix-access-token",
		GatewayKey:            "gateway-key",
		AIGatewayURL:          "http://aigw.internal/v1/claude",
		SkillRegistryURL:      "nacos://market.agentteams.io:80/public",
		SkillRegistryAuthType: "sts-agentteams",
		Spec: v1beta1.WorkerSpec{
			Model:   "claude-sonnet-4",
			Package: "oss://agents/claude-local/packages/demo.zip",
		},
	})
	if err != nil {
		t.Fatalf("DeployMemberRuntimeConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/claude-local/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	member := doc["member"].(map[string]any)
	if got := fmt.Sprint(member["runtime"]); got != "remote-managed-local" {
		t.Fatalf("member.runtime=%q", got)
	}
	matrix := doc["matrix"].(map[string]any)
	if got := fmt.Sprint(matrix["accessToken"]); got != "matrix-access-token" {
		t.Fatalf("matrix.accessToken=%q", got)
	}
	desired := doc["desired"].(map[string]any)
	model := desired["model"].(map[string]any)
	if got := fmt.Sprint(model["gatewayUrl"]); got != "http://aigw.internal/v1/claude" {
		t.Fatalf("desired.model.gatewayUrl=%q", got)
	}
	if got := fmt.Sprint(model["gatewayKey"]); got != "gateway-key" {
		t.Fatalf("desired.model.gatewayKey=%q", got)
	}
	skillRegistry := desired["skillRegistry"].(map[string]any)
	if got := fmt.Sprint(skillRegistry["provider"]); got != "nacos" {
		t.Fatalf("desired.skillRegistry.provider=%q", got)
	}
	if got := fmt.Sprint(skillRegistry["url"]); got != "nacos://market.agentteams.io:80/public" {
		t.Fatalf("desired.skillRegistry.url=%q", got)
	}
	if got := fmt.Sprint(skillRegistry["authType"]); got != "sts-agentteams" {
		t.Fatalf("desired.skillRegistry.authType=%q", got)
	}
}

func TestMergeMemberRuntimeTeamContextPreservesRemoteManagedSecrets(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})
	key := "agents/claude-local/runtime/runtime.yaml"
	if err := store.PutObject(ctx, key, []byte(`
apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
metadata:
  generation: 3
  updatedAt: "2026-06-10T12:00:00Z"
member:
  name: edge-worker-cr
  runtimeName: claude-local
  role: standalone
  runtime: remote-managed-local
  matrixUserId: "@claude-local:matrix.local"
  personalRoomId: "!worker-dm:matrix.local"
matrix:
  accessToken: matrix-access-token
desired:
  model:
    providerId: agentteams-gateway
    model: claude-sonnet-4
    gatewayUrl: http://aigw.internal/v1/claude
    gatewayKey: gateway-key
  agentPackage:
    ref: oss://agents/claude-local/packages/demo.zip
  state: Running
storage:
  provider: oss
  bucket: agentteams-storage
  endpoint: https://oss.example.com
  sharedPrefix: shared
  globalSharedPrefix: shared
  memberPrefix: agents/claude-local
credentials:
  matrixTokenEnv: AGENTTEAMS_WORKER_MATRIX_TOKEN
  gatewayKeyEnv: AGENTTEAMS_WORKER_GATEWAY_KEY
  storageAccessKeyEnv: AGENTTEAMS_FS_ACCESS_KEY
  storageSecretKeyEnv: AGENTTEAMS_FS_SECRET_KEY
  serviceAccountTokenPath: /var/run/secrets/kubernetes.io/serviceaccount/token
`)); err != nil {
		t.Fatal(err)
	}

	err := deployer.MergeMemberRuntimeTeamContext(ctx, MemberRuntimeConfigDeployRequest{
		Name:              "edge-worker-cr",
		RuntimeName:       "claude-local",
		Role:              "worker",
		Generation:        4,
		MatrixUserID:      "@claude-local:matrix.local",
		PersonalRoomID:    "!worker-dm:matrix.local",
		TeamName:          "demo-team",
		TeamRoomID:        "!team:matrix.local",
		LeaderName:        "leader-cr",
		LeaderRuntimeName: "leader-runtime",
		LeaderDMRoomID:    "!leader-dm:matrix.local",
		TeamAdminName:     "admin",
		TeamAdminMatrixID: "@admin:matrix.local",
		TeamMembers: []RuntimeConfigTeamMember{{
			Name:           "leader-cr",
			RuntimeName:    "leader-runtime",
			Role:           "team_leader",
			MatrixUserID:   "@leader-runtime:matrix.local",
			PersonalRoomID: "!leader-dm:matrix.local",
		}, {
			Name:           "edge-worker-cr",
			RuntimeName:    "claude-local",
			Role:           "worker",
			MatrixUserID:   "@claude-local:matrix.local",
			PersonalRoomID: "!worker-dm:matrix.local",
		}},
	})
	if err != nil {
		t.Fatalf("MergeMemberRuntimeTeamContext failed: %v", err)
	}

	got, err := store.GetObject(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	member := doc["member"].(map[string]any)
	if got := fmt.Sprint(member["runtime"]); got != "remote-managed-local" {
		t.Fatalf("member.runtime=%q, want remote-managed-local", got)
	}
	if got := fmt.Sprint(member["role"]); got != "worker" {
		t.Fatalf("member.role=%q, want worker", got)
	}
	matrix := doc["matrix"].(map[string]any)
	if got := fmt.Sprint(matrix["accessToken"]); got != "matrix-access-token" {
		t.Fatalf("matrix.accessToken=%q", got)
	}
	desired := doc["desired"].(map[string]any)
	model := desired["model"].(map[string]any)
	if got := fmt.Sprint(model["gatewayUrl"]); got != "http://aigw.internal/v1/claude" {
		t.Fatalf("desired.model.gatewayUrl=%q", got)
	}
	if got := fmt.Sprint(model["gatewayKey"]); got != "gateway-key" {
		t.Fatalf("desired.model.gatewayKey=%q", got)
	}
	team := doc["team"].(map[string]any)
	if got := fmt.Sprint(team["teamRoomId"]); got != "!team:matrix.local" {
		t.Fatalf("team.teamRoomId=%q", got)
	}
	members := team["members"].([]any)
	if len(members) != 2 {
		t.Fatalf("team.members len=%d, want 2: %#v", len(members), members)
	}
	storage := doc["storage"].(map[string]any)
	if got := fmt.Sprint(storage["sharedPrefix"]); got != "teams/demo-team/shared" {
		t.Fatalf("storage.sharedPrefix=%q", got)
	}
	if got := fmt.Sprint(storage["memberPrefix"]); got != "agents/claude-local" {
		t.Fatalf("storage.memberPrefix=%q", got)
	}
}

func TestDeployMemberRuntimeConfigPreservesExistingTeamContextForStandaloneUpdate(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider: "oss",
			StorageBucket:   "agentteams-storage",
			StorageEndpoint: "https://oss.example.com",
			AIGatewayURL:    "https://aigw.example.com",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:              "leader-cr",
		RuntimeName:       "leader-runtime",
		Runtime:           "qwenpaw",
		Role:              "team_leader",
		Generation:        1,
		MatrixUserID:      "@leader-runtime:matrix.local",
		PersonalRoomID:    "!leader-dm:matrix.local",
		TeamName:          "demo-team",
		TeamRoomID:        "!team:matrix.local",
		LeaderName:        "leader-cr",
		LeaderRuntimeName: "leader-runtime",
		LeaderDMRoomID:    "!leader-dm:matrix.local",
		TeamAdminName:     "admin",
		TeamAdminMatrixID: "@admin:matrix.local",
		TeamMembers: []RuntimeConfigTeamMember{{
			Name:           "leader-cr",
			RuntimeName:    "leader-runtime",
			Role:           "team_leader",
			MatrixUserID:   "@leader-runtime:matrix.local",
			PersonalRoomID: "!leader-dm:matrix.local",
		}, {
			Name:           "worker-cr",
			RuntimeName:    "worker-runtime",
			Role:           "worker",
			MatrixUserID:   "@worker-runtime:matrix.local",
			PersonalRoomID: "!worker-dm:matrix.local",
		}},
		Spec: v1beta1.WorkerSpec{
			Model:   "qwen-plus",
			Package: "oss://packages/leader-v1.tar.gz",
		},
	})
	if err != nil {
		t.Fatalf("initial DeployMemberRuntimeConfig failed: %v", err)
	}

	err = deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:           "leader-cr",
		RuntimeName:    "leader-runtime",
		Runtime:        "qwenpaw",
		Role:           "standalone",
		Generation:     2,
		MatrixUserID:   "@leader-runtime:matrix.local",
		PersonalRoomID: "!leader-dm:matrix.local",
		Spec: v1beta1.WorkerSpec{
			Model:   "qwen-plus",
			Package: "oss://packages/leader-v2.tar.gz",
		},
	})
	if err != nil {
		t.Fatalf("standalone update DeployMemberRuntimeConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/leader-runtime/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	member := doc["member"].(map[string]any)
	if got := fmt.Sprint(member["role"]); got != "team_leader" {
		t.Fatalf("member.role=%q, want team_leader\n%s", got, text)
	}
	desired := doc["desired"].(map[string]any)
	agentPackage := desired["agentPackage"].(map[string]any)
	if got := fmt.Sprint(agentPackage["ref"]); got != "oss://packages/leader-v2.tar.gz" {
		t.Fatalf("desired.agentPackage.ref=%q, want v2", got)
	}
	team := doc["team"].(map[string]any)
	members := team["members"].([]any)
	if len(members) != 2 {
		t.Fatalf("team.members len=%d, want 2: %#v", len(members), members)
	}
	storage := doc["storage"].(map[string]any)
	if got := fmt.Sprint(storage["sharedPrefix"]); got != "teams/demo-team/shared" {
		t.Fatalf("storage.sharedPrefix=%q, want teams/demo-team/shared", got)
	}
}

func TestDeployMemberRuntimeConfigDropsExistingTeamContextWhenRequested(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider: "oss",
			StorageBucket:   "agentteams-storage",
			StorageEndpoint: "https://oss.example.com",
		},
	})

	if err := store.PutObject(ctx, "agents/worker-a/runtime/runtime.yaml", []byte(`
apiVersion: agentteams.io/v1beta1
kind: MemberRuntimeConfig
team:
  name: old-team
  teamRoomId: "!old-team:matrix.local"
member:
  runtimeName: worker-a
  role: worker
desired:
  state: Running
storage:
  sharedPrefix: teams/old-team/shared
  globalSharedPrefix: shared
  memberPrefix: agents/worker-a
credentials: {}
`)); err != nil {
		t.Fatal(err)
	}

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:            "worker-a",
		RuntimeName:     "worker-a",
		Runtime:         "qwenpaw",
		Role:            "standalone",
		DropTeamContext: true,
		Spec:            v1beta1.WorkerSpec{Model: "qwen-plus"},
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
	if _, ok := doc["team"]; ok {
		t.Fatalf("runtime.yaml still has team context:\n%s", got)
	}
	member := doc["member"].(map[string]any)
	if got := fmt.Sprint(member["role"]); got != "standalone" {
		t.Fatalf("member.role=%q, want standalone", got)
	}
	storage := doc["storage"].(map[string]any)
	if got := fmt.Sprint(storage["sharedPrefix"]); got != "shared" {
		t.Fatalf("storage.sharedPrefix=%q, want shared", got)
	}
}

func TestCleanupOSSDataDeletesAgentAndRuntimeConfig(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	if err := store.PutObject(ctx, "agents/worker-a/AGENTS.md", []byte("agent")); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, "agents/worker-a/runtime/runtime.yaml", []byte("runtime")); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, "agents/other/runtime/runtime.yaml", []byte("other")); err != nil {
		t.Fatal(err)
	}

	if err := deployer.CleanupOSSData(ctx, "worker-a"); err != nil {
		t.Fatalf("CleanupOSSData: %v", err)
	}
	if _, err := store.GetObject(ctx, "agents/worker-a/AGENTS.md"); !os.IsNotExist(err) {
		t.Fatalf("agents/worker-a/AGENTS.md err=%v, want not exist", err)
	}
	if _, err := store.GetObject(ctx, "agents/worker-a/runtime/runtime.yaml"); !os.IsNotExist(err) {
		t.Fatalf("worker runtime.yaml err=%v, want not exist", err)
	}
	if _, err := store.GetObject(ctx, "agents/other/runtime/runtime.yaml"); err != nil {
		t.Fatalf("other runtime.yaml should remain: %v", err)
	}
}

func TestDeployMemberRuntimeConfigRequiresOSSClient(t *testing.T) {
	ctx := context.Background()
	deployer := NewDeployer(DeployerConfig{})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Spec: v1beta1.WorkerSpec{
			Model: "qwen-plus",
		},
	})
	if err == nil {
		t.Fatal("DeployMemberRuntimeConfig succeeded without OSS client")
	}
	if !strings.Contains(err.Error(), "OSS") {
		t.Fatalf("error %q does not mention OSS", err)
	}
}

func TestDeployMemberRuntimeConfigProjectsVisionInputForKnownMultimodalModel(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{
			DefaultModel: "qwen3.6-plus",
		}),
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider: "oss",
			StorageBucket:   "agentteams-storage",
			StorageEndpoint: "https://oss.example.com",
			AIGatewayURL:    "https://aigw.example.com",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-a",
		RuntimeName: "worker-a",
		Runtime:     "qwenpaw",
		Role:        "worker",
		Generation:  3,
		Spec: v1beta1.WorkerSpec{
			Model: "qwen3.6-plus",
		},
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
	if got := fmt.Sprint(model["model"]); got != "qwen3.6-plus" {
		t.Fatalf("desired.model.model=%q", got)
	}
	input, ok := model["input"].([]any)
	if !ok {
		t.Fatalf("desired.model.input missing for vision model: %#v", model)
	}
	// qwen3.6-plus is a multimodal preset → input must include image so the
	// QwenPaw worker registers explicit supports_image/supports_multimodal.
	hasImage := false
	for _, item := range input {
		if fmt.Sprint(item) == "image" {
			hasImage = true
		}
	}
	if !hasImage {
		t.Fatalf("desired.model.input=%v, want [text image]", input)
	}
}

func TestDeployMemberRuntimeConfigProjectsTextInputForTextOnlyModel(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		OSS: store,
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{
			DefaultModel: "deepseek-chat",
		}),
		RuntimeProjection: RuntimeProjectionConfig{
			StorageProvider: "oss",
			StorageBucket:   "agentteams-storage",
			StorageEndpoint: "https://oss.example.com",
			AIGatewayURL:    "https://aigw.example.com",
		},
	})

	err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
		Name:        "worker-textonly",
		RuntimeName: "worker-textonly",
		Runtime:     "qwenpaw",
		Role:        "worker",
		Generation:  1,
		Spec: v1beta1.WorkerSpec{
			Model: "deepseek-chat",
		},
	})
	if err != nil {
		t.Fatalf("DeployMemberRuntimeConfig failed: %v", err)
	}

	got, err := store.GetObject(ctx, "agents/worker-textonly/runtime/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("runtime.yaml is invalid YAML: %v\n%s", err, got)
	}
	model := doc["desired"].(map[string]any)["model"].(map[string]any)
	input, ok := model["input"].([]any)
	if !ok {
		t.Fatalf("text-only model must project an explicit input (not omit it): %#v", model)
	}
	if len(input) != 1 || fmt.Sprint(input[0]) != "text" {
		t.Fatalf("desired.model.input=%v, want [text]", input)
	}
}

func TestPrepareWorkerDepsWritesObjectStorageLayout(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{OSS: store})

	err := deployer.PrepareWorkerDeps(ctx, WorkerDepsPrepareRequest{
		WorkerName:   "alice",
		TokenSubPath: "instances/alice/token",
		EnvSubPath:   "instances/alice/env",
		DataSubPath:  "instances/alice/data",
		Token:        "sa-token",
		UseToken:     true,
		UseEnv:       true,
		Env: map[string]string{
			"AGENTTEAMS_AUTH_TOKEN_FILE": "/var/run/secrets/agentteams/token",
			"HOME":                       "/workspace",
			"INVALID-KEY":                "ignored",
			"QUOTE":                      "it's ok",
		},
	})
	if err != nil {
		t.Fatalf("PrepareWorkerDeps: %v", err)
	}

	// ListObjects reports names relative to the prefix (production mc ls
	// contract); Stat/GetObject still take full keys.
	wantListed := []string{
		"data/.agentteams-keep",
		"env/env",
		"token/token",
	}
	gotKeys, err := store.ListObjects(ctx, "instances/alice/")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotKeys, "\n") != strings.Join(wantListed, "\n") {
		t.Fatalf("worker deps keys=%v, want %v", gotKeys, wantListed)
	}
	for _, key := range []string{
		"instances/alice/data/.agentteams-keep",
		"instances/alice/env/env",
		"instances/alice/token/token",
	} {
		if err := store.Stat(ctx, key); err != nil {
			t.Fatalf("missing %s: %v", key, err)
		}
	}
	token, err := store.GetObject(ctx, "instances/alice/token/token")
	if err != nil {
		t.Fatal(err)
	}
	if string(token) != "sa-token" {
		t.Fatalf("token=%q", token)
	}
	env, err := store.GetObject(ctx, "instances/alice/env/env")
	if err != nil {
		t.Fatal(err)
	}
	text := string(env)
	for _, want := range []string{
		"export AGENTTEAMS_AUTH_TOKEN_FILE='/var/run/secrets/agentteams/token'\n",
		"export HOME='/workspace'\n",
		"export QUOTE='it'\\''s ok'\n",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("env file missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "INVALID-KEY") {
		t.Fatalf("env file should ignore invalid env keys:\n%s", text)
	}
}

// --- Team-skill assign-time materialization (scan ②, #1221) ---

// scanStub is a fixed-verdict skillscan.SkillScanner for materialization tests.
type scanStub struct {
	verdict skillscan.SkillScanVerdict
	err     error
	calls   int
}

func (s *scanStub) ScanSkill(_ context.Context, _ string, _ map[string][]byte) (skillscan.SkillScanVerdict, error) {
	s.calls++
	return s.verdict, s.err
}

func seedTeamSkill(t *testing.T, store *ossfake.Memory, team, skill string, extra map[string]string) {
	t.Helper()
	ctx := context.Background()
	key := "teams/" + team + "/skills/" + skill + "/SKILL.md"
	if err := store.PutObject(ctx, key, []byte("---\nname: "+skill+"\n---\n")); err != nil {
		t.Fatal(err)
	}
	for p, c := range extra {
		if err := store.PutObject(ctx, "teams/"+team+"/skills/"+skill+"/"+p, []byte(c)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPushOnDemandSkillsTeamSkillMaterialized(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	seedTeamSkill(t, store, "alpha", "team-kb", map[string]string{"scripts/run.sh": "echo hi"})
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	if err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"team-kb"}, nil); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if scanner.calls != 1 {
		t.Fatalf("scan ② ran %d times, want 1", scanner.calls)
	}
	// Exact copy landed under the worker's agent dir.
	for _, key := range []string{
		"agents/alice/skills/team-kb/SKILL.md",
		"agents/alice/skills/team-kb/scripts/run.sh",
	} {
		if err := store.Stat(ctx, key); err != nil {
			t.Errorf("missing %s: %v", key, err)
		}
	}
}

func TestPushOnDemandSkillsTeamSkillReUploadExactCopy(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	// An older version with a stale file.
	seedTeamSkill(t, store, "alpha", "team-kb", nil)
	// A stale file in the WORKER copy only (left over from an older skill
	// version): re-materialization must delete it.
	if err := store.PutObject(ctx, "agents/alice/skills/team-kb/stale/old.sh", []byte("old")); err != nil {
		t.Fatal(err)
	}
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})
	if err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"team-kb"}, nil); err != nil {
		t.Fatal(err)
	}
	// The stale worker file (no counterpart in the team source) is removed.
	if err := store.Stat(ctx, "agents/alice/skills/team-kb/stale/old.sh"); err == nil {
		t.Error("stale file survived re-materialization (Remove not applied)")
	}
}

func TestPushOnDemandSkillsTeamSkillBlockedNotCopied(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	seedTeamSkill(t, store, "alpha", "evil-skill", nil)
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{
		Status:   "block",
		Findings: []skillscan.SkillUploadFinding{{RuleID: "malicious.exec", Severity: "CRITICAL", Title: "exec call"}},
	}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"evil-skill"}, nil)
	if err == nil {
		t.Fatal("blocked skill: want warning error")
	}
	if !strings.Contains(err.Error(), "malicious.exec") {
		t.Errorf("error should name the finding: %v", err)
	}
	if err := store.Stat(ctx, "agents/alice/skills/evil-skill/SKILL.md"); err == nil {
		t.Error("blocked skill was copied (gate opened)")
	}
}

func TestPushOnDemandSkillsTeamSkillScanUnavailableFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	seedTeamSkill(t, store, "alpha", "team-kb", nil)

	// (a) no scan backend at all.
	deployerNil := NewDeployer(DeployerConfig{OSS: store})
	if err := deployerNil.PushOnDemandSkills(ctx, "alice", "alpha", []string{"team-kb"}, nil); err == nil {
		t.Error("nil scanner: want fail-closed warning")
	} else if serr := store.Stat(ctx, "agents/alice/skills/team-kb/SKILL.md"); serr == nil {
		t.Error("nil scanner: skill was copied anyway")
	}

	// (b) backend round trip fails.
	scanner := &scanStub{err: errors.New("exec timeout")}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})
	if err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"team-kb"}, nil); err == nil {
		t.Error("scan error: want fail-closed warning")
	} else if serr := store.Stat(ctx, "agents/alice/skills/team-kb/SKILL.md"); serr == nil {
		t.Error("scan error: skill was copied anyway")
	}
}

func TestPushOnDemandSkillsTeamLayerWinsOverBuiltin(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	// The skill exists in the team layer AND is not a builtin. With no
	// executor, the builtin path would fail on a missing copy — a clean
	// pass here proves the team branch handled it (priority team > builtin).
	seedTeamSkill(t, store, "alpha", "dup-skill", nil)
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	if err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"dup-skill"}, nil); err != nil {
		t.Fatalf("team-layer skill misrouted to the builtin path: %v", err)
	}
	if err := store.Stat(ctx, "agents/alice/skills/dup-skill/SKILL.md"); err != nil {
		t.Errorf("team skill not materialized: %v", err)
	}
}

func TestPushOnDemandSkillsNonTeamSkillGoesToBuiltinPath(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	// Team exists but does NOT hold this skill; no builtin copy either;
	// no executor → the builtin path's missing-copy error must surface
	// (proof the skill was not misread as a team skill).
	if err := store.PutObject(ctx, "teams/alpha/.agentteams-keep", []byte{}); err != nil {
		t.Fatal(err)
	}
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"plain-builtin"}, nil)
	if err == nil {
		t.Fatal("non-team skill with no copy: want the builtin-path warning")
	}
	if scanner.calls != 0 {
		t.Errorf("scan ② ran %d times for a non-team skill, want 0", scanner.calls)
	}
}

func TestPushOnDemandSkillsMixedTeamAndBuiltin(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	seedTeamSkill(t, store, "alpha", "team-kb", nil)
	// The builtin skill already has a Worker copy (no executor needed).
	if err := store.PutObject(ctx, "agents/alice/skills/local-tool/SKILL.md", []byte("---\nname: local-tool\n---\n")); err != nil {
		t.Fatal(err)
	}
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	if err := deployer.PushOnDemandSkills(ctx, "alice", "alpha", []string{"team-kb", "local-tool"}, nil); err != nil {
		t.Fatalf("mixed: %v", err)
	}
	if err := store.Stat(ctx, "agents/alice/skills/team-kb/SKILL.md"); err != nil {
		t.Errorf("team skill missing: %v", err)
	}
	if scanner.calls != 1 {
		t.Errorf("scan ② ran %d times, want 1 (team skill only)", scanner.calls)
	}
}

func TestPushOnDemandSkillsStandaloneWorkerIgnoresTeamLayer(t *testing.T) {
	ctx := context.Background()
	store := ossfake.NewMemory()
	seedTeamSkill(t, store, "alpha", "team-kb", nil)
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	deployer := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})

	// teamName "" (standalone/manager): the team layer is never consulted —
	// the skill is treated as builtin and (with no copy) warns.
	if err := deployer.PushOnDemandSkills(ctx, "alice", "", []string{"team-kb"}, nil); err == nil {
		t.Fatal("standalone worker: want the builtin-path warning")
	}
	if scanner.calls != 0 {
		t.Errorf("scan ② ran for a standalone worker, want 0")
	}
}

// countingOSS counts PutObject calls per key (the fake's modTime is
// shared across keys, so it cannot measure single-object rewrites).
type countingOSS struct {
	*ossfake.Memory
	puts map[string]int
}

func (c *countingOSS) PutObject(ctx context.Context, key string, data []byte) error {
	c.puts[key]++
	return c.Memory.PutObject(ctx, key, data)
}

// TestDeployWorkerConfigSkipsIdenticalOpenclawPush: a reconcile pass that
// generates byte-identical openclaw.json must not rewrite the object.
// Each rewrite wakes the worker-side config watcher and reloads the agent
// in place, interrupting in-flight turns for no change (JEV P10).
func TestDeployWorkerConfigSkipsIdenticalOpenclawPush(t *testing.T) {
	ctx := context.Background()
	store := &countingOSS{Memory: ossfake.NewMemory(), puts: map[string]int{}}
	deployer := NewDeployer(DeployerConfig{
		AgentConfig: agentconfig.NewGenerator(agentconfig.Config{}),
		OSS:         store,
		AgentFSDir:  t.TempDir(),
	})
	const key = "agents/alice/openclaw.json"
	req := WorkerDeployRequest{
		Name:        "alice",
		MatrixToken: "matrix-token",
		GatewayKey:  "gateway-key",
	}
	if err := deployer.DeployWorkerConfig(ctx, req); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	if store.puts[key] != 1 {
		t.Fatalf("first deploy must write openclaw.json exactly once, got %d", store.puts[key])
	}
	generated, err := store.GetObject(ctx, key)
	if err != nil || len(generated) == 0 {
		t.Fatalf("first deploy must write openclaw.json: %v", err)
	}

	// A second pass with an identical existing config is a no-op for the
	// openclaw object: no rewrite, no watcher wake, no in-flight reload.
	if err := deployer.DeployWorkerConfig(ctx, req); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if store.puts[key] != 1 {
		t.Fatalf("identical config must not rewrite storage: %d puts, want 1", store.puts[key])
	}
	if got, _ := store.GetObject(ctx, key); string(got) != string(generated) {
		t.Fatal("no-op pass changed the stored config")
	}

	// A changed spec must still be written (no false no-op).
	req.SubagentModel = "qwen-other"
	if err := deployer.DeployWorkerConfig(ctx, req); err != nil {
		t.Fatalf("third deploy (changed spec): %v", err)
	}
	if store.puts[key] != 2 {
		t.Fatalf("changed spec must rewrite storage: %d puts, want 2", store.puts[key])
	}
}

func TestSharedSkillBeforeTeamCreation(t *testing.T) {
	for _, status := range []string{"pass", "block"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			store := ossfake.NewMemory()
			for _, f := range []string{"SKILL.md", "scripts/run.sh"} {
				if err := store.PutObject(ctx, "agents/global/skills/debate-host/"+f, []byte("shared")); err != nil {
					t.Fatal(err)
				}
			}
			scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: status}}
			d := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})
			err := d.PushOnDemandSkills(ctx, "alice", "", []string{"debate-host"}, nil)
			if scanner.calls != 1 || (err == nil) != (status == "pass") {
				t.Fatalf("scan calls=%d error=%v", scanner.calls, err)
			}
			for _, f := range []string{"SKILL.md", "scripts/run.sh"} {
				content, err := store.GetObject(ctx, "agents/alice/skills/debate-host/"+f)
				if status == "block" && err == nil || status == "pass" && string(content) != "shared" {
					t.Fatalf("%s: %s %v", f, content, err)
				}
			}
		})
	}
}

func TestSharedSkillPreservesWorkerEditsAndYieldsToTeam(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	const key = "agents/alice/skills/demo/SKILL.md"
	for k, v := range map[string]string{key: "local", "agents/global/skills/demo/SKILL.md": "shared"} {
		if err := store.PutObject(ctx, k, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	d := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})
	if err := d.PushOnDemandSkills(ctx, "alice", "", []string{"demo"}, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := store.GetObject(ctx, key); err != nil || string(data) != "local" || scanner.calls != 0 {
		t.Fatalf("existing worker copy: %q, err=%v", data, err)
	}
	if err := store.PutObject(ctx, "teams/alpha/skills/demo/SKILL.md", []byte("team")); err != nil {
		t.Fatal(err)
	}
	if err := d.PushOnDemandSkills(ctx, "alice", "alpha", []string{"demo"}, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := store.GetObject(ctx, key); err != nil || string(data) != "team" || scanner.calls != 1 {
		t.Fatalf("team override: %q, err=%v", data, err)
	}
}

func TestSharedSkillRefreshTracksContentAndProtectsEdits(t *testing.T) {
	ctx := t.Context()
	store := ossfake.NewMemory()
	scanner := &scanStub{verdict: skillscan.SkillScanVerdict{Status: "pass"}}
	d := NewDeployer(DeployerConfig{OSS: store, SkillScanner: scanner})
	const src = "agents/global/skills/demo/"
	const dst = "agents/alice/skills/demo/"
	put := func(k, v string) {
		t.Helper()
		if err := store.PutObject(ctx, k, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	push := func() error { return d.PushOnDemandSkills(ctx, "alice", "", []string{"demo"}, nil) }
	put(src+"SKILL.md", "same")
	put(src+"scripts/run", "v1")
	if err := push(); err != nil {
		t.Fatal(err)
	}
	if err := push(); err != nil || scanner.calls != 1 {
		t.Fatalf("unchanged: %v scans=%d", err, scanner.calls)
	}
	put(src+"scripts/run", "v2")
	if err := push(); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetObject(ctx, dst+"scripts/run"); string(got) != "v2" {
		t.Fatalf("stale %q", got)
	}
	put(dst+"scripts/run", "local")
	put(src+"scripts/run", "v3")
	if err := push(); err == nil {
		t.Fatal("expected local edit conflict")
	}
	if got, _ := store.GetObject(ctx, dst+"scripts/run"); string(got) != "local" {
		t.Fatalf("overwrote %q", got)
	}
}
