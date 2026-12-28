package controller

import (
	"context"
	"fmt"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
)

func (r *ManagerReconciler) reconcileManagerPromptMigration(ctx context.Context, m *v1beta1.Manager) (bool, error) {
	pending := m.Annotations[workerPromptMigrationAnnotation] != ""
	if !pending && (r.PromptMigrationStorage == nil || m.Spec.Image == "" || m.Spec.DesiredState() != "Running" ||
		m.Annotations[v1beta1.AnnotationPromptSource] != "") {
		return false, nil
	}
	if r.PromptMigrationStorage == nil {
		return true, fmt.Errorf("Manager prompt migration requires Controller-managed MinIO")
	}
	wb := r.managerBackend(ctx)
	b, ok := wb.(workspacePromptMigrationBackend)
	if !ok || wb.Name() != "docker" {
		if !pending {
			return false, nil
		}
		return true, fmt.Errorf("Manager prompt migration requires its original Docker backend")
	}
	if !pending && m.Status.SpecHash != "" && !r.managerSpecChanged(m, wb, r.managerContainerHash(m, wb)) {
		return false, nil
	}
	writers, ok := r.Deployer.(legacyPromptWriters)
	if !ok {
		return true, fmt.Errorf("legacy prompt writers cannot be fenced")
	}
	return reconcileWorkspacePromptMigration(ctx, r.Client, workspacePromptMigrationRequest{
		owner: m, backend: b, container: r.managerContainerName(m.Name), storageName: "manager", image: m.Spec.Image,
		runtime: resolveManagerRuntime(m.Spec.DeploymentRuntime(), r.DefaultRuntime),
		store:   agentconfig.UserPromptStore{Storage: r.PromptMigrationStorage}, writers: writers,
		inline: agentconfig.LegacyPromptFiles{Soul: m.Spec.Soul, Agents: m.Spec.Agents},
		protect: func(ctx context.Context) error {
			_, err := r.Provisioner.RefreshManagerCredentials(ctx, m.Name)
			return err
		},
		activate: func(image string) {
			m.Spec.Image = image
			m.Spec.Soul, m.Spec.Agents = "", ""
		},
	})
}
