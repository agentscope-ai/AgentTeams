package server

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

// get*/list*CR for dedicated handlers (R3-2 P5). Each handler carries a
// resourceReader wired from ServerDeps in http.go; nil keeps the CR
// client fallback.

func (h *ProjectHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ProjectHandler) getTeamCR(ctx context.Context, name string, into *v1beta1.Team) error {
	return getTeamVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ProjectHandler) getHumanCR(ctx context.Context, name string, into *v1beta1.Human) error {
	return getHumanVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ProjectHandler) getManagerCR(ctx context.Context, name string, into *v1beta1.Manager) error {
	return getManagerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ProjectHandler) listWorkersCR(ctx context.Context, into *v1beta1.WorkerList) error {
	return listWorkersVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *ProjectHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *ProjectHandler) listHumansCR(ctx context.Context, into *v1beta1.HumanList) error {
	return listHumansVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *ProjectHandler) listManagersCR(ctx context.Context, into *v1beta1.ManagerList) error {
	return listManagersVia(h.resourceReader, h.client, h.namespace, ctx, into)
}

func (h *CodingRunsHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.resourceReader, h.client, h.namespace, ctx, into)
}

func (h *workerAvatarHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *humanFilesHandler) getHumanCR(ctx context.Context, name string, into *v1beta1.Human) error {
	return getHumanVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *humanFilesHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.resourceReader, h.client, h.namespace, ctx, into)
}

func (h *KnowledgeHierarchyHandler) listWorkersCR(ctx context.Context, into *v1beta1.WorkerList) error {
	return listWorkersVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *KnowledgeHierarchyHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *KnowledgeHierarchyHandler) listHumansCR(ctx context.Context, into *v1beta1.HumanList) error {
	return listHumansVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *KnowledgeHierarchyHandler) getHumanCR(ctx context.Context, name string, into *v1beta1.Human) error {
	return getHumanVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *ApprovalHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *ChannelsHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *managerAvatarHandler) getManagerCR(ctx context.Context, name string, into *v1beta1.Manager) error {
	return getManagerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *managerModelStatus) getManagerCR(ctx context.Context, name string, into *v1beta1.Manager) error {
	return getManagerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *MemberConfigHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *SkillsHandler) getTeamCR(ctx context.Context, name string, into *v1beta1.Team) error {
	return getTeamVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *SkillsHandler) listWorkersCR(ctx context.Context, into *v1beta1.WorkerList) error {
	return listWorkersVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *SkillsHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.resourceReader, h.client, h.namespace, ctx, into)
}
func (h *teamAvatarHandler) getTeamCR(ctx context.Context, name string, into *v1beta1.Team) error {
	return getTeamVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *humanFilesHandler) getTeamCR(ctx context.Context, name string, into *v1beta1.Team) error {
	return getTeamVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ChatsHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *CheckpointHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *CodingCliHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *dshPluginHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *workerGatewayProbe) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *RuntimeConfigHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *RuntimeConfigHandler) getManagerCR(ctx context.Context, name string, into *v1beta1.Manager) error {
	return getManagerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *WorkerSkillsHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *ToolsHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *WorkspaceFilesHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *WorkspaceFilesHandler) getHumanCR(ctx context.Context, name string, into *v1beta1.Human) error {
	return getHumanVia(h.resourceReader, h.client, h.namespace, ctx, name, into)
}

func (h *ProjectHandler) serviceFirstReader() client.Reader {
	if h.resourceReader != nil && h.resourceReader.Configured() {
		fallback := h.configReader
		if fallback == nil {
			fallback = h.client
		}
		return &serviceFirstReader{svc: h.resourceReader, fallback: fallback}
	}
	if h.configReader != nil {
		return h.configReader
	}
	return h.client
}

func (h *MemberConfigHandler) serviceFirstReader() client.Reader {
	if h.resourceReader != nil && h.resourceReader.Configured() {
		return &serviceFirstReader{svc: h.resourceReader, fallback: h.client}
	}
	return h.client
}
func (h *CodingCliHandler) serviceFirstReader() client.Reader {
	if h.resourceReader != nil && h.resourceReader.Configured() {
		return &serviceFirstReader{svc: h.resourceReader, fallback: h.client}
	}
	return h.client
}
