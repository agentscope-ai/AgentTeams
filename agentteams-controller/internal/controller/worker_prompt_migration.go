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
func (r *WorkerReconciler) reconcileWorkerPromptMigration(ctx context.Context, w *v1beta1.Worker, m MemberContext, initializing bool) (bool, error) {
	raw := w.Annotations[workerPromptMigrationAnnotation]
	if raw == "" && (!r.MigrateWorkspacePrompts || (!initializing && (!m.SpecChanged || m.Spec.Image == "")) ||
		!m.Spec.DesiredContainerMan() || m.Spec.DesiredState() != "Running" || isEdgeWorker(w) ||
		w.Annotations[v1beta1.AnnotationPromptSource] != "") {
		return false, nil
	}
	if !r.MigrateWorkspacePrompts || r.RuntimeStore == nil {
		return true, fmt.Errorf("Worker prompt migration requires Controller-managed MinIO")
	}
	writers, ok := r.Deployer.(legacyPromptWriters)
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
	if raw == "" && m.StatusBackendRuntime != "" &&
		m.StatusBackendRuntime != v1beta1.BackendRuntimePod && m.StatusBackendRuntime != currentBackend.Name() {
		return false, nil
	}
	return reconcileWorkspacePromptMigration(ctx, r.Client, workspacePromptMigrationRequest{
		owner: w, backend: b, container: w.Name, storageName: m.RuntimeName, image: m.Spec.Image,
		runtime: backend.ResolveRuntime(m.Spec.DeploymentRuntime(), r.DefaultRuntime),
		store:   agentconfig.UserPromptStore{Storage: r.RuntimeStore.Storage}, writers: writers,
		inline: agentconfig.LegacyPromptFiles{Identity: w.Spec.Identity, Soul: w.Spec.Soul, Agents: w.Spec.Agents},
		protect: func(ctx context.Context) error {
			_, err := r.Provisioner.RefreshWorkerCredentials(ctx, w.Name, m.RuntimeName, m.TeamName)
			return err
		},
		activate: func(image string) {
			w.Spec.Image = image
			w.Spec.Identity, w.Spec.Soul, w.Spec.Agents = "", "", ""
		},
	})
}

type legacyPromptWriters interface {
	FenceLegacyPromptWriters(context.Context, string) error
}

type workspacePromptMigrationRequest struct {
	owner                                  client.Object
	backend                                workspacePromptMigrationBackend
	container, storageName, image, runtime string
	store                                  agentconfig.UserPromptStore
	writers                                legacyPromptWriters
	inline                                 agentconfig.LegacyPromptFiles
	protect                                func(context.Context) error
	activate                               func(string)
}

func reconcileWorkspacePromptMigration(ctx context.Context, c client.Client, req workspacePromptMigrationRequest) (bool, error) {
	raw := req.owner.GetAnnotations()[workerPromptMigrationAnnotation]
	var migration workerPromptMigration
	if raw == "" {
		id, err := req.backend.PrepareWorkspacePromptMigrationImage(ctx, req.runtime, req.image)
		if err != nil || id == "" {
			return err != nil, err
		}
		current, err := req.backend.Status(ctx, req.container)
		if err != nil {
			return true, err
		}
		if current == nil {
			return true, fmt.Errorf("source container status unavailable")
		}
		if current.ImageID == id {
			return false, nil
		}
		if current.Status != backend.StatusNotFound && current.InstanceID == "" {
			return true, fmt.Errorf("source container instance identity unavailable")
		}
		// Reject ambiguous legacy inputs before making the old instance
		// unavailable. Repeat the snapshot once all writers are fenced.
		if _, err := req.store.PreviewLegacyMigration(ctx, req.storageName, req.inline); err != nil {
			return true, err
		}
		migration = workerPromptMigration{SourceInstance: current.InstanceID, ImageRef: req.image, ImageID: id, Runtime: req.runtime, StorageName: req.storageName}
		return true, savePromptMigration(ctx, c, req.owner, migration)
	}
	if err := json.Unmarshal([]byte(raw), &migration); err != nil || migration.ImageID == "" ||
		migration.ImageRef != req.image || migration.Runtime != req.runtime || migration.StorageName != req.storageName {
		return true, fmt.Errorf("image selection changed during prompt migration")
	}
	imageID, err := req.backend.PrepareWorkspacePromptMigrationImage(ctx, req.runtime, migration.ImageID)
	if err != nil {
		return true, err
	}
	if imageID != migration.ImageID {
		return true, fmt.Errorf("verified target image is unavailable")
	}

	if req.owner.GetAnnotations()[v1beta1.AnnotationPromptMigrationGuard] != "true" {
		if migration.SourceInstance != "" {
			stopped, err := req.backend.StopRuntimeInstance(ctx, req.container, migration.SourceInstance)
			if err != nil || !stopped {
				return true, err
			}
			absent, err := req.backend.RemoveStoppedRuntime(ctx, req.container, migration.SourceInstance)
			if err != nil || !absent {
				return true, err
			}
		}
	}
	current, err := req.backend.Status(ctx, req.container)
	if err != nil {
		return true, err
	}
	if current == nil || current.Status != backend.StatusNotFound {
		return true, fmt.Errorf("legacy container is still present")
	}
	if req.owner.GetAnnotations()[v1beta1.AnnotationPromptMigrationGuard] != "true" {
		base := req.owner.DeepCopyObject().(client.Object)
		req.owner.GetAnnotations()[v1beta1.AnnotationPromptMigrationGuard] = "true"
		return true, c.Patch(ctx, req.owner, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	}
	if err := req.protect(ctx); err != nil {
		return true, fmt.Errorf("protect prompt storage: %w", err)
	}
	if err := req.writers.FenceLegacyPromptWriters(ctx, req.storageName); err != nil {
		return true, err
	}
	if migration.Revision == "" {
		preview, err := req.store.PreviewLegacyMigration(ctx, req.storageName, req.inline)
		if err != nil {
			return true, err
		}
		migration.Revision = preview.Revision
		return true, savePromptMigration(ctx, c, req.owner, migration)
	}
	if _, err := req.store.ApplyLegacyMigration(ctx, req.storageName, migration.Revision, req.inline); err != nil {
		return true, err
	}
	base := req.owner.DeepCopyObject().(client.Object)
	req.activate(migration.ImageID)
	annotations := req.owner.GetAnnotations()
	annotations[v1beta1.AnnotationPromptSource] = v1beta1.PromptSourceWorkspace
	delete(annotations, workerPromptMigrationAnnotation)
	delete(annotations, v1beta1.AnnotationPromptMigrationGuard)
	return true, c.Patch(ctx, req.owner, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

func savePromptMigration(ctx context.Context, c client.Client, owner client.Object, migration workerPromptMigration) error {
	value, err := json.Marshal(migration)
	if err != nil {
		return err
	}
	base := owner.DeepCopyObject().(client.Object)
	annotations := owner.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[workerPromptMigrationAnnotation] = string(value)
	owner.SetAnnotations(annotations)
	return c.Patch(ctx, owner, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
