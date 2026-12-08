package controller

import (
	"context"
	"errors"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/test/testutil/mocks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type workspacePromptImageBackend struct {
	*mocks.MockWorkerBackend
	imageID string
	err     error
}

func (b *workspacePromptImageBackend) ResolveWorkspacePromptImage(context.Context, string, string) (string, error) {
	return b.imageID, b.err
}

func TestWorkspacePromptIncompatibleImageKeepsRunningAgent(t *testing.T) {
	for _, role := range []string{"worker", "manager"} {
		t.Run(role, func(t *testing.T) {
			b := &workspacePromptImageBackend{MockWorkerBackend: mocks.NewMockWorkerBackend(), err: errors.New("unsupported prompt image")}
			b.NameOverride = "docker"
			b.StatusFn = func(context.Context, string) (*backend.WorkerResult, error) {
				return &backend.WorkerResult{Status: backend.StatusRunning}, nil
			}
			registry := backend.NewRegistry([]backend.WorkerBackend{b})
			meta := metav1.ObjectMeta{Name: "agent", Annotations: map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace}}

			var err error
			if role == "worker" {
				worker := &v1beta1.Worker{ObjectMeta: meta}
				worker.Spec.Image, worker.Spec.Runtime = "codex:old", backend.RuntimeCodex
				_, err = ensureMemberContainerPresent(t.Context(), MemberDeps{Backend: registry}, MemberContext{
					Name: worker.Name, Owner: worker, Spec: worker.Spec, SpecChanged: true,
				}, &MemberState{})
			} else {
				manager := &v1beta1.Manager{ObjectMeta: meta}
				manager.Spec.Image, manager.Spec.Runtime = "codex:old", backend.RuntimeCodex
				manager.Status.SpecHash = "previous"
				r := &ManagerReconciler{Backend: registry}
				_, err = r.ensureManagerContainerPresent(t.Context(), &managerScope{manager: manager})
			}
			if !errors.Is(err, b.err) || len(b.Calls.Delete) != 0 || len(b.Calls.Stop) != 0 {
				t.Fatalf("ineligible replacement changed the source: err=%v delete=%v stop=%v", err, b.Calls.Delete, b.Calls.Stop)
			}
		})
	}
}

func TestWorkspacePromptManagerStartsInspectedImage(t *testing.T) {
	b := &workspacePromptImageBackend{MockWorkerBackend: mocks.NewMockWorkerBackend(), imageID: "sha256:verified"}
	b.NameOverride = "docker"
	manager := &v1beta1.Manager{ObjectMeta: metav1.ObjectMeta{
		Name: "default", Annotations: map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace},
	}}
	manager.Spec.Image, manager.Spec.Runtime = "qwenpaw:release", backend.RuntimeQwenPaw
	r := &ManagerReconciler{Provisioner: mocks.NewMockManagerProvisioner(), EnvBuilder: mocks.NewMockManagerEnvBuilder()}
	s := &managerScope{manager: manager, provResult: &service.ManagerProvisionResult{MatrixToken: "matrix-test"}}
	if _, err := r.createManagerContainer(t.Context(), s, b); err != nil {
		t.Fatal(err)
	}
	if len(b.Calls.CreateReqs) != 1 || b.Calls.CreateReqs[0].Image != b.imageID || manager.Spec.Image != "qwenpaw:release" {
		t.Fatalf("expected exact image only in the create request: %+v", b.Calls.CreateReqs)
	}
}
