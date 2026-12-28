package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// newGovernanceTemplateRoot lays out the builtin agent template tree the way
// the controller image stages it: the shared worker prompt, the team-leader
// AGENTS/HEARTBEAT/SOUL template, and the DSH/Pi worker templates that carry
// the worker heartbeat for the FileSync governance set.
func newGovernanceTemplateRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("team-leader-agent/AGENTS.md", "# Team Leader Builtin\n\nLead the team.\n")
	write("team-leader-agent/HEARTBEAT.md", "# Team Leader Heartbeat\n\nInspect current work.\n")
	write("team-leader-agent/SOUL.md.tmpl", "# ${TEAM_LEADER_NAME} - Team Leader\n\nYou lead ${TEAM_NAME}. Workers: ${TEAM_WORKERS}.\n")
	write("worker-agent/AGENTS.md", "# Worker Builtin\n\nExecute assigned work.\n")
	write("deepseek-harness-worker-agent/AGENTS.md", "# DeepSeek Harness Worker Builtin\n\nExecute assigned work.\n")
	write("deepseek-harness-worker-agent/HEARTBEAT.md", "# Worker Heartbeat\n\nCheck assigned work.\n")
	write("pi-worker-agent/AGENTS.md", "# Pi Worker Builtin\n\nExecute assigned work.\n")
	write("pi-worker-agent/HEARTBEAT.md", "# Worker Heartbeat\n\nCheck assigned work.\n")
	return base
}

func newGovernanceDeployer(t *testing.T) (*Deployer, *ossfake.Memory) {
	t.Helper()
	base := newGovernanceTemplateRoot(t)
	store := ossfake.NewMemory()
	deployer := NewDeployer(DeployerConfig{
		AgentConfig:    agentconfig.NewGenerator(agentconfig.Config{MatrixDomain: "matrix.test"}),
		OSS:            store,
		AgentFSDir:     filepath.Join(t.TempDir(), "agents"),
		WorkerAgentDir: filepath.Join(base, "worker-agent"),
		MatrixDomain:   "matrix.test",
	})
	return deployer, store
}

func mustObject(t *testing.T, store *ossfake.Memory, key string) string {
	t.Helper()
	data, err := store.GetObject(context.Background(), key)
	if err != nil {
		t.Fatalf("missing %s: %v", key, err)
	}
	return string(data)
}

func governanceTeamRoster() []RuntimeConfigTeamMember {
	return []RuntimeConfigTeamMember{
		{Name: "dsh-lead", RuntimeName: "dsh-lead", Role: "team_leader", MatrixUserID: "@dsh-lead:matrix.test", PersonalRoomID: "!lead:matrix.test"},
		{Name: "pi-w", RuntimeName: "pi-w", Role: "worker", MatrixUserID: "@pi-w:matrix.test", PersonalRoomID: "!pi-w:matrix.test"},
	}
}

// TestDeployMemberRuntimeConfigSeedsGovernanceForDSHLeaderWorkspacePrompt pins
// the T-54 C3 Team path: a DSH leader on the member-runtime config path gets
// SOUL.md, AGENTS.md and HEARTBEAT.md even though its prompt was migrated to
// workspace-v1 and legacy prompt writers are fenced. The controller is the
// single writer of governance files for FileSync runtimes; the builtin prompt
// and the leader coordination block are merged into AGENTS.md without dropping
// the migrated user prompt.
func TestDeployMemberRuntimeConfigSeedsGovernanceForDSHLeaderWorkspacePrompt(t *testing.T) {
	ctx := context.Background()
	deployer, store := newGovernanceDeployer(t)
	const userPrompt = "User authored leader prompt\n"
	if err := store.PutObject(ctx, "agents/dsh-lead/AGENTS.md", []byte(userPrompt)); err != nil {
		t.Fatal(err)
	}
	// The prompt migration fences legacy Team prompt writers before activating
	// workspace-v1. Governance seeding for DSH/Pi must still converge.
	if err := store.PutObject(ctx, "prompt-migrations/dsh-lead/writer-fence", []byte("workspace-v1")); err != nil {
		t.Fatal(err)
	}

	req := MemberRuntimeConfigDeployRequest{
		Name:               "dsh-lead",
		RuntimeName:        "dsh-lead",
		Runtime:            "deepseek-harness",
		Role:               "team_leader",
		PromptSource:       v1beta1.PromptSourceWorkspace,
		TeamName:           "team-a",
		TeamRoomID:         "!team:matrix.test",
		LeaderName:         "dsh-lead",
		LeaderRuntimeName:  "dsh-lead",
		LeaderDMRoomID:     "!lead-dm:matrix.test",
		TeamAdminName:      "admin",
		TeamAdminMatrixID:  "@admin:matrix.test",
		TeamCoordinatorIDs: []string{"@coord:matrix.test"},
		TeamMembers:        governanceTeamRoster(),
		Heartbeat:          &agentconfig.HeartbeatConfig{Enabled: true, Every: "30m"},
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatalf("DeployMemberRuntimeConfig: %v", err)
	}

	// Required governance files (C4): SOUL.md + AGENTS.md. HEARTBEAT.md is
	// optional but teams seed the leader heartbeat.
	soul := mustObject(t, store, "agents/dsh-lead/SOUL.md")
	for _, want := range []string{"dsh-lead", "team-a", "pi-w"} {
		if !strings.Contains(soul, want) {
			t.Fatalf("leader SOUL.md missing %q:\n%s", want, soul)
		}
	}
	agents := mustObject(t, store, "agents/dsh-lead/AGENTS.md")
	for _, want := range []string{
		userPrompt,
		agentconfig.BuiltinStart,
		"agentteams-team-context-start",
		"team-a",
		"!team:matrix.test",
		"!lead-dm:matrix.test",
		"@pi-w:matrix.test",
		"@admin:matrix.test",
		"@coord:matrix.test",
	} {
		if !strings.Contains(agents, want) {
			t.Fatalf("leader AGENTS.md missing %q:\n%s", want, agents)
		}
	}
	heartbeat := mustObject(t, store, "agents/dsh-lead/HEARTBEAT.md")
	if !strings.Contains(heartbeat, "Team Leader Heartbeat") {
		t.Fatalf("leader HEARTBEAT.md is not the team-leader template:\n%s", heartbeat)
	}
	// The runtime projection must still be published alongside governance.
	if raw := mustObject(t, store, "agents/dsh-lead/runtime/runtime.yaml"); !strings.Contains(raw, "promptSource: workspace-v1") {
		t.Fatalf("runtime.yaml lost workspace prompt source:\n%s", raw)
	}

	// A steady-state reconcile must neither duplicate generated sections nor
	// rewrite identical governance objects (no object churn, no watcher wake).
	metaBefore, err := store.StatMeta(ctx, "agents/dsh-lead/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatalf("second DeployMemberRuntimeConfig: %v", err)
	}
	if got := mustObject(t, store, "agents/dsh-lead/AGENTS.md"); got != agents {
		t.Fatalf("AGENTS.md changed on an identical reconcile:\nbefore:\n%s\nafter:\n%s", agents, got)
	}
	if got := mustObject(t, store, "agents/dsh-lead/SOUL.md"); got != soul {
		t.Fatalf("SOUL.md changed on an identical reconcile:\nbefore:\n%s\nafter:\n%s", soul, got)
	}
	for _, marker := range []string{agentconfig.BuiltinStart, "agentteams-team-context-start"} {
		if n := strings.Count(agents, marker); n != 1 {
			t.Fatalf("AGENTS.md has %d %q markers, want 1:\n%s", n, marker, agents)
		}
	}
	metaAfter, err := store.StatMeta(ctx, "agents/dsh-lead/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if !metaAfter.ModTime.Equal(metaBefore.ModTime) {
		t.Fatalf("identical reconcile rewrote governance objects: modtime %v -> %v", metaBefore.ModTime, metaAfter.ModTime)
	}
}

// TestDeployMemberRuntimeConfigSeedsGovernanceForPiWorker pins the Pi worker
// path: Pi does not support workspace-v1, so it is seeded in legacy prompt
// mode, but it consumes the same member runtime config. All three governance
// files must be present and non-empty, and a user-edited SOUL.md or AGENTS.md
// tail must survive a reconcile.
func TestDeployMemberRuntimeConfigSeedsGovernanceForPiWorker(t *testing.T) {
	ctx := context.Background()
	deployer, store := newGovernanceDeployer(t)

	req := MemberRuntimeConfigDeployRequest{
		Name:               "pi-w",
		RuntimeName:        "pi-w",
		Runtime:            "pi",
		Role:               "worker",
		TeamName:           "team-a",
		TeamRoomID:         "!team:matrix.test",
		LeaderName:         "dsh-lead",
		LeaderRuntimeName:  "dsh-lead",
		LeaderDMRoomID:     "!lead-dm:matrix.test",
		TeamAdminName:      "admin",
		TeamAdminMatrixID:  "@admin:matrix.test",
		TeamCoordinatorIDs: []string{"@coord:matrix.test"},
		TeamMembers:        governanceTeamRoster(),
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatalf("DeployMemberRuntimeConfig: %v", err)
	}

	soul := mustObject(t, store, "agents/pi-w/SOUL.md")
	if !strings.Contains(soul, "pi-w") || len(strings.TrimSpace(soul)) == 0 {
		t.Fatalf("Pi worker SOUL.md is empty or missing the worker name:\n%s", soul)
	}
	agents := mustObject(t, store, "agents/pi-w/AGENTS.md")
	for _, want := range []string{
		"Pi Worker Builtin",
		agentconfig.BuiltinStart,
		"agentteams-team-context-start",
		"@dsh-lead:matrix.test",
		"team-a",
		"@admin:matrix.test",
		"@coord:matrix.test",
	} {
		if !strings.Contains(agents, want) {
			t.Fatalf("Pi worker AGENTS.md missing %q:\n%s", want, agents)
		}
	}
	heartbeat := mustObject(t, store, "agents/pi-w/HEARTBEAT.md")
	if !strings.Contains(heartbeat, "Worker Heartbeat") {
		t.Fatalf("Pi worker HEARTBEAT.md is not the worker template:\n%s", heartbeat)
	}

	// User content outside the managed sections survives and the seed remains
	// idempotent. SOUL.md is seed-only; a custom SOUL is never replaced.
	const customSoul = "My custom Pi soul\n"
	if err := store.PutObject(ctx, "agents/pi-w/SOUL.md", []byte(customSoul)); err != nil {
		t.Fatal(err)
	}
	const userTail = "\nUser maintained notes after the managed sections.\n"
	if err := store.PutObject(ctx, "agents/pi-w/AGENTS.md", []byte(agents+userTail)); err != nil {
		t.Fatal(err)
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatalf("second DeployMemberRuntimeConfig: %v", err)
	}
	if got := mustObject(t, store, "agents/pi-w/SOUL.md"); got != customSoul {
		t.Fatalf("seed-only SOUL.md was overwritten: %q", got)
	}
	gotAgents := mustObject(t, store, "agents/pi-w/AGENTS.md")
	if !strings.Contains(gotAgents, userTail) {
		t.Fatalf("user content outside managed sections was dropped:\n%s", gotAgents)
	}
	if n := strings.Count(gotAgents, "agentteams-team-context-start"); n != 1 {
		t.Fatalf("duplicated coordination block (%d):\n%s", n, gotAgents)
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, req); err != nil {
		t.Fatalf("third DeployMemberRuntimeConfig: %v", err)
	}
	if got := mustObject(t, store, "agents/pi-w/AGENTS.md"); got != gotAgents {
		t.Fatalf("AGENTS.md is not idempotent:\nfirst:\n%s\nsecond:\n%s", gotAgents, got)
	}
}

// TestDeployMemberRuntimeConfigDoesNotSeedGovernanceForQwenPaw protects the
// QwenPaw contract: the controller projects runtime.yaml and leaves AGENTS.md,
// SOUL.md and HEARTBEAT.md ownership to the runtime. Other member runtimes must
// not gain governance files from this change.
func TestDeployMemberRuntimeConfigDoesNotSeedGovernanceForQwenPaw(t *testing.T) {
	ctx := context.Background()
	deployer, store := newGovernanceDeployer(t)
	for _, role := range []string{"team_leader", "worker"} {
		name := "qwen-" + role
		if err := deployer.DeployMemberRuntimeConfig(ctx, MemberRuntimeConfigDeployRequest{
			Name:               name,
			RuntimeName:        name,
			Runtime:            "qwenpaw",
			Role:               role,
			TeamName:           "team-a",
			TeamRoomID:         "!team:matrix.test",
			LeaderRuntimeName:  "qwen-team_leader",
			TeamAdminMatrixID:  "@admin:matrix.test",
			TeamCoordinatorIDs: []string{"@coord:matrix.test"},
			TeamMembers:        governanceTeamRoster(),
		}); err != nil {
			t.Fatalf("DeployMemberRuntimeConfig(%s): %v", role, err)
		}
		for _, file := range []string{"SOUL.md", "AGENTS.md", "HEARTBEAT.md"} {
			if _, err := store.GetObject(ctx, "agents/"+name+"/"+file); !os.IsNotExist(err) {
				t.Fatalf("qwenpaw %s: unexpected governance file %s (err=%v)", role, file, err)
			}
		}
		if _, err := store.GetObject(ctx, "agents/"+name+"/runtime/runtime.yaml"); err != nil {
			t.Fatalf("qwenpaw %s: runtime.yaml missing: %v", role, err)
		}
	}
}

// TestDeployMemberRuntimeConfigGovernanceStandaloneAttachDetach covers the
// member lifecycle: a standalone FileSync worker gets standalone governance, a
// Team attach replaces the coordination block, and a detach resets it instead
// of leaving stale Team room facts in AGENTS.md.
func TestDeployMemberRuntimeConfigGovernanceStandaloneAttachDetach(t *testing.T) {
	ctx := context.Background()
	deployer, store := newGovernanceDeployer(t)
	base := MemberRuntimeConfigDeployRequest{
		Name:        "dsh-w",
		RuntimeName: "dsh-w",
		Runtime:     "deepseek-harness",
		Spec:        v1beta1.WorkerSpec{Runtime: "deepseek-harness"},
		Role:        "standalone",
	}
	if err := deployer.DeployMemberRuntimeConfig(ctx, base); err != nil {
		t.Fatalf("standalone DeployMemberRuntimeConfig: %v", err)
	}
	agents := mustObject(t, store, "agents/dsh-w/AGENTS.md")
	if !strings.Contains(agents, "DeepSeek Harness Worker Builtin") || !strings.Contains(agents, "@manager:matrix.test") {
		t.Fatalf("standalone governance missing builtin or standalone coordination:\n%s", agents)
	}
	if !strings.Contains(mustObject(t, store, "agents/dsh-w/SOUL.md"), "dsh-w") {
		t.Fatal("standalone governance missing SOUL.md seed")
	}

	attach := base
	attach.Role = "worker"
	attach.TeamName = "team-a"
	attach.TeamRoomID = "!team:matrix.test"
	attach.LeaderName = "dsh-lead"
	attach.LeaderRuntimeName = "dsh-lead"
	attach.TeamAdminMatrixID = "@admin:matrix.test"
	attach.TeamCoordinatorIDs = []string{"@coord:matrix.test"}
	attach.TeamMembers = governanceTeamRoster()
	if err := deployer.DeployMemberRuntimeConfig(ctx, attach); err != nil {
		t.Fatalf("attach DeployMemberRuntimeConfig: %v", err)
	}
	agents = mustObject(t, store, "agents/dsh-w/AGENTS.md")
	if !strings.Contains(agents, "@dsh-lead:matrix.test") || !strings.Contains(agents, "team-a") {
		t.Fatalf("attached governance missing Team coordination:\n%s", agents)
	}

	detach := base
	detach.DropTeamContext = true
	if err := deployer.DeployMemberRuntimeConfig(ctx, detach); err != nil {
		t.Fatalf("detach DeployMemberRuntimeConfig: %v", err)
	}
	agents = mustObject(t, store, "agents/dsh-w/AGENTS.md")
	if strings.Contains(agents, "@dsh-lead:matrix.test") || strings.Contains(agents, "team-a") {
		t.Fatalf("detached governance kept stale Team coordination:\n%s", agents)
	}
	if !strings.Contains(agents, "@manager:matrix.test") {
		t.Fatalf("detached governance is not standalone:\n%s", agents)
	}
	if n := strings.Count(agents, "agentteams-team-context-start"); n != 1 {
		t.Fatalf("detached governance has %d coordination blocks, want 1:\n%s", n, agents)
	}
}
