package controller

import (
	"context"
	"fmt"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/observability"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// reconcileManagerConfig ensures all configuration (package, manager config,
// on-demand skills) is deployed to OSS. Idempotent: safe to re-run; OSS writes
// overwrite existing files.
func (r *ManagerReconciler) reconcileManagerConfig(ctx context.Context, s *managerScope) (reconcile.Result, error) {
	if s.provResult == nil {
		return reconcile.Result{}, nil
	}

	m := s.manager
	logger := log.FromContext(ctx)
	isUpdate := m.Status.Phase != "" && m.Status.Phase != "Pending" && m.Status.Phase != "Failed"

	runtime := resolveManagerRuntime(m.Spec.DeploymentRuntime(), r.DefaultRuntime)
	promptSource := m.Annotations[v1beta1.AnnotationPromptSource]
	workspacePrompt := promptSource == v1beta1.PromptSourceWorkspace
	if workspacePrompt && !backend.SupportsWorkspacePrompt(runtime) {
		return reconcile.Result{}, fmt.Errorf("Harness %q does not support workspace prompts", runtime)
	}
	if !backend.UsesMemberRuntimeConfig(runtime) && !workspacePrompt {
		if err := r.Deployer.DeployPackage(ctx, "manager", m.Spec.Package, isUpdate); err != nil {
			return reconcile.Result{}, fmt.Errorf("deploy package: %w", err)
		}
	}

	var aiGatewayURL string
	if s.modelProviderInfo != nil {
		aiGatewayURL = s.modelProviderInfo.IntranetURL
	}
	spec := m.Spec
	spec.Runtime, spec.Subscription = v1beta1.RuntimeFields(runtime)
	tracing, err := observability.ReadRuntimeSettings(ctx, r.ObservabilityReader, m.Namespace)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("read Manager observability settings: %w", err)
	}
	if err := r.Deployer.DeployManagerConfig(ctx, service.ManagerDeployRequest{
		Name:           m.Name,
		Observability:  tracing,
		Spec:           spec,
		PromptSource:   promptSource,
		Generation:     m.Generation,
		MatrixUserID:   m.Status.MatrixUserID,
		RoomID:         m.Status.RoomID,
		MatrixToken:    s.provResult.MatrixToken,
		GatewayKey:     s.provResult.GatewayKey,
		MatrixPassword: s.provResult.MatrixPassword,
		McpServers:     m.Spec.McpServers,
		AIGatewayURL:   aiGatewayURL,
		IsUpdate:       isUpdate,
	}); err != nil {
		return reconcile.Result{}, fmt.Errorf("deploy manager config: %w", err)
	}

	if err := r.Deployer.PushOnDemandSkills(ctx, "manager", "", m.Spec.Skills, nil); err != nil {
		logger.Info("skill push failed", "error", err)
	}

	return reconcile.Result{}, nil
}
