package server

import (
	"context"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
)

// coordinationDispatchGatedKind reports whether a delivery kind must wait for
// the recipient Harness's Matrix sync readiness (#1819 R2). Only a fresh
// handoff / assignment is gated; result and closure notifications are not.
func coordinationDispatchGatedKind(kind string) bool {
	return kind == "handoff" || kind == "task_assigned"
}

// matrixSyncReadyForWorker reports whether the Worker's current runtime start
// has proven that its Matrix sync consumer is live. The stored flag alone is
// not trusted: a late report from a previous process must never pass the gate,
// so the reported process must equal the registered runtime start. A Worker
// that has not registered a start, or a legacy Harness that never reports, is
// not ready (fail-closed when the R2 flag is enabled).
func matrixSyncReadyForWorker(ctx context.Context, storage oss.StorageClient, worker *v1beta1.Worker) bool {
	if worker == nil || !worker.Status.MatrixSyncReady {
		return false
	}
	state, _, err := (&service.WorkerMatrixStore{Storage: storage}).Load(ctx, worker.Spec.EffectiveWorkerName(worker.Name))
	if err != nil || state.ActiveStart.ProcessID == "" {
		return false
	}
	return state.ActiveStart.ProcessID == worker.Status.MatrixSyncReadyProcessID
}
