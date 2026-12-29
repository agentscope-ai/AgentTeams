package server

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
)

type podLogClient interface {
	CoreV1() typedcore.CoreV1Interface
}

// Use only the controller-owned Pod resolved by exactWorker. The Kubernetes
// log endpoint addresses Pods by name, so discard data on replacement.
func (h *monitoringHandler) workerLogs(ctx context.Context, row monitoringTarget, tail int, since time.Time) (*backend.ContainerLogs, error) {
	if row.Availability == "missing" {
		return nil, backend.ErrNotFound
	}
	if row.Availability != "available" || row.podUID == "" {
		return nil, errors.New("worker pod unavailable")
	}
	const maxBytes = 1 << 20
	lines, limit := int64(tail), int64(maxBytes+1)
	opts := &corev1.PodLogOptions{Container: "worker", Timestamps: true, TailLines: &lines, LimitBytes: &limit}
	if !since.IsZero() {
		t := metav1.NewTime(since)
		opts.SinceTime = &t
	}
	stream, err := h.deps.PodLogClient.CoreV1().Pods(h.deps.Namespace).GetLogs(row.container, opts).Stream(ctx)
	if apierrors.IsNotFound(err) {
		return nil, backend.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, limit))
	if err != nil {
		return nil, err
	}
	current, err := h.selectTargets(ctx, row.Name)
	if err != nil {
		return nil, err
	}
	if len(current) != 1 || current[0].podUID != row.podUID {
		return nil, backend.ErrNotFound
	}
	return &backend.ContainerLogs{Text: string(data[:min(len(data), maxBytes)]), Truncated: len(data) > maxBytes}, nil
}
