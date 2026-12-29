package server

import (
	"context"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (h *monitoringHandler) workerTarget(w *v1beta1.Worker) monitoringTarget {
	row := monitoringTarget{Kind: "worker", Name: w.Name, Runtime: w.Spec.DeploymentRuntime(), Model: w.Spec.Model, Phase: w.Status.Phase, AgentStatus: w.Status.AgentStatus, RunningTaskCount: w.Status.RunningTaskCount, container: h.deps.ContainerPrefix + w.Name}
	if t, err := time.Parse(time.RFC3339, w.Status.LastActiveAt); err == nil {
		row.LastActiveAt = &t
	}
	if !w.Spec.DesiredContainerMan() {
		row.Availability = "unsupported"
		row.Reason = "Externally managed Worker has no container data source"
	}
	return row
}

// Resolve the task assignee before pagination. Never select an ambiguous alias
// by list order or pass a query parameter to a container API.
func (h *monitoringHandler) exactWorker(ctx context.Context, workers []v1beta1.Worker, assignee string) []monitoringTarget {
	name := strings.TrimPrefix(assignee, "user:")
	var selected *v1beta1.Worker
	for i := range workers {
		if matchesTaskWorker(&workers[i], name) {
			if selected != nil {
				return nil
			}
			selected = &workers[i]
		}
	}
	if selected == nil {
		return nil
	}
	row := h.workerTarget(selected)
	row.MatchedWorker = assignee
	if row.Availability == "unsupported" {
		return []monitoringTarget{row}
	}
	runtime := selected.Status.BackendRuntime
	if runtime == "" {
		runtime = selected.Spec.GetBackendRuntime()
	}
	if runtime == "" {
		runtime = h.deps.DefaultBackendRuntime
	}
	mode := selected.Spec.DeployMode
	switch {
	case mode != nil && *mode != "" && *mode != v1beta1.DeployModeLocal, runtime == v1beta1.BackendRuntimeSandbox:
		row.Availability = "unsupported"
		row.Reason = "Worker has no local container data source"
	case h.deps.KubeMode == "incluster":
		h.readWorkerPod(ctx, selected, &row)
	case h.reader == nil:
		row.Availability = "unsupported"
		row.Reason = "No container data source"
	}
	return []monitoringTarget{row}
}

// Read only the local Pod created for this Worker. A replacement Worker can
// share the same name while its predecessor's Pod is still being deleted.
func (h *monitoringHandler) readWorkerPod(ctx context.Context, worker *v1beta1.Worker, row *monitoringTarget) {
	reader := h.deps.APIReader
	if reader == nil {
		reader = h.deps.Client
	}
	var pod corev1.Pod
	err := reader.Get(ctx, client.ObjectKey{Namespace: worker.Namespace, Name: row.container}, &pod)
	if err != nil && !apierrors.IsNotFound(err) {
		row.Availability = "error"
		row.Reason = "Worker Pod status unavailable"
		return
	}
	if err != nil || worker.UID == "" || !metav1.IsControlledBy(&pod, worker) ||
		(h.deps.ControllerName != "" && pod.Labels[v1beta1.LabelController] != h.deps.ControllerName) {
		row.Availability = "missing"
		row.Reason = "Worker Pod not found"
		return
	}
	row.podUID = string(pod.UID)
	row.Availability = "available"
	m := &backend.ContainerMetrics{State: "unknown"}
	row.Metrics = m
	for _, c := range pod.Spec.Containers {
		if c.Name == "worker" {
			if limit := c.Resources.Limits.Memory(); limit.Sign() > 0 {
				n := uint64(limit.Value())
				m.MemoryLimitBytes = &n
			}
			break
		}
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name != "worker" {
			continue
		}
		m.RestartCount = int(s.RestartCount)
		last := s.LastTerminationState.Terminated
		switch {
		case s.State.Terminated != nil:
			last = s.State.Terminated
			m.State = "terminated"
			m.ExitCode = int(last.ExitCode)
			m.OOMKilled = last.Reason == "OOMKilled"
		case s.State.Running != nil:
			m.State = "running"
			if !s.State.Running.StartedAt.IsZero() {
				started := s.State.Running.StartedAt.UTC()
				m.StartedAt = &started
			}
		case s.State.Waiting != nil:
			m.State = "waiting"
		}
		if last != nil {
			m.LastExit = &backend.ContainerExit{Reason: last.Reason, ExitCode: int(last.ExitCode)}
			if !last.FinishedAt.IsZero() {
				finished := last.FinishedAt.UTC()
				m.LastExit.FinishedAt = &finished
			}
		}
		return
	}
}
