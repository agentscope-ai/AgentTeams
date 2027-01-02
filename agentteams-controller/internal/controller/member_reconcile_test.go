package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
)

func TestWorkerImageUpgradeWaitsForRunningTaskAfterInboxDrains(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		count        int
	}{
		{"running", "running", 0},
		{"task-count", "idle", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wb := &defaultImageBackend{MockWorkerBackend: mocks.NewMockWorkerBackend(), target: "new"}
			wb.NameOverride = "docker"
			wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{Status: backend.StatusRunning, ImageID: "old"}, nil
			}
			worker := &v1beta1.Worker{}
			worker.Status.AgentStatus = tc.status
			worker.Status.RunningTaskCount = &tc.count
			member := MemberContext{Name: "alice", RuntimeName: "alice", Namespace: tc.name, Owner: worker, Spec: v1beta1.WorkerSpec{Runtime: "codex"}}
			defer dockerTokenProjections.Delete(sandboxSetTokenProjectionKey(member))
			deps := MemberDeps{Backend: backend.NewRegistry([]backend.WorkerBackend{wb}), RuntimeStore: &service.WorkerRuntimeStore{Storage: ossfake.NewMemory()}, Provisioner: mocks.NewMockProvisioner()}
			result, err := ReconcileMemberContainer(t.Context(), deps, member, &MemberState{ProvResult: &service.WorkerProvisionResult{}})
			if err != nil || result.RequeueAfter <= 0 || len(wb.Calls.Delete) != 0 || len(wb.Calls.ProjectAuthToken) != 1 {
				t.Fatalf("busy upgrade: result=%v err=%v deletes=%d token projections=%d", result, err, len(wb.Calls.Delete), len(wb.Calls.ProjectAuthToken))
			}
		})
	}
}

func TestWorkerImageUpgradePendingMessage(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	store := &service.WorkerRuntimeStore{Storage: storage}
	matrix := service.WorkerMatrixStore{Storage: storage}
	start := service.WorkerStart{Runtime: "codex", InstanceID: "instance", ProcessID: "new"}
	_, etag, err := matrix.Start(ctx, "alice", start, "")
	if err != nil {
		t.Fatal(err)
	}
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$reply", Intent: "message", Work: &service.WorkerMatrixWork{Kind: "message"},
		Input: service.WorkerMatrixContent{Sender: "@human:test", Type: "m.room.message", Content: map[string]any{"body": "check"}}}
	state, _, err := matrix.Ingest(ctx, "alice", start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := state.Pending[0]
	saved, err := matrix.Input(ctx, "alice", key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, execution string
		busy, invalid   bool
	}{
		{"unclaimed", "", true, false},
		{"running", `{"state":"active"}`, true, false},
		{"unresolved", `{"state":"needs_verification"}`, true, false},
		{"unsent", `{"state":"active","checkpoint":{"delivery":"pending"}}`, true, false},
		{"delivered with stale state", `{"state":"active","checkpoint":{"delivery":"delivered"}}`, false, false},
		{"completed", `{"state":"completed"}`, false, false},
		{"failed", `{"state":"failed"}`, false, false},
		{"cancelled", `{"state":"cancelled"}`, false, false},
		{"unreadable", `{"checkpoint":42}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved.Execution = json.RawMessage(tc.execution)
			data, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			if err := storage.PutObject(ctx, "agents/alice/runtime/matrix/events/"+key+".json", data); err != nil {
				t.Fatal(err)
			}
			busy, err := workerImageUpgradeBusy(ctx, store, "alice")
			if (err != nil) != tc.invalid || (!tc.invalid && busy != tc.busy) {
				t.Fatalf("busy=%v err=%v", busy, err)
			}
		})
	}
}

func TestWorkerImageUpgradeAfterTaskNotification(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	store := &service.WorkerRuntimeStore{Storage: storage}
	matrix := service.WorkerMatrixStore{Storage: storage}
	start := service.WorkerStart{Runtime: "claudecode", InstanceID: "instance", ProcessID: "process"}
	_, etag, err := matrix.Start(ctx, "alice", start, "")
	if err != nil {
		t.Fatal(err)
	}
	input := service.WorkerMatrixInput{RoomID: "!room:test", EventID: "$assign", Intent: "task_notification",
		Work:  &service.WorkerMatrixWork{Kind: "task", TeamID: "交付组", TaskID: "exec-one"},
		Input: service.WorkerMatrixContent{OriginServerTS: time.Date(2026, 9, 12, 10, 0, 0, 0, time.UTC).UnixMilli(), Sender: "@leader:test", Type: "m.room.message", Content: map[string]any{"body": "start"}}}
	_, etag, err = matrix.Ingest(ctx, "alice", start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if busy, err := workerImageUpgradeBusy(ctx, store, "alice"); err != nil || busy != want {
			t.Fatalf("busy = %v, want %v, err = %v", busy, want, err)
		}
	}
	check(true)
	// A deleted room leaves no task files. Missing metadata alone is never evidence.
	const deletion = `{"action":"task_room_delete","when":"2026-09-12T11:00:00Z","target":"!room:test","targetTeam":"交付组"}`
	for _, event := range []string{
		strings.Replace(deletion, "delete", "archive", 1),
		strings.Replace(deletion, "!room:test", "!other:test", 1),
		strings.Replace(deletion, "交付组", "other", 1),
		strings.Replace(deletion, "11:00", "09:00", 1),
		deletion,
	} {
		if err := storage.PutObject(ctx, "audit/2026-09-12.jsonl", []byte(event)); err != nil {
			t.Fatal(err)
		}
		check(event != deletion)
	}
	const key = "teams/交付组/shared/tasks/exec-one/meta.json"
	const meta = `{"task_id":"exec-one","team_id":"交付组","assigned_to":"alice","room_id":"!room:test","status":"completed"}`
	for _, body := range []string{strings.Replace(meta, "completed", "in_progress", 1), strings.Replace(meta, "alice", "bob", 1), meta} {
		if err := storage.PutObject(ctx, key, []byte(body)); err != nil {
			t.Fatal(err)
		}
		check(body != meta)
	}
	input.EventID, input.Intent, input.Work = "$next", "message", nil
	if _, _, err = matrix.Ingest(ctx, "alice", start, etag, service.WorkerMatrixConsumer{}, []service.WorkerMatrixInput{input}, nil); err != nil {
		t.Fatal(err)
	}
	check(true)

	// A deferred image upgrade must not starve the current Worker of credentials.
	wb := &defaultImageBackend{MockWorkerBackend: mocks.NewMockWorkerBackend(), target: "new"}
	wb.NameOverride = "docker"
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Status: backend.StatusRunning, ImageID: "old"}, nil
	}
	member := MemberContext{Name: "alice", RuntimeName: "alice", Namespace: "deferred-upgrade", Owner: &v1beta1.Worker{}, Spec: v1beta1.WorkerSpec{Runtime: "claudecode"}}
	defer dockerTokenProjections.Delete(sandboxSetTokenProjectionKey(member))
	deps := MemberDeps{Backend: backend.NewRegistry([]backend.WorkerBackend{wb}), RuntimeStore: store, Provisioner: mocks.NewMockProvisioner()}
	for i := 0; i < 2; i++ {
		result, err := ReconcileMemberContainer(ctx, deps, member, &MemberState{ProvResult: &service.WorkerProvisionResult{}})
		if err != nil || result.RequeueAfter <= 0 || len(wb.Calls.Delete) != 0 || len(wb.Calls.ProjectAuthToken) != 1 {
			t.Fatalf("deferred upgrade: result=%v err=%v deletes=%d token projections=%d", result, err, len(wb.Calls.Delete), len(wb.Calls.ProjectAuthToken))
		}
	}
}

// mockBackend is a minimal WorkerBackend implementation used to test
// resolveBackendForMember through a backend.Registry. It always reports
// Available so the registry resolves it for any backendRuntime via the
// DetectWorkerBackend fallback path.
type mockBackend struct{ name string }

func (m *mockBackend) Name() string {
	if m.name == "" {
		return "mock"
	}
	return m.name
}
func (m *mockBackend) DeploymentMode() string           { return "local" }
func (m *mockBackend) Available(_ context.Context) bool { return true }
func (m *mockBackend) NeedsCredentialInjection() bool   { return false }
func (m *mockBackend) Create(_ context.Context, _ backend.CreateRequest) (*backend.WorkerResult, error) {
	return nil, nil
}
func (m *mockBackend) Delete(_ context.Context, _ string) error { return nil }
func (m *mockBackend) Start(_ context.Context, _ string) error  { return nil }
func (m *mockBackend) Stop(_ context.Context, _ string) error   { return nil }
func (m *mockBackend) Status(_ context.Context, _ string) (*backend.WorkerResult, error) {
	return nil, nil
}

func TestResolveBackendForMember_LocalMode(t *testing.T) {
	// When DeployMode is empty or "Local", remote targeting is not applied
	// and the backend the registry resolves is returned unchanged.
	mb := &mockBackend{}
	reg := backend.NewRegistry([]backend.WorkerBackend{mb})

	tests := []struct {
		name       string
		deployMode string
	}{
		{"empty deploy mode", ""},
		{"explicit Local mode", v1beta1.DeployModeLocal},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := MemberContext{
				Name:       "worker-a",
				DeployMode: tt.deployMode,
			}
			got, err := resolveBackendForMember(reg, "", m)
			if err != nil {
				t.Fatalf("resolveBackendForMember err = %v", err)
			}
			if got != mb {
				t.Errorf("expected original backend pointer, got a different instance")
			}
		})
	}
}

func TestResolveBackendForMember_SandboxDoesNotFallbackToPod(t *testing.T) {
	mb := &mockBackend{name: "k8s"}
	reg := backend.NewRegistry([]backend.WorkerBackend{mb})

	_, err := resolveBackendForMember(reg, v1beta1.BackendRuntimeSandbox, MemberContext{Name: "worker-c"})
	if err == nil {
		t.Fatal("expected unsupported sandbox backend error")
	}
	if !strings.Contains(err.Error(), "backendRuntime \"sandbox\" is not supported") {
		t.Fatalf("error=%v", err)
	}
}

func TestValidateMemberDeploymentRejectsRemote(t *testing.T) {
	if err := ValidateMemberDeployment(MemberContext{Name: "worker-a", DeployMode: v1beta1.DeployModeLocal}); err != nil {
		t.Fatalf("local deployment should be valid: %v", err)
	}

	err := ValidateMemberDeployment(MemberContext{Name: "worker-b", DeployMode: v1beta1.DeployModeRemote})
	if err == nil || !strings.Contains(err.Error(), "deployMode \"Remote\" is not supported") {
		t.Fatalf("remote deployment error=%v", err)
	}
}

func TestReconcileMemberInfraPreservesTeamStorageAccess(t *testing.T) {
	prov := mocks.NewMockProvisioner()
	state := &MemberState{}

	_, err := ReconcileMemberInfra(context.Background(), MemberDeps{
		Provisioner: prov,
	}, MemberContext{
		Name:                 "leader-cr",
		RuntimeName:          "leader",
		TeamName:             "team-a",
		ExistingMatrixUserID: "@leader:localhost",
		ExistingRoomID:       "!leader:localhost",
	}, state)
	if err != nil {
		t.Fatalf("ReconcileMemberInfra: %v", err)
	}
	if len(prov.Calls.RefreshWorkerCredentials) != 1 {
		t.Fatalf("RefreshWorkerCredentials calls=%d, want 1", len(prov.Calls.RefreshWorkerCredentials))
	}
	if got := prov.Calls.RefreshWorkerCredentials[0].TeamName; got != "team-a" {
		t.Fatalf("RefreshWorkerCredentials team=%q, want team-a", got)
	}
}

func TestReconcileMemberDeletePreservesRoomForAdminLeave(t *testing.T) {
	prov := mocks.NewMockProvisioner()

	if err := ReconcileMemberDelete(context.Background(), MemberDeps{
		Provisioner: prov,
		Deployer:    mocks.NewMockDeployer(),
	}, MemberContext{
		Name:           "worker-cr",
		RuntimeName:    "worker-runtime",
		ExistingRoomID: "!worker-dm:matrix.local",
	}); err != nil {
		t.Fatalf("ReconcileMemberDelete: %v", err)
	}

	if got := prov.Calls.LeaveAllWorkerRooms; len(got) != 1 || got[0] != "worker-runtime" {
		t.Fatalf("LeaveAllWorkerRooms calls=%v, want [worker-runtime]", got)
	}
	if got := prov.Calls.DeleteWorkerRoom; len(got) != 0 {
		t.Fatalf("DeleteWorkerRoom calls=%v, want none so the admin can leave normally", got)
	}
}

func TestResolveBackendForMember_NoBackendAvailable(t *testing.T) {
	// An empty registry surfaces an error so callers can decide whether
	// to skip container management or fail loudly.
	reg := backend.NewRegistry(nil)
	m := MemberContext{Name: "worker-d"}

	if _, err := resolveBackendForMember(reg, "", m); err == nil {
		t.Fatal("expected an error when no backend is available")
	}
}

func TestCreateMemberContainerAddsDockerHostGateway(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "docker"
	state := &MemberState{
		ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"},
	}

	_, err := createMemberContainer(context.Background(), MemberDeps{
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  mocks.NewMockEnvBuilder(),
	}, MemberContext{
		Name: "alice",
		Spec: v1beta1.WorkerSpec{Image: "img:latest"},
	}, state, wb)
	if err != nil {
		t.Fatalf("createMemberContainer failed: %v", err)
	}

	req, ok := wb.LastCreateReq()
	if !ok {
		t.Fatal("expected backend Create to be called")
	}
	if got, want := req.ExtraHosts, []string{dockerHostInternalExtraHost}; !equalStringSlices(got, want) {
		t.Fatalf("ExtraHosts=%v, want %v", got, want)
	}
}

func TestCreateMemberContainerQwenPawWaitsForRuntimeConfig(t *testing.T) {
	binDir := t.TempDir()
	mcPath := filepath.Join(binDir, "mc")
	mcScript := `#!/bin/sh
if [ "$1" = "alias" ]; then
	exit 0
fi
if [ "$1" = "stat" ] && [ "$2" = "local/bucket/agents/alice-runtime/runtime/runtime.yaml" ]; then
	exit 0
fi
echo "Object does not exist" >&2
exit 1
`
	if err := os.WriteFile(mcPath, []byte(mcScript), 0755); err != nil {
		t.Fatalf("write fake mc: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENTTEAMS_FS_ENDPOINT", "http://minio.test")

	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "docker"
	envBuilder := mocks.NewMockEnvBuilder()
	envBuilder.BuildFn = func(workerName string, _ *service.WorkerProvisionResult) map[string]string {
		return map[string]string{
			"AGENTTEAMS_WORKER_NAME":    workerName,
			"AGENTTEAMS_FS_ACCESS_KEY":  "access-key",
			"AGENTTEAMS_FS_SECRET_KEY":  "secret-key",
			"AGENTTEAMS_FS_BUCKET":      "bucket",
			"AGENTTEAMS_STORAGE_PREFIX": "local/bucket",
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := createMemberContainer(ctx, MemberDeps{
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  envBuilder,
	}, MemberContext{
		Name:        "alice",
		RuntimeName: "alice-runtime",
		Spec: v1beta1.WorkerSpec{
			Image:   "qwenpaw:latest",
			Runtime: backend.RuntimeQwenPaw,
		},
	}, &MemberState{
		ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"},
	}, wb)
	if err != nil {
		t.Fatalf("createMemberContainer failed: %v", err)
	}
	if _, ok := wb.LastCreateReq(); !ok {
		t.Fatal("expected backend Create to be called")
	}
}

func TestCreateMemberContainerDoesNotAddDockerHostGatewayForK8s(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "k8s"
	state := &MemberState{
		ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"},
	}

	_, err := createMemberContainer(context.Background(), MemberDeps{
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  mocks.NewMockEnvBuilder(),
	}, MemberContext{
		Name: "alice",
		Spec: v1beta1.WorkerSpec{Image: "img:latest"},
	}, state, wb)
	if err != nil {
		t.Fatalf("createMemberContainer failed: %v", err)
	}

	req, ok := wb.LastCreateReq()
	if !ok {
		t.Fatal("expected backend Create to be called")
	}
	if len(req.ExtraHosts) != 0 {
		t.Fatalf("ExtraHosts=%v, want empty for k8s backend", req.ExtraHosts)
	}
}

func TestReconcileMemberExposeSkipsUnsupportedGatewayProvider(t *testing.T) {
	current := []v1beta1.ExposedPortStatus{{Port: 8088, Domain: "console.example.com"}}
	prov := mocks.NewMockProvisioner()
	prov.ReconcileExposeFn = func(context.Context, string, []v1beta1.ExposePort, []v1beta1.ExposedPortStatus) ([]v1beta1.ExposedPortStatus, error) {
		return nil, gateway.ErrUnsupportedOp
	}
	state := &MemberState{}

	if err := ReconcileMemberExpose(context.Background(), MemberDeps{Provisioner: prov}, MemberContext{
		Name:                "alice",
		Spec:                v1beta1.WorkerSpec{Expose: []v1beta1.ExposePort{{Port: 8088}}},
		CurrentExposedPorts: current,
	}, state); err != nil {
		t.Fatalf("ReconcileMemberExpose err = %v", err)
	}
	if len(state.ExposedPorts) != 1 || state.ExposedPorts[0].Port != 8088 || state.ExposedPorts[0].Domain != "console.example.com" {
		t.Fatalf("ExposedPorts=%+v, want current exposed ports preserved", state.ExposedPorts)
	}
}

func TestReconcileMemberContainerDockerRunningRechecksPresence(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "docker"
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Name: "alice", Backend: "docker", Status: backend.StatusRunning}, nil
	}
	member := MemberContext{
		Name:            "alice",
		AppliedSpecHash: "current-desired-hash",
		CurrentSpecHash: "current-desired-hash",
	}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{}}
	if _, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
	}, member, state); err != nil {
		t.Fatalf("ReconcileMemberContainer: %v", err)
	}
	if got := state.RequeueAfter; got <= 0 || got > dockerWorkerPresenceRecheck {
		t.Fatalf("state.RequeueAfter = %v, want (0, %v]", got, dockerWorkerPresenceRecheck)
	}
}
func TestCreateMemberContainerPassesMemberRoleEnv(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	state := &MemberState{
		ProvResult: &service.WorkerProvisionResult{MatrixToken: "token"},
	}

	_, err := createMemberContainer(context.Background(), MemberDeps{
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  mocks.NewMockEnvBuilder(),
	}, MemberContext{
		Name:        "alpha-lead",
		RuntimeName: "leader-runtime",
		Role:        RoleTeamLeader,
		Spec:        v1beta1.WorkerSpec{Image: "img:latest"},
	}, state, wb)
	if err != nil {
		t.Fatalf("createMemberContainer failed: %v", err)
	}

	req, ok := wb.LastCreateReq()
	if !ok {
		t.Fatal("expected backend Create to be called")
	}
	if got := req.Env["AGENTTEAMS_WORKER_ROLE"]; got != "team_leader" {
		t.Fatalf("AGENTTEAMS_WORKER_ROLE=%q, want team_leader", got)
	}
}

func TestReconcileMemberContainerRepairsDockerRoleAfterStatusConflict(t *testing.T) {
	for _, got := range []struct {
		name, role, team string
		remove           bool
	}{
		{"created before team registration", "standalone", "", true},
		{"assigned to a different team", "team_leader", "old-team", true},
		{"already configured", "team_leader", "alpha", false},
		{"legacy container without role environment", "", "", false},
	} {
		t.Run(got.name, func(t *testing.T) {
			wb := mocks.NewMockWorkerBackend()
			wb.NameOverride = "docker"
			wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{Status: backend.StatusRunning, AgentRole: got.role, TeamName: got.team}, nil
			}
			member := MemberContext{
				Name: "alice", Role: RoleStandalone, AgentRole: RoleTeamLeader, TeamName: "alpha",
				AppliedSpecHash: "current-desired-hash", CurrentSpecHash: "current-desired-hash",
			}
			state := &MemberState{ProvResult: &service.WorkerProvisionResult{}}
			_, err := ReconcileMemberContainer(t.Context(), MemberDeps{
				Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
			}, member, state)
			if err != nil {
				t.Fatal(err)
			}
			if deleted := len(wb.Calls.Delete) > 0; deleted != got.remove {
				t.Fatalf("container removed = %t, want %t", deleted, got.remove)
			}
		})
	}
}

func TestReconcileMemberContainerSpecChangedDeletesRunningSandboxWithoutHash(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "sandbox"
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{
			Name:    "alice",
			Backend: "sandbox",
			Status:  backend.StatusRunning,
		}, nil
	}
	member := MemberContext{
		Name:            "alice",
		BackendRuntime:  v1beta1.BackendRuntimeSandbox,
		AppliedSpecHash: "desired-hash",
		SpecChanged:     true,
	}

	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}
	if _, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
	}, member, state); err != nil {
		t.Fatalf("ReconcileMemberContainer: %v", err)
	}
	if len(wb.Calls.Delete) != 1 || wb.Calls.Delete[0] != "alice" {
		t.Fatalf("spec-changed sandbox should be deleted before recreate, delete=%v", wb.Calls.Delete)
	}
	if len(wb.Calls.Create) != 0 {
		t.Fatalf("sandbox recreate must wait for next reconcile, create=%v", wb.Calls.Create)
	}
}

func TestReconcileMemberContainerSandboxSpecChangeWaitsAfterDelete(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "sandbox"
	if _, err := wb.Create(context.Background(), backend.CreateRequest{Name: "alice"}); err != nil {
		t.Fatalf("seed sandbox backend: %v", err)
	}
	wb.ClearCalls()

	member := MemberContext{
		Name:            "alice",
		BackendRuntime:  v1beta1.BackendRuntimeSandbox,
		AppliedSpecHash: "new-hash",
		CurrentSpecHash: "old-hash",
		SpecChanged:     true,
	}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}

	res, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
	}, member, state)
	if err != nil {
		t.Fatalf("ReconcileMemberContainer: %v", err)
	}
	if res.RequeueAfter != reconcileRetryDelay {
		t.Fatalf("RequeueAfter=%v, want %v", res.RequeueAfter, reconcileRetryDelay)
	}
	if state.ContainerState != "stopping" {
		t.Fatalf("ContainerState=%q, want stopping", state.ContainerState)
	}
	if len(wb.Calls.Delete) != 1 || wb.Calls.Delete[0] != "alice" {
		t.Fatalf("delete calls=%v, want [alice]", wb.Calls.Delete)
	}
	if len(wb.Calls.Create) != 0 {
		t.Fatalf("sandbox recreate must wait for next reconcile, create calls=%v", wb.Calls.Create)
	}
}

func TestReconcileMemberContainerSandboxSpecChangeDeletesAmbiguousSandboxes(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "sandbox"
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{
			Name:      "alice",
			Backend:   "sandbox",
			Status:    backend.StatusUnknown,
			RawStatus: "multiple_sandboxes",
			Message:   "multiple sandboxes match alice",
		}, nil
	}
	member := MemberContext{
		Name:            "alice",
		RuntimeName:     "alice-runtime",
		BackendRuntime:  v1beta1.BackendRuntimeSandbox,
		AppliedSpecHash: "new-hash",
		CurrentSpecHash: "old-hash",
		SpecChanged:     true,
	}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}

	res, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
	}, member, state)
	if err != nil {
		t.Fatalf("ReconcileMemberContainer: %v", err)
	}
	if res.RequeueAfter != reconcileRetryDelay {
		t.Fatalf("RequeueAfter=%v, want %v", res.RequeueAfter, reconcileRetryDelay)
	}
	if state.ContainerState != "stopping" {
		t.Fatalf("ContainerState=%q, want stopping", state.ContainerState)
	}
	if len(wb.Calls.Delete) != 1 || wb.Calls.Delete[0] != "alice" {
		t.Fatalf("delete calls=%v, want [alice]", wb.Calls.Delete)
	}
	if len(wb.Calls.Create) != 0 {
		t.Fatalf("sandbox recreate must wait for next reconcile, create calls=%v", wb.Calls.Create)
	}
}

func TestReconcileMemberContainerSpecChangeDeletesTransientBackendStates(t *testing.T) {
	cases := []struct {
		name      string
		status    backend.WorkerStatus
		rawStatus string
	}{
		{"claiming", backend.StatusUnknown, "Claiming"},
		{"multiple sandboxes", backend.StatusUnknown, "multiple_sandboxes"},
		{"starting", backend.StatusStarting, "Starting"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wb := mocks.NewMockWorkerBackend()
			wb.NameOverride = "sandbox"
			wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{
					Name:      "alice",
					Backend:   "sandbox",
					Status:    tc.status,
					RawStatus: tc.rawStatus,
				}, nil
			}
			member := MemberContext{
				Name:            "alice",
				RuntimeName:     "alice-runtime",
				BackendRuntime:  v1beta1.BackendRuntimeSandbox,
				AppliedSpecHash: "new-hash",
				CurrentSpecHash: "old-hash",
				SpecChanged:     true,
			}
			state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}

			res, err := ReconcileMemberContainer(context.Background(), MemberDeps{
				Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
			}, member, state)
			if err != nil {
				t.Fatalf("ReconcileMemberContainer: %v", err)
			}
			if res.RequeueAfter != reconcileRetryDelay {
				t.Fatalf("RequeueAfter=%v, want %v", res.RequeueAfter, reconcileRetryDelay)
			}
			if state.ContainerState != "stopping" {
				t.Fatalf("ContainerState=%q, want stopping", state.ContainerState)
			}
			if len(wb.Calls.Delete) != 1 || wb.Calls.Delete[0] != "alice" {
				t.Fatalf("delete calls=%v, want [alice]", wb.Calls.Delete)
			}
			if len(wb.Calls.Create) != 0 {
				t.Fatalf("create calls=%v, want none before delete settles", wb.Calls.Create)
			}
		})
	}
}

func TestReconcileMemberContainerSpecChangeCreatesWhenBackendNotFound(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "k8s"
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{
			Name:    "alice",
			Backend: "k8s",
			Status:  backend.StatusNotFound,
		}, nil
	}
	member := MemberContext{
		Name:            "alice",
		RuntimeName:     "alice-runtime",
		AppliedSpecHash: "new-hash",
		CurrentSpecHash: "old-hash",
		SpecChanged:     true,
		Spec:            v1beta1.WorkerSpec{Image: "worker:v2"},
	}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}

	_, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend:     backend.NewRegistry([]backend.WorkerBackend{wb}),
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  mocks.NewMockEnvBuilder(),
	}, member, state)
	if err != nil {
		t.Fatalf("ReconcileMemberContainer: %v", err)
	}
	if len(wb.Calls.Delete) != 0 {
		t.Fatalf("not-found backend should not be deleted, delete=%v", wb.Calls.Delete)
	}
	if len(wb.Calls.Create) != 1 || wb.Calls.Create[0] != "alice" {
		t.Fatalf("create calls=%v, want [alice]", wb.Calls.Create)
	}
}

func TestReconcileMemberContainerSpecChangeStatusErrorDoesNotDelete(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.NameOverride = "sandbox"
	statusErr := errors.New("status api unavailable")
	wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return nil, statusErr
	}
	member := MemberContext{
		Name:            "alice",
		RuntimeName:     "alice-runtime",
		BackendRuntime:  v1beta1.BackendRuntimeSandbox,
		AppliedSpecHash: "new-hash",
		CurrentSpecHash: "old-hash",
		SpecChanged:     true,
	}

	_, err := ReconcileMemberContainer(context.Background(), MemberDeps{
		Backend: backend.NewRegistry([]backend.WorkerBackend{wb}),
	}, member, &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}})
	if err == nil {
		t.Fatal("ReconcileMemberContainer should return status error")
	}
	if len(wb.Calls.Delete) != 0 {
		t.Fatalf("status error must not delete backend resources, delete=%v", wb.Calls.Delete)
	}
	if len(wb.Calls.Create) != 0 {
		t.Fatalf("status error must not create backend resources, create=%v", wb.Calls.Create)
	}
}

func TestCreateMemberContainerConflictRequeues(t *testing.T) {
	wb := mocks.NewMockWorkerBackend()
	wb.CreateFn = func(context.Context, backend.CreateRequest) (*backend.WorkerResult, error) {
		return nil, backend.ErrConflict
	}
	state := &MemberState{ProvResult: &service.WorkerProvisionResult{MatrixToken: "matrix-token"}}

	res, err := createMemberContainer(context.Background(), MemberDeps{
		Provisioner: mocks.NewMockProvisioner(),
		EnvBuilder:  mocks.NewMockEnvBuilder(),
	}, MemberContext{
		Name: "alice",
		Spec: v1beta1.WorkerSpec{Image: "worker:v2"},
	}, state, wb)
	if err != nil {
		t.Fatalf("createMemberContainer: %v", err)
	}
	if res.RequeueAfter != reconcileRetryDelay {
		t.Fatalf("RequeueAfter=%v, want %v", res.RequeueAfter, reconcileRetryDelay)
	}
	if len(wb.Calls.Create) != 1 || wb.Calls.Create[0] != "alice" {
		t.Fatalf("create calls=%v, want [alice]", wb.Calls.Create)
	}
}

func TestReconcileMemberConfigQwenPawWritesRuntimeConfigWithoutOwningSkills(t *testing.T) {
	deployer := mocks.NewMockDeployer()
	state := &MemberState{
		MatrixUserID: "@worker-a:matrix.local",
		RoomID:       "!worker-dm:matrix.local",
		ProvResult: &service.WorkerProvisionResult{
			MatrixToken:    "matrix-token",
			GatewayKey:     "gateway-key",
			MatrixPassword: "matrix-password",
		},
	}
	member := MemberContext{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Role:        RoleStandalone,
		Generation:  7,
		ModelProviderInfo: &gateway.ModelProviderInfo{
			IntranetURL: "https://provider-aigw.example.com/default",
		},
		Spec: v1beta1.WorkerSpec{
			Runtime: "qwenpaw",
			Model:   "qwen-plus",
			Package: "nacos://registry/ns/dev-worker?version=1.2.0",
			Skills:  []string{"dev-plan"},
		},
	}

	if err := ReconcileMemberConfig(context.Background(), MemberDeps{Deployer: deployer}, member, state); err != nil {
		t.Fatalf("ReconcileMemberConfig failed: %v", err)
	}

	if got := len(deployer.Calls.DeployMemberRuntimeConfig); got != 1 {
		t.Fatalf("DeployMemberRuntimeConfig calls=%d, want 1", got)
	}
	req := deployer.Calls.DeployMemberRuntimeConfig[0]
	if req.Name != "worker-cr-a" || req.RuntimeName != "worker-a" || req.Runtime != "qwenpaw" {
		t.Fatalf("unexpected runtime config request: %#v", req)
	}
	if req.MatrixUserID != "@worker-a:matrix.local" || req.PersonalRoomID != "!worker-dm:matrix.local" {
		t.Fatalf("runtime config missing member room facts: %#v", req)
	}
	if req.AIGatewayURL != "https://provider-aigw.example.com/default" {
		t.Fatalf("runtime config ai gateway URL=%q", req.AIGatewayURL)
	}
	if req.TeamName != "" || req.TeamRoomID != "" || len(req.TeamMembers) != 0 {
		t.Fatalf("Worker reconciliation must not inject Team-owned context: %#v", req)
	}
	if deployPkg, writeInline, deployConfig, pushSkills, _ := deployer.CallCounts(); deployPkg != 0 || writeInline != 0 || deployConfig != 0 || pushSkills != 0 {
		t.Fatalf("runtime config must not own Skill reconciliation or use the legacy file-based config path, got package=%d inline=%d config=%d skills=%d",
			deployPkg, writeInline, deployConfig, pushSkills)
	}
}

func TestReconcileMemberConfigDeepSeekHarnessWritesRuntimeConfigWithoutLegacyFiles(t *testing.T) {
	deployer := mocks.NewMockDeployer()
	state := &MemberState{
		MatrixUserID: "@dsh-a:matrix.local",
		RoomID:       "!dsh-a:matrix.local",
		ProvResult:   &service.WorkerProvisionResult{},
	}
	member := MemberContext{
		Name:        "dsh-a",
		RuntimeName: "dsh-a",
		Role:        RoleStandalone,
		Generation:  3,
		Spec: v1beta1.WorkerSpec{
			Runtime: "deepseek-harness",
			Model:   "deepseek-chat",
			Skills:  []string{"dev-plan"},
		},
	}

	if err := ReconcileMemberConfig(context.Background(), MemberDeps{Deployer: deployer}, member, state); err != nil {
		t.Fatalf("ReconcileMemberConfig failed: %v", err)
	}
	if got := len(deployer.Calls.DeployMemberRuntimeConfig); got != 1 {
		t.Fatalf("DeployMemberRuntimeConfig calls=%d, want 1", got)
	}
	if got := deployer.Calls.DeployMemberRuntimeConfig[0].Runtime; got != "deepseek-harness" {
		t.Fatalf("runtime=%q, want deepseek-harness", got)
	}
	if deployPkg, writeInline, deployConfig, pushSkills, _ := deployer.CallCounts(); deployPkg != 0 || writeInline != 0 || deployConfig != 0 || pushSkills != 0 {
		t.Fatalf("DeepSeek Harness must use runtime.yaml instead of legacy files, got package=%d inline=%d config=%d skills=%d",
			deployPkg, writeInline, deployConfig, pushSkills)
	}
}

func TestReconcileMemberSkillsFailureIsNonBlocking(t *testing.T) {
	deployer := mocks.NewMockDeployer()
	deployer.PushOnDemandSkillsFn = func(context.Context, string, string, []string, []v1beta1.RemoteSkillSource) error {
		return errors.New("worker copy missing and source unavailable")
	}
	state := &MemberState{}
	member := MemberContext{
		Name:        "worker-cr-a",
		RuntimeName: "worker-a",
		Role:        RoleStandalone,
		Spec: v1beta1.WorkerSpec{
			Runtime: "qwenpaw",
			Skills:  []string{"dashboard-skill"},
		},
	}

	reconcileMemberSkills(context.Background(), MemberDeps{Deployer: deployer}, member, state)

	if len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "Skill assignment warning") {
		t.Fatalf("state.Warnings=%v, want one non-blocking Skill warning", state.Warnings)
	}
	if !strings.Contains(state.statusMessage(), "source unavailable") {
		t.Fatalf("statusMessage=%q, want recovery failure detail", state.statusMessage())
	}
	if _, _, _, pushSkills, _ := deployer.CallCounts(); pushSkills != 1 {
		t.Fatalf("PushOnDemandSkills calls=%d, want 1", pushSkills)
	}
	if len(deployer.Calls.DeployMemberRuntimeConfig) != 0 {
		t.Fatalf("Skill reconciliation must not deploy runtime config")
	}
}

func TestMemberStateStatusMessagePreservesBackendDetailAndWarnings(t *testing.T) {
	state := &MemberState{Message: "container detail"}
	state.addWarning("Skill assignment warning: recovery failed")
	state.addWarning("Skill assignment warning: recovery failed")

	if got, want := state.statusMessage(), "container detail; Skill assignment warning: recovery failed"; got != want {
		t.Fatalf("statusMessage=%q, want %q", got, want)
	}
}

func TestReconcileMemberConfigEdgeWritesRemoteManagedRuntimeConfigOnly(t *testing.T) {
	deployer := mocks.NewMockDeployer()
	state := &MemberState{
		MatrixUserID: "@claude-local:matrix.local",
		RoomID:       "!worker-dm:matrix.local",
		ProvResult: &service.WorkerProvisionResult{
			MatrixToken:    "matrix-access-token",
			GatewayKey:     "gateway-key",
			MatrixPassword: "matrix-password",
		},
	}
	member := MemberContext{
		Name:        "edge-worker-cr",
		RuntimeName: "claude-local",
		Role:        RoleStandalone,
		Generation:  5,
		DeployMode:  v1beta1.DeployModeEdge,
		ModelProviderInfo: &gateway.ModelProviderInfo{
			IntranetURL: "http://aigw.internal/v1/claude",
		},
		Spec: v1beta1.WorkerSpec{
			Runtime: "openclaw",
			Model:   "claude-sonnet-4",
			Package: "oss://agents/claude-local/packages/demo.zip",
		},
	}

	if err := ReconcileMemberConfig(context.Background(), MemberDeps{Deployer: deployer}, member, state); err != nil {
		t.Fatalf("ReconcileMemberConfig failed: %v", err)
	}

	if got := len(deployer.Calls.DeployMemberRuntimeConfig); got != 1 {
		t.Fatalf("DeployMemberRuntimeConfig calls=%d, want 1", got)
	}
	req := deployer.Calls.DeployMemberRuntimeConfig[0]
	if req.Name != "edge-worker-cr" || req.RuntimeName != "claude-local" {
		t.Fatalf("unexpected runtime config identity: %#v", req)
	}
	if req.Runtime != "remote-managed-local" {
		t.Fatalf("runtime=%q, want remote-managed-local", req.Runtime)
	}
	if req.MatrixAccessToken != "matrix-access-token" {
		t.Fatalf("MatrixAccessToken=%q", req.MatrixAccessToken)
	}
	if req.GatewayKey != "gateway-key" {
		t.Fatalf("GatewayKey=%q", req.GatewayKey)
	}
	if req.AIGatewayURL != "http://aigw.internal/v1/claude" {
		t.Fatalf("AIGatewayURL=%q", req.AIGatewayURL)
	}
	if deployPkg, writeInline, deployConfig, pushSkills, _ := deployer.CallCounts(); deployPkg != 0 || writeInline != 0 || deployConfig != 0 || pushSkills != 0 {
		t.Fatalf("edge worker must skip file-based deploy path, got package=%d inline=%d config=%d skills=%d",
			deployPkg, writeInline, deployConfig, pushSkills)
	}
}

func TestReconcileMemberConfigNonQwenPawKeepsFileBasedPathWithoutOwningSkills(t *testing.T) {
	deployer := mocks.NewMockDeployer()
	state := &MemberState{
		ProvResult: &service.WorkerProvisionResult{
			MatrixToken:    "matrix-token",
			GatewayKey:     "gateway-key",
			MatrixPassword: "matrix-password",
		},
	}
	member := MemberContext{
		Name:        "worker-a",
		RuntimeName: "worker-a",
		Role:        RoleStandalone,
		Spec: v1beta1.WorkerSpec{
			Runtime: "copaw",
			Package: "file:///tmp/pkg.zip",
			Skills:  []string{"github-operations"},
		},
	}

	if err := ReconcileMemberConfig(context.Background(), MemberDeps{Deployer: deployer}, member, state); err != nil {
		t.Fatalf("ReconcileMemberConfig failed: %v", err)
	}

	if got := len(deployer.Calls.DeployMemberRuntimeConfig); got != 0 {
		t.Fatalf("non-qwenpaw must not write runtime config, got %d calls", got)
	}
	if deployPkg, writeInline, deployConfig, pushSkills, _ := deployer.CallCounts(); deployPkg != 1 || writeInline != 1 || deployConfig != 1 || pushSkills != 0 {
		t.Fatalf("file-based deploy path call counts package=%d inline=%d config=%d skills=%d, want package/config calls 1 and skills 0",
			deployPkg, writeInline, deployConfig, pushSkills)
	}
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestResolveSubagentModel(t *testing.T) {
	t.Parallel()
	if got := resolveSubagentModel("qwen3.5-flash", "qwen3.5-plus"); got != "qwen3.5-flash" {
		t.Errorf("explicit worker value: got %q, want qwen3.5-flash (must win)", got)
	}
	if got := resolveSubagentModel("", "qwen3.5-plus"); got != "qwen3.5-plus" {
		t.Errorf("empty worker value: got %q, want team default qwen3.5-plus", got)
	}
	if got := resolveSubagentModel("", ""); got != "" {
		t.Errorf("both empty: got %q, want empty", got)
	}
}

type defaultImageBackend struct {
	*mocks.MockWorkerBackend
	target string
	err    error
}

func (b *defaultImageBackend) DefaultWorkerImageID(context.Context, string) (string, error) {
	return b.target, b.err
}

func TestDockerWorkerDefaultImageUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, explicit, target string
		fail, replace          bool
	}{
		{"upgrade", "", "new", false, true},
		{"same digest", "", "old", false, false},
		{"explicit pin", "custom:v1", "new", false, false},
		{"pull failed", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wb := &defaultImageBackend{MockWorkerBackend: mocks.NewMockWorkerBackend(), target: tc.target}
			wb.NameOverride = "docker"
			if tc.fail {
				wb.err = errors.New("pull failed")
			}
			wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{Status: backend.StatusRunning, ImageID: "old", Runtime: "codex"}, nil
			}
			deleted := false
			wb.DeleteFn = func(context.Context, string) error { deleted = true; return nil }
			member := MemberContext{Name: "alice", RuntimeName: "alice", Owner: &v1beta1.Worker{}, Spec: v1beta1.WorkerSpec{Image: tc.explicit, Runtime: "codex"}}
			_, err := ReconcileMemberContainer(context.Background(), MemberDeps{Backend: backend.NewRegistry([]backend.WorkerBackend{wb})}, member, &MemberState{ProvResult: &service.WorkerProvisionResult{}})
			if (err != nil) != tc.fail || deleted != tc.replace {
				t.Fatalf("deleted=%v err=%v", deleted, err)
			}
		})
	}
}

func TestDockerMemberLifecycleTransitions(t *testing.T) {
	for _, tc := range []struct {
		raw, desired string
		status       backend.WorkerStatus
		starts       int
		phase        string
	}{
		{"created", "Running", backend.StatusStopped, 1, "Starting"},
		{"exited", "Running", backend.StatusStopped, 1, "Starting"},
		{"created", "Sleeping", backend.StatusStopped, 0, "Sleeping"},
		{"restarting", "Running", backend.StatusStarting, 0, "Starting"},
		{"paused", "Running", backend.StatusUnknown, 0, "Pending"},
	} {
		t.Run(tc.raw+"_"+tc.desired, func(t *testing.T) {
			wb := mocks.NewMockWorkerBackend()
			wb.NameOverride = "docker"
			wb.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{Status: tc.status, RawStatus: tc.raw}, nil
			}
			m := MemberContext{Name: "transition", Spec: v1beta1.WorkerSpec{State: &tc.desired}}
			state := &MemberState{ProvResult: &service.WorkerProvisionResult{}}
			res, err := ReconcileMemberContainer(context.Background(), MemberDeps{Backend: backend.NewRegistry([]backend.WorkerBackend{wb})}, m, state)
			if err != nil {
				t.Fatal(err)
			}
			if got := computeMemberPhase("", "@transition:test", tc.desired, state.ContainerState, nil); got != tc.phase {
				t.Errorf("phase %s, want %s", got, tc.phase)
			}
			if len(wb.Calls.Start) != tc.starts || len(wb.Calls.Stop)+len(wb.Calls.Delete)+len(wb.Calls.Create) != 0 {
				t.Errorf("unexpected lifecycle calls: %+v", wb.Calls)
			}
			if tc.desired == "Running" && res.RequeueAfter <= 0 && state.RequeueAfter <= 0 {
				t.Error("missing status recheck")
			}
			if tc.raw == "restarting" && (len(wb.Calls.ProjectAuthToken) != 0 || state.Message != "") {
				t.Errorf("unexpected token refresh during restart: %s", state.Message)
			}
		})
	}
}
