package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type promptMigrationBackend struct {
	*runtimeHandoffBackend
	image string
}

func (b *promptMigrationBackend) PrepareWorkspacePromptMigrationImage(_ context.Context, _, ref string) (string, error) {
	if ref != "codex:new" && ref != b.image {
		return "", errors.New("unexpected image reference")
	}
	return b.image, nil
}

func TestWorkerPromptMigrationWaitsForStopAndResumesFromSavedRevision(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	const name = "worker"
	if err := storage.PutObject(ctx, "agents/"+name+"/SOUL.md", []byte("Keep the saved style.")); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: v1beta1.WorkerSpec{Image: "codex:new", Runtime: backend.RuntimeCodex, Identity: "Keep the original identity."}}
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker).Build()
	b := &promptMigrationBackend{
		runtimeHandoffBackend: &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()},
		image:                 "sha256:verified",
	}
	b.NameOverride = "docker"
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		if b.removed {
			return &backend.WorkerResult{Status: backend.StatusNotFound}, nil
		}
		return &backend.WorkerResult{Status: backend.StatusRunning, InstanceID: "source-boot", ImageID: "sha256:old"}, nil
	}
	newReconciler := func() *WorkerReconciler {
		return &WorkerReconciler{Client: kube, MigrateWorkspacePrompts: true,
			RuntimeStore: &service.WorkerRuntimeStore{Storage: storage}, Backend: backend.NewRegistry([]backend.WorkerBackend{b}),
			Provisioner: mocks.NewMockProvisioner(), Deployer: service.NewDeployer(service.DeployerConfig{OSS: storage})}
	}
	r := newReconciler()
	step := func() {
		t.Helper()
		if err := kube.Get(ctx, client.ObjectKeyFromObject(worker), worker); err != nil {
			t.Fatal(err)
		}
		m := MemberContext{Name: worker.Name, RuntimeName: name, Spec: worker.Spec, SpecChanged: true}
		if handled, err := r.reconcileWorkerPromptMigration(ctx, worker, m, false); err != nil || !handled {
			t.Fatalf("migration handled=%t err=%v", handled, err)
		}
	}
	step() // durable image and source selection
	step() // source stop requested, still running
	store := agentconfig.UserPromptStore{Storage: storage}
	if _, err := store.Read(ctx, name); err == nil || b.removes != 0 {
		t.Fatal("migration wrote a prompt or removed the source before observing its exit")
	}
	b.stopped = true
	step() // confirmed exit, waits for absence
	b.removed = true
	step() // establishes the MinIO protection phase
	step() // freezes Team writers and persists the source revision
	r = newReconciler()
	step() // apply the saved revision and activate workspace mode
	prompt, err := store.Read(ctx, name)
	if err != nil || strings.Count(prompt.Content, "Keep the original identity.") != 1 || !strings.Contains(prompt.Content, "Keep the saved style.") {
		t.Fatalf("unexpected migrated prompt: %q (%v)", prompt.Content, err)
	}
	if worker.Annotations[v1beta1.AnnotationPromptSource] != v1beta1.PromptSourceWorkspace ||
		worker.Annotations[workerPromptMigrationAnnotation] != "" || worker.Spec.Image != b.image || worker.Spec.Identity != "" {
		t.Fatalf("unexpected cutover: %+v %+v", worker.Annotations, worker.Spec)
	}
	// The Team reconciler may retry a request built from the pre-cutover CR.
	if err := r.Deployer.InjectWorkerCoordination(ctx, service.WorkerCoordinationRequest{WorkerName: name, TeamName: "old-team"}); err != nil {
		t.Fatal(err)
	}
	if after, err := store.Read(ctx, name); err != nil || after != prompt {
		t.Fatalf("stale Team write changed the canonical prompt: %q (%v)", after.Content, err)
	}
	request := service.MemberRuntimeConfigDeployRequest{Name: name, Runtime: backend.RuntimeCodex, PromptSource: v1beta1.PromptSourceWorkspace}
	if err := r.Deployer.DeployMemberRuntimeConfig(ctx, request); err != nil {
		t.Fatal(err)
	}
	request.PromptSource = ""
	request.Spec.Identity = "Old inline identity"
	if err := r.Deployer.DeployMemberRuntimeConfig(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := service.RequireWorkspacePromptRuntimeConfig(ctx, storage, name, backend.RuntimeCodex); err != nil {
		t.Fatalf("stale Team projection reverted workspace mode: %v", err)
	}
}

func TestManagerPromptMigrationActivatesProtectedWorkspace(t *testing.T) {
	ctx := t.Context()
	storage := ossfake.NewMemory()
	manager := &v1beta1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"},
		Spec: v1beta1.ManagerSpec{Image: "codex:new", Runtime: backend.RuntimeCodex, Soul: "Keep the Manager's tone."}}
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(manager).Build()
	b := &promptMigrationBackend{
		runtimeHandoffBackend: &runtimeHandoffBackend{MockWorkerBackend: mocks.NewMockWorkerBackend()},
		image:                 "sha256:verified",
	}
	b.NameOverride = "docker"
	b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
		return &backend.WorkerResult{Status: backend.StatusNotFound}, nil
	}
	r := &ManagerReconciler{Client: kube, PromptMigrationStorage: storage,
		Backend: backend.NewRegistry([]backend.WorkerBackend{b}), Provisioner: mocks.NewMockManagerProvisioner(),
		Deployer: service.NewDeployer(service.DeployerConfig{OSS: storage})}
	for range 4 {
		if err := kube.Get(ctx, client.ObjectKeyFromObject(manager), manager); err != nil {
			t.Fatal(err)
		}
		if handled, err := r.reconcileManagerPromptMigration(ctx, manager); err != nil || !handled {
			t.Fatalf("Manager migration handled=%t err=%v", handled, err)
		}
	}
	prompt, err := (agentconfig.UserPromptStore{Storage: storage}).Read(ctx, "manager")
	if err != nil || strings.Count(prompt.Content, "Keep the Manager's tone.") != 1 ||
		manager.Annotations[v1beta1.AnnotationPromptSource] != v1beta1.PromptSourceWorkspace || manager.Spec.Soul != "" || manager.Spec.Image != b.image {
		t.Fatalf("Manager prompt migration did not commit: %q (%v), %+v %+v", prompt.Content, err, manager.Annotations, manager.Spec)
	}
}
