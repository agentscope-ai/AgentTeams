package controller

import (
	"context"
	"os"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/modelhealth"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Model failure is diagnostic only and never triggers container recreation.
func (r *ManagerReconciler) reconcileManagerModelHealth(ctx context.Context, s *managerScope) {
	if os.Getenv("AGENTTEAMS_MODEL_PREFLIGHT_ENABLED") == "0" || s.provResult == nil || s.manager.Spec.DesiredState() != "Running" {
		return
	}
	checker, ok := r.Deployer.(interface {
		CheckManagerHealth(context.Context, string, string, string, modelhealth.Notify) error
	})
	if !ok {
		return
	}
	recipient, ok := r.Provisioner.(interface {
		ModelHealthAdmin() string
	})
	if !ok {
		return
	}
	if !r.modelHealthRunning.CompareAndSwap(false, true) {
		return
	}
	runtime := resolveManagerRuntime(s.manager.Spec.DeploymentRuntime(), r.DefaultRuntime)
	admin := recipient.ModelHealthAdmin()
	go func() {
		defer r.modelHealthRunning.Store(false)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		// Health incidents belong in the administrator's notification feed.
		// No Matrix access token or direct room is needed.
		if err := checker.CheckManagerHealth(ctx, runtime, admin, "", nil); err != nil {
			log.FromContext(ctx).Info("Manager model health diagnostics unavailable", "reason", err.Error())
		}
	}()
}
