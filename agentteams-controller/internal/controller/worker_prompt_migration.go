package controller

import (
	"context"
	"encoding/json"
	"fmt"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const workerPromptMigrationAnnotation = "agentteams.io/workspace-prompt-migration"

type workerPromptMigration struct {
	SourceInstance string
	ImageRef       string
	ImageID        string
	Runtime        string
	StorageName    string
	Revision       string
}

type workspacePromptMigrationBackend interface {
	backend.WorkerBackend
	backend.RuntimeHandoffSource
	PrepareWorkspacePromptMigrationImage(context.Context, string, string) (string, error)
}

// reconcileWorkerPromptMigration runs before legacy configuration projection
// and ordinary container replacement. A recorded migration owns the lifecycle
// until the source is gone and the canonical object has been read back.
func (r *WorkerReconciler) reconcileWorkerPromptMigration(ctx context.Context, w *v1beta1.Worker, m MemberContext) (bool, error) {
	raw := w.Annotations[workerPromptMigrationAnnotation]
	if raw == "" && (!r.MigrateWorkspacePrompts || !m.SpecChanged || m.Spec.Image == "" ||
		!m.Spec.DesiredContainerMan() || m.Spec.DesiredState() != "Running" || isEdgeWorker(w) ||
		w.Annotations[v1beta1.AnnotationPromptSource] != "") {
		return false, nil
	}
	if !r.MigrateWorkspacePrompts || r.RuntimeStore == nil {
		return true, fmt.Errorf("Worker prompt migration requires Controller-managed MinIO")
	}
	writers, ok := r.Deployer.(interface {
		FenceLegacyPromptWriters(context.Context, string) error
	})
	if !ok {
		return true, fmt.Errorf("legacy prompt writers cannot be fenced")
	}
	currentBackend, err := resolveBackendForMember(r.Backend, m.BackendRuntime, m)
	if err != nil {
		return true, err
	}
	b, ok := currentBackend.(workspacePromptMigrationBackend)
	if !ok || currentBackend.Name() != "docker" {
		if raw == "" {
			return false, nil
		}
		return true, fmt.Errorf("Worker prompt migration requires its original Docker backend")
	}
	runtime := backend.ResolveRuntime(m.Spec.Runtime, r.DefaultRuntime)
	store := agentconfig.UserPromptStore{Storage: r.RuntimeStore.Storage}
	inline := agentconfig.LegacyPromptFiles{Identity: w.Spec.Identity, Soul: w.Spec.Soul, Agents: w.Spec.Agents}
	var migration workerPromptMigration
	if raw == "" {
		if m.StatusBackendRuntime != "" &&
			m.StatusBackendRuntime != v1beta1.BackendRuntimePod &&
			m.StatusBackendRuntime != currentBackend.Name() {
			return false, nil
		}
		id, err := b.PrepareWorkspacePromptMigrationImage(ctx, runtime, m.Spec.Image)
		if err != nil || id == "" {
			return err != nil, err
		}
		current, err := b.Status(ctx, w.Name)
		if err != nil {
			return true, err
		}
		if current == nil {
			return true, fmt.Errorf("Worker source status unavailable")
		}
		if current.ImageID == id {
			return false, nil
		}
		if current.Status != backend.StatusNotFound && current.InstanceID == "" {
			return true, fmt.Errorf("Worker source instance identity unavailable")
		}
		// Reject ambiguous legacy inputs before making the old instance
		// unavailable. Repeat the snapshot once all writers are fenced.
		if _, err := store.PreviewLegacyMigration(ctx, m.RuntimeName, inline); err != nil {
			return true, err
		}
		migration = workerPromptMigration{SourceInstance: current.InstanceID, ImageRef: m.Spec.Image, ImageID: id, Runtime: runtime, StorageName: m.RuntimeName}
		return true, r.saveWorkerPromptMigration(ctx, w, migration)
	}
	if err := json.Unmarshal([]byte(raw), &migration); err != nil || migration.ImageID == "" ||
		migration.ImageRef != m.Spec.Image || migration.Runtime != runtime || migration.StorageName != m.RuntimeName {
		return true, fmt.Errorf("Worker image selection changed during prompt migration")
	}
	imageID, err := b.PrepareWorkspacePromptMigrationImage(ctx, runtime, migration.ImageID)
	if err != nil {
		return true, err
	}
	if imageID != migration.ImageID {
		return true, fmt.Errorf("verified target image is unavailable")
	}

	if w.Annotations[v1beta1.AnnotationPromptMigrationGuard] != "true" {
		if migration.SourceInstance != "" {
			stopped, err := b.StopRuntimeInstance(ctx, w.Name, migration.SourceInstance)
			if err != nil || !stopped {
				return true, err
			}
			absent, err := b.RemoveStoppedRuntime(ctx, w.Name, migration.SourceInstance)
			if err != nil || !absent {
				return true, err
			}
		}
	}
	current, err := b.Status(ctx, w.Name)
	if err != nil {
		return true, err
	}
	if current == nil || current.Status != backend.StatusNotFound {
		return true, fmt.Errorf("legacy Worker is still present")
	}
	if w.Annotations[v1beta1.AnnotationPromptMigrationGuard] != "true" {
		base := w.DeepCopy()
		w.Annotations[v1beta1.AnnotationPromptMigrationGuard] = "true"
		return true, r.Patch(ctx, w, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}
	if _, err := r.Provisioner.RefreshWorkerCredentials(ctx, w.Name, m.RuntimeName, m.TeamName); err != nil {
		return true, fmt.Errorf("protect Worker prompt storage: %w", err)
	}
	if err := writers.FenceLegacyPromptWriters(ctx, m.RuntimeName); err != nil {
		return true, err
	}
	if migration.Revision == "" {
		preview, err := store.PreviewLegacyMigration(ctx, m.RuntimeName, inline)
		if err != nil {
			return true, err
		}
		migration.Revision = preview.Revision
		return true, r.saveWorkerPromptMigration(ctx, w, migration)
	}
	if _, err := store.ApplyLegacyMigration(ctx, m.RuntimeName, migration.Revision, inline); err != nil {
		return true, err
	}
	base := w.DeepCopy()
	w.Spec.Image = migration.ImageID
	w.Spec.Identity, w.Spec.Soul, w.Spec.Agents = "", "", ""
	w.Annotations[v1beta1.AnnotationPromptSource] = v1beta1.PromptSourceWorkspace
	delete(w.Annotations, workerPromptMigrationAnnotation)
	delete(w.Annotations, v1beta1.AnnotationPromptMigrationGuard)
	return true, r.Patch(ctx, w, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func (r *WorkerReconciler) saveWorkerPromptMigration(ctx context.Context, w *v1beta1.Worker, migration workerPromptMigration) error {
	value, err := json.Marshal(migration)
	if err != nil {
		return err
	}
	base := w.DeepCopy()
	if w.Annotations == nil {
		w.Annotations = make(map[string]string)
	}
	w.Annotations[workerPromptMigrationAnnotation] = string(value)
	return r.Patch(ctx, w, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
