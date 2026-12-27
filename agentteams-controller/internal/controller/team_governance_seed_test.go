package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// newGovernanceTeamTestDeployer builds a real Deployer over an in-memory OSS
// with the staged template tree, so the test observes the governance objects
// the Team path actually writes instead of mock calls.
func newGovernanceTeamTestDeployer(t *testing.T) (*service.Deployer, *ossfake.Memory) {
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

	store := ossfake.NewMemory()
	deployer := service.NewDeployer(service.DeployerConfig{
		AgentConfig:    agentconfig.NewGenerator(agentconfig.Config{MatrixDomain: "matrix.test"}),
		OSS:            store,
		AgentFSDir:     filepath.Join(t.TempDir(), "agents"),
		WorkerAgentDir: filepath.Join(base, "worker-agent"),
		MatrixDomain:   "matrix.test",
	})
	return deployer, store
}

func mustGovernanceObject(t *testing.T, store *ossfake.Memory, key string) string {
	t.Helper()
	data, err := store.GetObject(context.Background(), key)
	if err != nil {
		t.Fatalf("missing %s: %v", key, err)
	}
	return string(data)
}

// TestDeployTeamRuntimeConfigsSeedsGovernanceForDSHLeaderAndPiWorker covers the
// T-54 C3 failure: a new Team with a DSH leader and a Pi worker previously left
// no SOUL.md/HEARTBEAT.md in storage because TeamReconciler routes these
// member runtimes through DeployMemberRuntimeConfig, while the governance seed
// lived only in DeployWorkerConfig. The leader is on workspace-v1 with a
// fenced migrated prompt; the Pi worker is legacy (Pi has no workspace-prompt
// support). Both must end up with non-empty SOUL.md, AGENTS.md and
// HEARTBEAT.md, which is the C4 helper's "present" set (SOUL + AGENTS required,
// HEARTBEAT optional).
func TestDeployTeamRuntimeConfigsSeedsGovernanceForDSHLeaderAndPiWorker(t *testing.T) {
	ctx := context.Background()
	deployer, store := newGovernanceTeamTestDeployer(t)

	// DSH leader: prompt migrated to workspace-v1, legacy writers fenced.
	const userLeaderPrompt = "User authored leader prompt\n"
	if err := store.PutObject(ctx, "agents/dsh-lead/AGENTS.md", []byte(userLeaderPrompt)); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, "prompt-migrations/dsh-lead/writer-fence", []byte("workspace-v1")); err != nil {
		t.Fatal(err)
	}

	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "default"},
		Spec: v1beta1.TeamSpec{
			TeamName: "team-a",
			Admin:    &v1beta1.TeamAdminSpec{Name: "admin", MatrixUserID: "@admin:matrix.test"},
			HumanMembers: []v1beta1.TeamMemberSpec{{
				Name: "coord", MatrixUserID: "@coord:matrix.test", Role: "coordinator",
			}},
		},
	}
	members := []teamWorkerMember{
		{
			ref: v1beta1.TeamWorkerRef{Name: "dsh-lead", Role: "team_leader"},
			worker: v1beta1.Worker{
				ObjectMeta: metav1.ObjectMeta{
					Name: "dsh-lead", Namespace: "default", Generation: 1,
					Annotations: map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace},
				},
				Spec:   v1beta1.WorkerSpec{Runtime: "deepseek-harness"},
				Status: v1beta1.WorkerStatus{MatrixUserID: "@dsh-lead:matrix.test", RoomID: "!lead:matrix.test"},
			},
			runtimeName: "dsh-lead",
		},
		{
			ref: v1beta1.TeamWorkerRef{Name: "pi-w"},
			worker: v1beta1.Worker{
				ObjectMeta: metav1.ObjectMeta{Name: "pi-w", Namespace: "default", Generation: 1},
				Spec:       v1beta1.WorkerSpec{Runtime: "pi"},
				Status:     v1beta1.WorkerStatus{MatrixUserID: "@pi-w:matrix.test", RoomID: "!pi-w:matrix.test"},
			},
			runtimeName: "pi-w",
		},
	}

	r := &TeamReconciler{Deployer: deployer}
	err := r.deployTeamRuntimeConfigs(ctx, team, members, nil, "dsh-lead", "team-a", "dsh-lead", &service.TeamRoomResult{
		TeamRoomID:     "!team:matrix.test",
		LeaderDMRoomID: "!lead-dm:matrix.test",
	}, []string{"@l1:matrix.test"})
	if err != nil {
		t.Fatalf("deployTeamRuntimeConfigs: %v", err)
	}

	// DSH leader: SOUL template + builtin AGENTS + leader coordination + HEARTBEAT.
	leaderSoul := mustGovernanceObject(t, store, "agents/dsh-lead/SOUL.md")
	for _, want := range []string{"dsh-lead", "team-a", "pi-w"} {
		if !strings.Contains(leaderSoul, want) {
			t.Fatalf("DSH leader SOUL.md missing %q:\n%s", want, leaderSoul)
		}
	}
	leaderAgents := mustGovernanceObject(t, store, "agents/dsh-lead/AGENTS.md")
	for _, want := range []string{
		userLeaderPrompt,
		agentconfig.BuiltinStart,
		"agentteams-team-context-start",
		"team-a",
		"!team:matrix.test",
		"!lead-dm:matrix.test",
		"@pi-w:matrix.test",
		"@admin:matrix.test",
		"@coord:matrix.test",
	} {
		if !strings.Contains(leaderAgents, want) {
			t.Fatalf("DSH leader AGENTS.md missing %q:\n%s", want, leaderAgents)
		}
	}
	leaderHeartbeat := mustGovernanceObject(t, store, "agents/dsh-lead/HEARTBEAT.md")
	if !strings.Contains(leaderHeartbeat, "Team Leader Heartbeat") {
		t.Fatalf("DSH leader HEARTBEAT.md is not the team-leader template:\n%s", leaderHeartbeat)
	}
	if raw := mustGovernanceObject(t, store, "agents/dsh-lead/runtime/runtime.yaml"); !strings.Contains(raw, "promptSource: workspace-v1") {
		t.Fatalf("DSH leader runtime.yaml lost workspace prompt source:\n%s", raw)
	}

	// Pi worker: SOUL seed + Pi worker builtin AGENTS + worker coordination + HEARTBEAT.
	workerSoul := mustGovernanceObject(t, store, "agents/pi-w/SOUL.md")
	if !strings.Contains(workerSoul, "pi-w") {
		t.Fatalf("Pi worker SOUL.md missing worker name:\n%s", workerSoul)
	}
	workerAgents := mustGovernanceObject(t, store, "agents/pi-w/AGENTS.md")
	for _, want := range []string{
		"Pi Worker Builtin",
		agentconfig.BuiltinStart,
		"agentteams-team-context-start",
		"@dsh-lead:matrix.test",
		"team-a",
		"@admin:matrix.test",
		"@coord:matrix.test",
	} {
		if !strings.Contains(workerAgents, want) {
			t.Fatalf("Pi worker AGENTS.md missing %q:\n%s", want, workerAgents)
		}
	}
	workerHeartbeat := mustGovernanceObject(t, store, "agents/pi-w/HEARTBEAT.md")
	if !strings.Contains(workerHeartbeat, "Worker Heartbeat") {
		t.Fatalf("Pi worker HEARTBEAT.md is not the worker template:\n%s", workerHeartbeat)
	}

	// Re-running the Team reconcile must be idempotent: no duplicated managed
	// sections and no rewrite of identical governance objects.
	leaderMetaBefore, err := store.StatMeta(ctx, "agents/dsh-lead/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.deployTeamRuntimeConfigs(ctx, team, members, nil, "dsh-lead", "team-a", "dsh-lead", &service.TeamRoomResult{
		TeamRoomID:     "!team:matrix.test",
		LeaderDMRoomID: "!lead-dm:matrix.test",
	}, []string{"@l1:matrix.test"}); err != nil {
		t.Fatalf("second deployTeamRuntimeConfigs: %v", err)
	}
	if got := mustGovernanceObject(t, store, "agents/dsh-lead/AGENTS.md"); got != leaderAgents {
		t.Fatalf("DSH leader AGENTS.md changed on an identical Team reconcile:\nbefore:\n%s\nafter:\n%s", leaderAgents, got)
	}
	if got := mustGovernanceObject(t, store, "agents/pi-w/AGENTS.md"); got != workerAgents {
		t.Fatalf("Pi worker AGENTS.md changed on an identical Team reconcile:\nbefore:\n%s\nafter:\n%s", workerAgents, got)
	}
	for _, file := range []string{"agents/dsh-lead/AGENTS.md", "agents/pi-w/AGENTS.md"} {
		meta, err := store.StatMeta(ctx, file)
		if err != nil {
			t.Fatal(err)
		}
		if !meta.ModTime.Equal(leaderMetaBefore.ModTime) {
			t.Fatalf("identical Team reconcile rewrote %s: modtime %v -> %v", file, leaderMetaBefore.ModTime, meta.ModTime)
		}
	}
}
